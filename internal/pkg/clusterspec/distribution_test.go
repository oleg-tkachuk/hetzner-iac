package clusterspec_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec/clusterspectest"
)

func TestDistribution_DefaultsToTalos(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParseValid(t)

	assert.Equal(t, clusterspec.DistributionTalos, topology.Distribution)
	assert.False(t, topology.IsK3s())
	require.NoError(t, topology.ExpectDistribution(clusterspec.DistributionTalos))
	require.Error(t, topology.ExpectDistribution(clusterspec.DistributionK3s))
}

func TestDistribution_K3sDefaults(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)

	assert.True(t, topology.IsK3s())
	assert.Equal(t, "v1.37.1", topology.Kubernetes.Version, "the release decides the Kubernetes version")
	assert.Equal(t, clusterspec.DefaultK3sImage, topology.K3s.Image)
	assert.Equal(t, clusterspec.DefaultArchitecture, topology.Architecture())
	assert.Equal(t, clusterspec.DefaultControlPlaneServerType(clusterspec.DefaultArchitecture),
		topology.ControlPlane.ServerType)
	assert.Empty(t, topology.Talos.Version)
}

func TestDistribution_K3sRejects(t *testing.T) {
	t.Parallel()

	cases := map[string]struct {
		mutate func(*clusterspec.Topology)
		want   string
	}{
		"unknown distribution": {
			mutate: func(top *clusterspec.Topology) { top.Distribution = "rke2" },
			want:   `distribution "rke2"`,
		},
		"talos block beside k3s": {
			mutate: func(top *clusterspec.Topology) { top.Talos.Version = "v1.14.0" },
			want:   "talos is set",
		},
		"malformed release": {
			mutate: func(top *clusterspec.Topology) { top.K3s.Version = "v1.37.1" },
			want:   "k3s.version",
		},
		"kubernetes version disagrees": {
			mutate: func(top *clusterspec.Topology) { top.Kubernetes.Version = "v1.36.0" },
			want:   "disagrees with k3s.version",
		},
		"unknown architecture": {
			mutate: func(top *clusterspec.Topology) { top.K3s.Architecture = "riscv" },
			want:   "k3s.architecture",
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			topology := clusterspectest.MustParse(t, clusterspectest.ValidK3s)
			tc.mutate(topology)

			err := topology.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestDistribution_K3sBlockOnTalosIsRefused(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParseValid(t)
	topology.K3s.Version = "v1.37.1+k3s1"

	err := topology.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "k3s is set")
}

func TestK3sKubernetesVersion(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "v1.37.1", clusterspec.K3sKubernetesVersion("v1.37.1+k3s2"))
	assert.Empty(t, clusterspec.K3sKubernetesVersion("v1.37.1"))
}
