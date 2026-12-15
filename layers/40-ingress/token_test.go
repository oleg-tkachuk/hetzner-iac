package main

import (
	"encoding/json"
	"testing"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterref"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/layer"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testProject = "ingress"
	testStack   = "test"
)

// The Primary IP ids the cluster tier publishes for the ingress.
const (
	testIngressIPv4ID = 149808390
	testIngressIPv6ID = 149808391
)

// clusterTier stands in for the cluster tier's stack. token == "" is a cluster
// built from an environment token rather than from stack config, which the
// tier exports as an empty string.
//
// balancers, when set, collects the inputs of every load balancer registered.
type clusterTier struct {
	token     string
	balancers *[]resource.PropertyMap
	// attachments, when set, collects the inputs of every network attachment.
	attachments *[]resource.PropertyMap
}

// loadBalancerType is hcloud's type token for a load balancer.
const loadBalancerType = "hcloud:index/loadBalancer:LoadBalancer"

// loadBalancerNetworkType is hcloud's type token for a load balancer's network
// attachment.
const loadBalancerNetworkType = "hcloud:index/loadBalancerNetwork:LoadBalancerNetwork"

func (m clusterTier) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if args.TypeToken == loadBalancerType && m.balancers != nil {
		*m.balancers = append(*m.balancers, args.Inputs)
	}

	if args.TypeToken == loadBalancerNetworkType && m.attachments != nil {
		*m.attachments = append(*m.attachments, args.Inputs)
	}

	if args.TypeToken != "pulumi:pulumi:StackReference" {
		// Numeric, because hcloud ids are and the load balancer's services
		// parse it: a name here fails for a reason no real apply has.
		return "1", args.Inputs, nil
	}

	// The whole declared set: the contract is total, and the tier exports an
	// empty token rather than none when it has none.
	return args.Name, resource.PropertyMap{"outputs": resource.NewObjectProperty(resource.PropertyMap{
		resource.PropertyKey(clusterref.OutputContractVersion):   resource.NewNumberProperty(clusterref.ContractVersion),
		resource.PropertyKey(clusterref.OutputKubeconfig):        resource.NewStringProperty("apiVersion: v1"),
		resource.PropertyKey(clusterref.OutputTalosconfig):       resource.NewStringProperty("context: test"),
		resource.PropertyKey(clusterref.OutputEndpoint):          resource.NewStringProperty("https://203.0.113.200:6443"),
		resource.PropertyKey(clusterref.OutputAPILoadBalancerIP): resource.NewStringProperty(""),
		resource.PropertyKey(clusterref.OutputNetworkID):         resource.NewNumberProperty(12637895),
		resource.PropertyKey(clusterref.OutputNodeSubnet):        resource.NewStringProperty(testNodeSubnet),
		resource.PropertyKey(clusterref.OutputPodCIDR):           resource.NewStringProperty("10.244.0.0/16"),
		resource.PropertyKey(clusterref.OutputServiceCIDR):       resource.NewStringProperty("10.96.0.0/12"),
		resource.PropertyKey(clusterref.OutputClusterName):       resource.NewStringProperty("platform-test"),
		resource.PropertyKey(clusterref.OutputLocation):          resource.NewStringProperty(clusterref.ProbeLocation),
		resource.PropertyKey(clusterref.OutputHcloudToken):       resource.NewStringProperty(m.token),
		resource.PropertyKey(clusterref.OutputControlPlaneCount): resource.NewNumberProperty(3),
		resource.PropertyKey(clusterref.OutputDistribution):      resource.NewStringProperty("talos"),
		resource.PropertyKey(clusterref.OutputAPIServiceHost):    resource.NewStringProperty("localhost"),
		resource.PropertyKey(clusterref.OutputAPIServicePort):    resource.NewNumberProperty(7445),
		resource.PropertyKey(clusterref.OutputK3sVersion):        resource.NewStringProperty(""),
		resource.PropertyKey(clusterref.OutputRoutingMode):       resource.NewStringProperty(clusterspec.RoutingModeNative),
		resource.PropertyKey(clusterref.OutputDomain):            resource.NewStringProperty(""),
		resource.PropertyKey(clusterref.OutputDNSZone):           resource.NewStringProperty(""),
		resource.PropertyKey(clusterref.OutputIngressIPv4ID):     resource.NewNumberProperty(testIngressIPv4ID),
		resource.PropertyKey(clusterref.OutputIngressIPv6ID):     resource.NewNumberProperty(testIngressIPv6ID),
	})}, nil
}

func (clusterTier) Call(pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return resource.PropertyMap{}, nil
}

// deployAgainst runs this layer against a cluster tier exporting token.
//
// Config reaches a Pulumi program through PULUMI_CONFIG, and t.Setenv forbids
// t.Parallel, so these tests run in sequence.
func deployAgainst(t *testing.T, token string) error {
	t.Helper()

	return deployTo(t, clusterTier{token: token})
}

// deployTo runs this layer against the given cluster tier.
func deployTo(t *testing.T, tier clusterTier) error {
	t.Helper()

	raw, err := json.Marshal(map[string]string{testProject + ":clusterStackRef": "acme/hetzner-cluster/test"})
	require.NoError(t, err)
	t.Setenv("PULUMI_CONFIG", string(raw))

	return pulumi.RunErr(func(ctx *pulumi.Context) error {
		runner, err := layer.New(ctx)
		if err != nil {
			return err
		}

		return deploy(runner)
	}, pulumi.WithMocks(testProject, testStack, tier))
}

// TestDeploy_RefusesAnEmptyClusterToken is the provider that authenticated as
// nothing.
//
// The tier exports an empty token when its own was never set in stack config,
// and clusterref documents that as a real state. Built from it, the hcloud
// provider fails at the first call with a 401 that names no token at all —
// 10-node-platform already refuses the same export and says what to set.
func TestDeploy_RefusesAnEmptyClusterToken(t *testing.T) {
	err := deployAgainst(t, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), clusterref.OutputHcloudToken)
	assert.Contains(t, err.Error(), "config set --secret "+testProject+":hcloudToken",
		"the refusal names this layer's own override")
}

func TestDeploy_TakesTheClusterTiersToken(t *testing.T) {
	require.NoError(t, deployAgainst(t, "token-from-the-cluster-tier"))
}

// TestDeploy_CreatesTheBalancerOnTheClusterTiersAddresses holds the wiring
// end to end: the ids the tier publishes are the ones the load balancer is
// created on, so a replaced one keeps the addresses the records name.
func TestDeploy_CreatesTheBalancerOnTheClusterTiersAddresses(t *testing.T) {
	var balancers []resource.PropertyMap

	require.NoError(t, deployTo(t, clusterTier{token: "token-from-the-cluster-tier", balancers: &balancers}))
	require.Len(t, balancers, 1)

	assert.EqualValues(t, testIngressIPv4ID, balancers[0]["ipv4Id"].NumberValue())
	assert.EqualValues(t, testIngressIPv6ID, balancers[0]["ipv6Id"].NumberValue())
}

// TestDeploy_AttachesTheBalancerAtItsReservedAddress holds the other half of
// that wiring: the subnet the tier publishes is the one the reserved private
// address is taken from.
func TestDeploy_AttachesTheBalancerAtItsReservedAddress(t *testing.T) {
	var attachments []resource.PropertyMap

	require.NoError(t, deployTo(t, clusterTier{token: "token-from-the-cluster-tier", attachments: &attachments}))
	require.Len(t, attachments, 1)

	addressing, err := clusterspec.NewAddressing(testNodeSubnet, clusterspec.PoolAddressStride)
	require.NoError(t, err)

	want, err := addressing.IngressLoadBalancerIP()
	require.NoError(t, err)

	assert.Equal(t, want, attachments[0]["ip"].StringValue())
}
