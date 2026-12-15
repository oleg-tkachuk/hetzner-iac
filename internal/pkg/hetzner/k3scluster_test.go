package hetzner_test

import (
	"strings"
	"testing"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec/clusterspectest"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/hetzner"
)

const testK3sToken = "k3s-token-sentinel"

func k3sBundle(t *testing.T) string {
	t.Helper()

	secrets, err := clusterspec.GenerateK3sSecrets("platform-k3s", time.Now())
	require.NoError(t, err)

	raw, err := secrets.JSON()
	require.NoError(t, err)

	return raw
}

func runK3sCluster(t *testing.T, topology *clusterspec.Topology) (*recorder, string) {
	t.Helper()

	rec := newRecorder()

	var kubeconfig string

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		cluster, err := hetzner.NewK3sCluster(ctx, "test", &hetzner.K3sClusterArgs{
			Topology: topology,
			Secrets:  pulumi.String(k3sBundle(t)),
		})
		if err != nil {
			return err
		}

		resolved, awaitErr := internals.UnsafeAwaitOutput(ctx.Context(), cluster.Kubeconfig)
		if awaitErr != nil {
			return awaitErr
		}

		kubeconfig, _ = resolved.Value.(string)

		return nil
	}, pulumi.WithMocks("hetzner-iac", "test", rec))
	require.NoError(t, err)

	return rec, kubeconfig
}

func k3sTopology(t *testing.T) *clusterspec.Topology {
	t.Helper()

	return clusterspectest.MustParse(t, clusterspectest.ValidK3s)
}

func userDataOf(t *testing.T, server resource.PropertyMap) string {
	t.Helper()

	value := server["userData"]
	if value.IsSecret() {
		value = value.SecretValue().Element
	}

	require.True(t, value.IsString(), "a K3s node is configured by nothing but its user data")

	return value.StringValue()
}

func TestNewK3sCluster_CreatesEveryNodeFromTheStockImage(t *testing.T) {
	t.Parallel()

	topology := k3sTopology(t)
	rec, _ := runK3sCluster(t, topology)

	servers := rec.of("hcloud:index/server:Server")
	require.Len(t, servers, topology.ControlPlane.Count+topology.TotalWorkers())

	inits := 0
	serverToken := testK3sToken + "-test-k3s-token"
	agentToken := testK3sToken + "-test-k3s-agent-token"

	for _, server := range servers {
		assert.Equal(t, clusterspec.DefaultK3sImage, server["image"].StringValue())

		data := userDataOf(t, server)
		if strings.Contains(data, "cluster-init: true") {
			inits++

			assert.Contains(t, data, "server-ca.key", "the init node seeds the CAs")
		} else {
			assert.NotContains(t, data, "server-ca.key", "%s carries CA keys", server["name"].StringValue())
		}

		assert.Contains(t, data, agentToken, "every node knows the agent token")

		if strings.Contains(server["name"].StringValue(), clusterspec.RoleControlPlane) {
			assert.Contains(t, data, serverToken)
		} else {
			assert.NotContains(t, data, serverToken,
				"%s holds the server token, which admits a server and decrypts the CA keys",
				server["name"].StringValue())
		}
	}

	assert.Equal(t, 1, inits, "exactly one server forms the cluster")
}

func TestNewK3sCluster_FirewallOpensNoTalosAPI(t *testing.T) {
	t.Parallel()

	rec, _ := runK3sCluster(t, k3sTopology(t))

	firewalls := rec.of("hcloud:index/firewall:Firewall")
	require.Len(t, firewalls, 1)

	for _, rule := range firewalls[0]["rules"].ArrayValue() {
		assert.NotEqual(t, "50000", rule.ObjectValue()["port"].StringValue())
	}
}

func TestNewK3sCluster_UserDataChangesNeverReplaceANode(t *testing.T) {
	t.Parallel()

	topology := k3sTopology(t)
	rec, _ := runK3sCluster(t, topology)

	name := clusterspec.NodeName(topology.Metadata.Name, clusterspec.RoleControlPlane, 0)
	assert.Contains(t, rec.ignoreChanges[name], "userData")
}

func TestNewK3sCluster_KubeconfigTrustsTheGeneratedCA(t *testing.T) {
	t.Parallel()

	topology := k3sTopology(t)
	_, raw := runK3sCluster(t, topology)

	require.NotEmpty(t, raw)

	config, err := clientcmd.Load([]byte(raw))
	require.NoError(t, err)

	current := config.Contexts[config.CurrentContext]
	require.NotNil(t, current)
	assert.Equal(t, clusterspec.APIURL(testFirstNodeIP), config.Clusters[current.Cluster].Server)
	assert.NotEmpty(t, config.Clusters[current.Cluster].CertificateAuthorityData)
	assert.Len(t, config.Contexts, topology.ControlPlane.Count, "one context per control-plane node")
}

func TestNewK3sCluster_RefusesATalosTopology(t *testing.T) {
	t.Parallel()

	err := pulumi.RunErr(func(ctx *pulumi.Context) error {
		_, err := hetzner.NewK3sCluster(ctx, "test", &hetzner.K3sClusterArgs{
			Topology: clusterspectest.MustParseValid(t),
			Secrets:  pulumi.String("{}"),
		})

		return err
	}, pulumi.WithMocks("hetzner-iac", "test", newRecorder()))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "infra/cluster-k8s")
}
