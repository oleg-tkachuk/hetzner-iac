package clusterspec_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec/clusterspectest"
)

type userData struct {
	WriteFiles []struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	} `json:"write_files"`
	RunCmd []string `json:"runcmd"`
}

func renderNode(t *testing.T, args clusterspec.K3sNodeArgs) (userData, map[string]any) {
	t.Helper()

	raw, err := clusterspec.BuildK3sUserData(args)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(raw, "#cloud-config\n"), "cloud-init reads only a document headed #cloud-config")

	var document userData
	require.NoError(t, yaml.Unmarshal([]byte(raw), &document))

	for _, file := range document.WriteFiles {
		if file.Path == "/etc/rancher/k3s/config.yaml" {
			var config map[string]any
			require.NoError(t, yaml.Unmarshal([]byte(file.Content), &config))

			return document, config
		}
	}

	t.Fatal("no K3s config in the user data")

	return document, nil
}

func k3sSecrets(t *testing.T) *clusterspec.K3sSecrets {
	t.Helper()

	secrets, err := clusterspec.GenerateK3sSecrets("platform-k3s", time.Now())
	require.NoError(t, err)

	return secrets
}

func TestK3sUserData_InitServerFormsTheClusterWithTheGivenCAs(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)
	document, config := renderNode(t, clusterspec.K3sNodeArgs{
		Topology:   topology,
		Hostname:   "platform-k3s-control-plane-0",
		PrivateIP:  "10.0.1.2",
		PublicIP:   "203.0.113.10",
		Server:     true,
		Init:       true,
		Token:      "token",
		AgentToken: "agent-token",
		APISANs:    []string{"10.0.1.40"},
		Secrets:    k3sSecrets(t),
	})

	assert.Equal(t, true, config["cluster-init"])
	assert.Equal(t, "agent-token", config["agent-token"], "servers accept agents by the agent token")
	assert.NotContains(t, config, "server")
	assert.Equal(t, "none", config["flannel-backend"], "Cilium is the CNI")
	assert.Equal(t, true, config["disable-kube-proxy"], "Cilium replaces kube-proxy")
	assert.Equal(t, true, config["disable-cloud-controller"], "the hcloud CCM initialises nodes")
	assert.ElementsMatch(t, []any{"10.0.1.2", "203.0.113.10", "10.0.1.40"}, config["tls-san"])
	assert.Equal(t, topology.Network.PodCIDR, config["cluster-cidr"])

	var paths []string
	for _, file := range document.WriteFiles {
		paths = append(paths, file.Path)
	}

	assert.Contains(t, paths, "/var/lib/rancher/k3s/server/tls/server-ca.key")
	assert.Contains(t, paths, "/var/lib/rancher/k3s/server/tls/etcd/peer-ca.crt")
	assert.Contains(t, paths, "/etc/rancher/k3s/audit-policy.yaml")
	require.Len(t, document.RunCmd, 1)
	assert.Contains(t, document.RunCmd[0], "v1.37.1%2Bk3s1/install.sh", "the installer is pinned to the release")
	assert.Contains(t, document.RunCmd[0], "INSTALL_K3S_EXEC='server'")
}

func TestK3sUserData_JoiningNodesCarryNoCAKeys(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)
	document, config := renderNode(t, clusterspec.K3sNodeArgs{
		Topology:  topology,
		Hostname:  "platform-k3s-worker-0",
		PrivateIP: "10.0.1.42",
		JoinURL:   "https://10.0.1.40:6443",
		Token:     "agent-token",
		Labels:    map[string]string{"pool": "worker"},
		Taints:    []string{"gpu=true:NoSchedule"},
	})

	assert.Equal(t, "https://10.0.1.40:6443", config["server"])
	assert.Equal(t, []any{"pool=worker"}, config["node-label"])
	assert.Equal(t, []any{"gpu=true:NoSchedule"}, config["node-taint"])
	assert.NotContains(t, config, "tls-san", "an agent serves no API")
	assert.NotContains(t, config, "agent-token")

	for _, file := range document.WriteFiles {
		assert.NotContains(t, file.Path, "/server/tls/", "only the init node is given the CAs")
	}

	assert.Contains(t, document.RunCmd[0], "INSTALL_K3S_EXEC='agent'")
}

func TestK3sUserData_RefusesWhatCannotBoot(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)

	for name, args := range map[string]clusterspec.K3sNodeArgs{
		"no token":                   {Topology: topology, Hostname: "a", PrivateIP: "10.0.1.2", JoinURL: "https://x"},
		"init without CA":            {Topology: topology, Hostname: "a", PrivateIP: "10.0.1.2", Token: "t", AgentToken: "a", Server: true, Init: true},
		"server without agent token": {Topology: topology, Hostname: "a", PrivateIP: "10.0.1.2", Token: "t", Server: true, JoinURL: "https://x"},
		"agent with agent token":     {Topology: topology, Hostname: "a", PrivateIP: "10.0.1.2", Token: "t", AgentToken: "a", JoinURL: "https://x"},
		"join without URL":           {Topology: topology, Hostname: "a", PrivateIP: "10.0.1.2", Token: "t"},
		"talos topology":             {Topology: clusterspectest.MustParseValid(t), Hostname: "a", PrivateIP: "10.0.1.2", Token: "t", JoinURL: "https://x"},
	} {
		_, err := clusterspec.BuildK3sUserData(args)
		assert.Error(t, err, name)
	}
}

func TestK3sUserData_IsStableAcrossRenders(t *testing.T) {
	t.Parallel()

	// Changed user data replaces a server, so two renders of one node must
	// be byte-identical.
	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)
	args := clusterspec.K3sNodeArgs{
		Topology: topology, Hostname: "n", PrivateIP: "10.0.1.2", Token: "t", AgentToken: "a",
		Server: true, Init: true, Secrets: k3sSecrets(t),
		Labels: map[string]string{"a": "1", "b": "2", "c": "3"},
	}

	first, err := clusterspec.BuildK3sUserData(args)
	require.NoError(t, err)

	for range 10 {
		again, err := clusterspec.BuildK3sUserData(args)
		require.NoError(t, err)
		assert.Equal(t, first, again)
	}
}

func TestK3sSecrets_RoundTripAndAdminIsAMaster(t *testing.T) {
	t.Parallel()

	secrets := k3sSecrets(t)

	raw, err := secrets.JSON()
	require.NoError(t, err)

	parsed, err := clusterspec.ParseK3sSecrets(raw)
	require.NoError(t, err)
	assert.Equal(t, secrets.Admin.Cert, parsed.Admin.Cert)

	_, err = clusterspec.ParseK3sSecrets(`{"serverCA":{}}`)
	require.ErrorIs(t, err, clusterspec.ErrK3sSecretsIncomplete)
}

func TestTopology_K3sNeedsAPublicRouteOut(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)
	off := false
	topology.Network.PublicIPv4 = &off

	err := topology.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "publicIPv4")
}
