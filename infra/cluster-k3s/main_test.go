package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterref"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/hetzner"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/internals"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testKubeconfig     = "kubeconfig-sentinel"
	testEndpoint       = "https://endpoint-sentinel:6443"
	testAPIServiceHost = "10.0.1.250"
	testNetworkID      = 4242
	testToken          = "token-sentinel"
)

func exampleTopology(t *testing.T) *clusterspec.Topology {
	t.Helper()

	topology, err := clusterspec.LoadTopology("cluster.example.yaml")
	require.NoError(t, err, "the committed example must load and validate")

	return topology
}

func fakeCluster() *hetzner.K3sCluster {
	return &hetzner.K3sCluster{
		Kubeconfig:        pulumi.String(testKubeconfig).ToStringOutput(),
		Endpoint:          pulumi.String(testEndpoint).ToStringOutput(),
		APILoadBalancerIP: pulumi.String(testAPIServiceHost).ToStringOutput(),
		APIServiceHost:    pulumi.String(testAPIServiceHost).ToStringOutput(),
		NetworkID:         pulumi.Int(testNetworkID).ToIntOutput(),
		PodCIDR:           pulumi.String(clusterspec.DefaultPodCIDR).ToStringOutput(),
		ServiceCIDR:       pulumi.String(clusterspec.DefaultServiceCIDR).ToStringOutput(),
		NodeAddresses:     pulumi.ToStringArray([]string{"203.0.113.10"}).ToStringArrayOutput(),
	}
}

func resolve(t *testing.T, value pulumi.Input) any {
	t.Helper()

	result, err := internals.UnsafeAwaitOutput(t.Context(), pulumi.ToOutput(value))
	require.NoError(t, err)

	return result.Value
}

func TestExample_IsAK3sTopology(t *testing.T) {
	t.Parallel()

	require.NoError(t, exampleTopology(t).ExpectDistribution(clusterspec.DistributionK3s))
}

func TestExports_CoverEveryDeclaredOutput(t *testing.T) {
	t.Parallel()

	published := exports(exampleTopology(t), fakeCluster(), pulumi.String(""))

	names := make([]string, 0, len(published))
	for name := range published {
		names = append(names, name)
	}

	declared := append([]string(nil), clusterref.Declared...)

	sort.Strings(names)
	sort.Strings(declared)

	assert.Equal(t, declared, names)
}

func TestExports_CarryTheValueEachNamePromises(t *testing.T) {
	t.Parallel()

	topology := exampleTopology(t)
	published := exports(topology, fakeCluster(), pulumi.String(testToken))

	for name, want := range map[string]any{
		clusterref.OutputContractVersion:   clusterref.ContractVersion,
		clusterref.OutputKubeconfig:        testKubeconfig,
		clusterref.OutputTalosconfig:       "",
		clusterref.OutputEndpoint:          testEndpoint,
		clusterref.OutputNetworkID:         testNetworkID,
		clusterref.OutputHcloudToken:       testToken,
		clusterref.OutputNodeSubnet:        clusterspec.DefaultNodeSubnet,
		clusterref.OutputClusterName:       topology.Metadata.Name,
		clusterref.OutputControlPlaneCount: topology.ControlPlane.Count,
		clusterref.OutputDistribution:      clusterspec.DistributionK3s,
		clusterref.OutputAPIServiceHost:    testAPIServiceHost,
		clusterref.OutputAPIServicePort:    clusterspec.PortKubeAPI,
		clusterref.OutputK3sVersion:        topology.K3s.Version,
	} {
		require.Contains(t, published, name)
		assert.Equal(t, want, resolve(t, published[name]), "%s carries another output's value", name)
	}
}

func TestInformation_StaysOutOfTheContract(t *testing.T) {
	t.Parallel()

	for name := range information(exampleTopology(t), fakeCluster()) {
		assert.NotContains(t, clusterref.Declared, name)
	}
}

type noResources struct{}

func (noResources) NewResource(pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	return "", resource.PropertyMap{}, nil
}

func (noResources) Call(pulumi.MockCallArgs) (resource.PropertyMap, error) {
	return resource.PropertyMap{}, nil
}

// inDir runs a test from a directory holding one topology file.
func inDir(t *testing.T, stack, topology string) {
	t.Helper()

	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, clusterspec.TopologyFile(stack)), []byte(topology), 0o600))
	t.Chdir(dir)
}

func TestProgram_RefusesToStartWithoutTheSecretsBundle(t *testing.T) {
	raw, err := os.ReadFile("cluster.example.yaml")
	require.NoError(t, err)

	inDir(t, "dev", string(raw))
	t.Setenv("PULUMI_CONFIG", "{}")

	err = pulumi.RunErr(program, pulumi.WithMocks("hetzner-cluster-k3s", "dev", noResources{}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "task cluster-k3s:secrets stack=dev")
}

func TestProgram_RefusesATalosTopology(t *testing.T) {
	raw, err := os.ReadFile("../cluster-k8s/cluster.example.yaml")
	require.NoError(t, err)

	inDir(t, "dev", string(raw))

	cfg, err := json.Marshal(map[string]string{"hetzner-cluster-k3s:" + clusterspec.K3sSecretsConfigKey: "{}"})
	require.NoError(t, err)
	t.Setenv("PULUMI_CONFIG", string(cfg))

	err = pulumi.RunErr(program, pulumi.WithMocks("hetzner-cluster-k3s", "dev", noResources{}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "infra/cluster-k8s builds")
}
