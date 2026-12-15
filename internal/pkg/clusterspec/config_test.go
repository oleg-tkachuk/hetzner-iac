package clusterspec_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec/clusterspectest"
)

// clusterspectest.Valid is the smallest file that passes: everything else in these tests
// is this document with one thing changed, so a failure names the change.

func TestParseTopology_Valid(t *testing.T) {
	t.Parallel()

	topology, err := clusterspec.ParseTopology([]byte(clusterspectest.Valid))
	require.NoError(t, err)

	assert.Equal(t, "platform-hel", topology.Metadata.Name)
	assert.Equal(t, "hel1", topology.Placement.Location)
	assert.Equal(t, 3, topology.ControlPlane.Count)
	require.Len(t, topology.WorkerPools, 1)
	assert.Equal(t, "worker", topology.WorkerPools[0].Name)
}

func TestParseTopology_AppliesDefaults(t *testing.T) {
	t.Parallel()

	minimal := `
apiVersion: hetzner-iac/v1
kind: Cluster
metadata: { name: c }
placement: { location: fsn1 }
network:
  adminCIDRs: [203.0.113.4/32]
talos: { version: v1.14.0 }
`

	topology, err := clusterspec.ParseTopology([]byte(minimal))
	require.NoError(t, err)

	// The network zone is derived rather than restated, so it cannot be
	// written inconsistently with the location.
	assert.Equal(t, "eu-central", topology.Placement.NetworkZone)
	assert.Equal(t, clusterspec.DefaultIPRange, topology.Network.IPRange)
	assert.Equal(t, clusterspec.DefaultNodeSubnet, topology.Network.NodeSubnet)
	assert.Equal(t, clusterspec.DefaultPodCIDR, topology.Network.PodCIDR)
	assert.Equal(t, clusterspec.DefaultServiceCIDR, topology.Network.ServiceCIDR)
	assert.Equal(t, clusterspec.DefaultArchitecture, topology.Talos.Architecture)
	assert.Equal(t,
		clusterspec.DefaultControlPlaneServerType(clusterspec.DefaultArchitecture),
		topology.ControlPlane.ServerType)
	assert.Equal(t, 1, topology.ControlPlane.Count)

	// A single control plane gets no load balancer: there is nothing to fail
	// over between, so defaulting one in would only cost money.
	assert.Empty(t, topology.ControlPlane.APILoadBalancerType)
}

func TestApplyDefaults_DerivesTheServerTypesFromTheArchitecture(t *testing.T) {
	t.Parallel()

	// An Arm topology that names no server types must get Arm ones. It used to
	// get cx23 and cx33 and be rejected at plan time for a mismatch the
	// operator never wrote — the cax line is the only Arm line Hetzner sells,
	// so an x86 default is not a smaller machine, it is an unbootable one.
	for _, arch := range clusterspec.Architectures {
		topology := clusterspec.Topology{
			Talos:       clusterspec.TalosSpec{Architecture: arch},
			WorkerPools: []clusterspec.WorkerPoolSpec{{Name: "general", Count: 1}},
		}
		topology.ApplyDefaults()

		assert.Equal(t, clusterspec.DefaultControlPlaneServerType(arch),
			topology.ControlPlane.ServerType, arch)
		assert.Equal(t, clusterspec.DefaultWorkerServerType(arch),
			topology.WorkerPools[0].ServerType, arch)
	}
}

func TestApplyDefaults_FillsTheArchitectureBeforeTheTypesItDecides(t *testing.T) {
	t.Parallel()

	// The order inside ApplyDefaults is load-bearing and invisible: a topology
	// with neither field set must come out consistent, not x86 types beside a
	// blank architecture that something later defaults the other way.
	topology := clusterspec.Topology{
		WorkerPools: []clusterspec.WorkerPoolSpec{{Name: "general", Count: 1}},
	}
	topology.ApplyDefaults()

	assert.Equal(t, clusterspec.DefaultArchitecture, topology.Talos.Architecture)
	assert.Equal(t,
		clusterspec.DefaultControlPlaneServerType(clusterspec.DefaultArchitecture),
		topology.ControlPlane.ServerType)
	assert.Equal(t,
		clusterspec.DefaultWorkerServerType(clusterspec.DefaultArchitecture),
		topology.WorkerPools[0].ServerType)
}

func TestDefaultServerTypes_AreTheSameShapeOnBothArchitectures(t *testing.T) {
	t.Parallel()

	// Switching architecture should change the bill and nothing else. Both
	// defaults are 2/4 for a control plane and 4/8 for a worker, so this pins
	// that the pairs stay matched rather than drifting a size apart.
	assert.Equal(t, "cx23", clusterspec.DefaultControlPlaneServerType(clusterspec.ArchitectureX86))
	assert.Equal(t, "cax11", clusterspec.DefaultControlPlaneServerType(clusterspec.ArchitectureARM))
	assert.Equal(t, "cx33", clusterspec.DefaultWorkerServerType(clusterspec.ArchitectureX86))
	assert.Equal(t, "cax21", clusterspec.DefaultWorkerServerType(clusterspec.ArchitectureARM))
}

func TestDefaultServerTypes_AreEmptyForAnUnknownArchitecture(t *testing.T) {
	t.Parallel()

	// Empty, not an x86 fallback: Validate is about to reject the
	// architecture, and a filled-in server type would reach it looking like a
	// choice somebody made.
	for _, arch := range []string{"", "arm64", "amd64", "ARM"} {
		assert.Empty(t, clusterspec.DefaultControlPlaneServerType(arch), arch)
		assert.Empty(t, clusterspec.DefaultWorkerServerType(arch), arch)
	}
}

func TestApplyDefaults_LoadBalancerOnlyForHA(t *testing.T) {
	t.Parallel()

	ha := clusterspec.Topology{ControlPlane: clusterspec.ControlPlaneSpec{Count: 3}}
	ha.ApplyDefaults()
	assert.Equal(t, clusterspec.DefaultAPILBType, ha.ControlPlane.APILoadBalancerType)

	single := clusterspec.Topology{ControlPlane: clusterspec.ControlPlaneSpec{Count: 1}}
	single.ApplyDefaults()
	assert.Empty(t, single.ControlPlane.APILoadBalancerType)
}

func TestParseTopology_RejectsUnknownField(t *testing.T) {
	t.Parallel()

	// A key nobody reads should stop the run rather than be ignored: in a file
	// that describes a cluster, an ignored key is a setting the author believes
	// is in effect and is not.
	withStrayKey := clusterspectest.Valid + "\nworkerPoolz:\n  - name: typo\n"

	_, err := clusterspec.ParseTopology([]byte(withStrayKey))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `unknown field "workerPoolz"`)
}

func TestParseTopology_FieldMatchingIsCaseInsensitive(t *testing.T) {
	t.Parallel()

	// Pinning a property of encoding/json that is easy to assume away: field
	// matching ignores case, so a lowercase key is NOT an unknown field and
	// still populates the struct. Worth a test because the natural assumption
	// — that strict decoding catches every spelling mistake — is wrong, and
	// acting on it would mean trusting the parser to catch typos it cannot.
	lowercased := strings.Replace(clusterspectest.Valid, "workerPools:", "workerpools:", 1)

	topology, err := clusterspec.ParseTopology([]byte(lowercased))
	require.NoError(t, err)
	require.Len(t, topology.WorkerPools, 1)
	assert.Equal(t, "worker", topology.WorkerPools[0].Name)
}

func TestValidate_Rejects(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*clusterspec.Topology)
		wantMsg string
	}{
		{
			name:    "empty admin CIDRs",
			mutate:  func(top *clusterspec.Topology) { top.Network.AdminCIDRs = nil },
			wantMsg: "refusing to build a cluster whose Kubernetes and Talos APIs are open",
		},
		{
			name:    "admin CIDR is the whole internet",
			mutate:  func(top *clusterspec.Topology) { top.Network.AdminCIDRs = []string{"0.0.0.0/0"} },
			wantMsg: "which is the whole internet",
		},
		{
			name:    "admin CIDR is not a CIDR",
			mutate:  func(top *clusterspec.Topology) { top.Network.AdminCIDRs = []string{"203.0.113.4"} },
			wantMsg: "is not a CIDR",
		},
		{
			// A single label is a hostname. Let's Encrypt refuses an order for
			// one, and it refuses it after the Ingress is already in place.
			name:    "domain is a single label",
			mutate:  func(top *clusterspec.Topology) { top.Metadata.Domain = "platform" },
			wantMsg: "is not a DNS name",
		},
		{
			// The records would be written into a zone that does not serve the
			// name. Hetzner accepts them and nothing resolves.
			name: "domain is outside its dns zone",
			mutate: func(top *clusterspec.Topology) {
				top.Metadata.Domain = "platform.example.com"
				top.Metadata.DNSZone = "example.net"
			},
			wantMsg: "is not inside metadata.dnsZone",
		},
		{
			// A field that does nothing, reading as though DNS is managed.
			name:    "a dns zone with no domain",
			mutate:  func(top *clusterspec.Topology) { top.Metadata.DNSZone = "example.com" },
			wantMsg: "there is no record to create",
		},
		{
			name:    "even control plane count",
			mutate:  func(top *clusterspec.Topology) { top.ControlPlane.Count = 2 },
			wantMsg: "an even count costs more without tolerating more failures",
		},
		{
			name:    "zero control plane count",
			mutate:  func(top *clusterspec.Topology) { top.ControlPlane.Count = -1 },
			wantMsg: "must be at least 1",
		},
		{
			// The next node would take an address a load balancer holds.
			name:    "control plane count reaches the load balancer addresses",
			mutate:  func(top *clusterspec.Topology) { top.ControlPlane.Count = clusterspec.MaxControlPlaneCount + 1 },
			wantMsg: fmt.Sprintf("more than the %d addresses the control plane owns", clusterspec.MaxControlPlaneCount),
		},
		{
			name: "HA without a load balancer",
			mutate: func(top *clusterspec.Topology) {
				top.ControlPlane.Count = 3
				top.ControlPlane.APILoadBalancerType = ""
			},
			wantMsg: "apiLoadBalancerType is required when controlPlane.count > 1",
		},
		{
			name:    "unknown location",
			mutate:  func(top *clusterspec.Topology) { top.Placement.Location = "lon1" },
			wantMsg: "is not an hcloud location",
		},
		{
			name:    "zone does not contain location",
			mutate:  func(top *clusterspec.Topology) { top.Placement.NetworkZone = "us-east" },
			wantMsg: "does not contain location",
		},
		{
			name:    "pod CIDR overlaps the private network",
			mutate:  func(top *clusterspec.Topology) { top.Network.PodCIDR = "10.0.128.0/17" },
			wantMsg: "overlaps network.ipRange",
		},
		{
			name:    "node subnet outside the private network",
			mutate:  func(top *clusterspec.Topology) { top.Network.NodeSubnet = "192.168.5.0/24" },
			wantMsg: "is not inside network.ipRange",
		},
		{
			// The case Overlaps accepted. A /8 on the same base address
			// INTERSECTS a /16 without sitting inside it, so the check passed
			// and Hetzner refused the subnet during an apply that had already
			// created the network. It also swallows the default pod and
			// service CIDRs, which the disjointness list does not compare
			// nodeSubnet against precisely because it is supposed to be inside
			// ipRange.
			name:    "node subnet contains the private network instead of sitting in it",
			mutate:  func(top *clusterspec.Topology) { top.Network.NodeSubnet = "10.0.0.0/8" },
			wantMsg: "is not inside network.ipRange",
		},
		{
			// One bit wider is enough, and one bit is the whole class: two
			// CIDR prefixes are either disjoint or one holds the other, so
			// "overlaps but is not inside" can only ever mean nodeSubnet is
			// the larger of the two.
			name:    "node subnet is one bit wider than the private network",
			mutate:  func(top *clusterspec.Topology) { top.Network.NodeSubnet = "10.0.0.0/15" },
			wantMsg: "is not inside network.ipRange",
		},
		{
			name:    "CIDR with host bits set",
			mutate:  func(top *clusterspec.Topology) { top.Network.NodeSubnet = "10.0.1.5/24" },
			wantMsg: "has host bits set, did you mean 10.0.1.0/24?",
		},
		{
			name:    "malformed Talos version",
			mutate:  func(top *clusterspec.Topology) { top.Talos.Version = "1.14.0" },
			wantMsg: "must look like v1.14.0",
		},
		{
			name:    "unknown architecture",
			mutate:  func(top *clusterspec.Topology) { top.Talos.Architecture = "riscv" },
			wantMsg: "must be x86 or arm",
		},
		{
			name:    "cluster name is not DNS-1123",
			mutate:  func(top *clusterspec.Topology) { top.Metadata.Name = "Platform_HEL" },
			wantMsg: "must be lowercase alphanumeric",
		},
		{
			name:    "cluster name leaves no room for node suffixes",
			mutate:  func(top *clusterspec.Topology) { top.Metadata.Name = strings.Repeat("a", 48) },
			wantMsg: "longer than 47 characters",
		},
		{
			name: "worker pool named after the control plane",
			mutate: func(top *clusterspec.Topology) {
				top.WorkerPools[0].Name = clusterspec.RoleControlPlane
			},
			wantMsg: `workerPools[0].name "control-plane" is reserved for the control plane`,
		},
		{
			name: "duplicate worker pool names",
			mutate: func(top *clusterspec.Topology) {
				top.WorkerPools = append(top.WorkerPools, clusterspec.WorkerPoolSpec{
					Name: "worker", Count: 1, ServerType: "cx33",
				})
			},
			wantMsg: `duplicates workerPools[0]`,
		},
		{
			name: "worker pool larger than its address slice",
			mutate: func(top *clusterspec.Topology) {
				top.WorkerPools[0].Count = clusterspec.PoolAddressStride + 1
			},
			wantMsg: "more than the 40 addresses a pool owns",
		},
		{
			// metadata.name's own limit assumes the longest pool name is
			// control-plane. A pool name is unbounded, so this one fit that
			// check, and hcloud refused the server at apply:
			// platform-hel- + 52 characters + -1 is 66.
			name: "a pool whose node names are too long for hcloud",
			mutate: func(top *clusterspec.Topology) {
				top.WorkerPools[0].Name = strings.Repeat("w", 52)
			},
			wantMsg: "workerPools[0] names its last node",
		},
		{
			// The same limit counted a one-digit ordinal. Eleven control-plane
			// nodes end in -10, one character past it, with a name exactly at
			// the limit metadata.name is held to.
			name: "control-plane node names past a single-digit ordinal",
			mutate: func(top *clusterspec.Topology) {
				top.Metadata.Name = strings.Repeat("c", clusterspec.MaxClusterNameLength)
				top.ControlPlane.Count = 11
			},
			wantMsg: "controlPlane names its last node",
		},
		{
			name:    "malformed taint",
			mutate:  func(top *clusterspec.Topology) { top.WorkerPools[0].Taints = []string{"gpu=true:Nope"} },
			wantMsg: "must be key=value:Effect",
		},
		{
			// Talos keys node taints by key, so the second of these replaced
			// the first in the machine config: a pool asked to evict and
			// refuse scheduling got one of the two, with nothing said.
			name: "two taints with one key",
			mutate: func(top *clusterspec.Topology) {
				top.WorkerPools[0].Taints = []string{"gpu=true:NoSchedule", "gpu=true:NoExecute"}
			},
			wantMsg: `workerPools[0].taints[1] repeats the key "gpu" of taints[0]`,
		},
		{
			// Kubernetes assigns a Service its ClusterIP out of serviceCIDR
			// and a pod its address out of podCIDR. Overlapping ranges make
			// one address mean two things, and the symptom is a Service that
			// works until a pod happens to land on the colliding address.
			name:    "serviceCIDR overlaps podCIDR",
			mutate:  func(top *clusterspec.Topology) { top.Network.ServiceCIDR = top.Network.PodCIDR },
			wantMsg: "overlaps network.podCIDR",
		},
		{
			// Same reason podCIDR must stay out of the private network: the
			// CCM programmes routes inside it, and an address in both is
			// ambiguous.
			name:    "serviceCIDR overlaps ipRange",
			mutate:  func(top *clusterspec.Topology) { top.Network.ServiceCIDR = top.Network.IPRange },
			wantMsg: "overlaps network.ipRange",
		},
		{
			name:    "wrong apiVersion",
			mutate:  func(top *clusterspec.Topology) { top.APIVersion = "example/v1" },
			wantMsg: `apiVersion must be "hetzner-iac/v1"`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			topology := clusterspectest.MustParse(t, clusterspectest.Valid)
			tc.mutate(topology)

			err := topology.Validate()
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}
}

// TestValidate_AcceptsTheDomainStatesThatAreNormal keeps the rejections above
// from becoming a requirement.
//
// A cluster with no domain is the normal state of a new environment, and a
// domain whose DNS is hosted somewhere else is a supported arrangement — the
// records are then somebody else's to write. Neither may be an error.
func TestValidate_AcceptsTheDomainStatesThatAreNormal(t *testing.T) {
	t.Parallel()

	tests := map[string]func(*clusterspec.Topology){
		"no domain at all": func(*clusterspec.Topology) {},
		"a domain with its dns hosted elsewhere": func(top *clusterspec.Topology) {
			top.Metadata.Domain = "platform.example.com"
		},
		"a domain inside a zone here": func(top *clusterspec.Topology) {
			top.Metadata.Domain = "platform.example.com"
			top.Metadata.DNSZone = "example.com"
		},
		"a domain that is the zone": func(top *clusterspec.Topology) {
			top.Metadata.Domain = "example.com"
			top.Metadata.DNSZone = "example.com"
		},
	}

	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			topology := clusterspectest.MustParse(t, clusterspectest.Valid)
			mutate(topology)

			assert.NoError(t, topology.Validate())
		})
	}
}

func TestValidate_ReportsEveryProblemAtOnce(t *testing.T) {
	t.Parallel()

	// A topology change is reviewed once and applied once; one error per run
	// would turn this file into three round trips.
	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.Network.AdminCIDRs = nil
	topology.ControlPlane.Count = 2
	topology.Talos.Architecture = "riscv"

	err := topology.Validate()
	require.Error(t, err)

	assert.Contains(t, err.Error(), "adminCIDRs")
	assert.Contains(t, err.Error(), "even count")
	assert.Contains(t, err.Error(), "x86 or arm")
}

func TestValidate_PoolCapacityAgainstSubnet(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.Valid)

	// /26 holds 64 addresses: one 40-address slice for the control plane
	// leaves room for no pool at all.
	topology.Network.IPRange = "10.0.0.0/16"
	topology.Network.NodeSubnet = "10.0.1.0/26"

	err := topology.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "holds 64")
}

func TestValidate_AcceptsZeroWorkerPools(t *testing.T) {
	t.Parallel()

	// A control-plane-only cluster is a legitimate shape — workers can be
	// added later without recreating anything.
	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.WorkerPools = nil

	require.NoError(t, topology.Validate())
}

func TestApplyDefaults_PinsTheKubernetesVersion(t *testing.T) {
	t.Parallel()

	// An empty version used to mean "whatever the configured Talos ships",
	// which lets a Talos patch bump move Kubernetes a whole minor with no diff
	// and no decision. That is how this cluster first came up on v1.36.0 —
	// new enough that kube-apiserver had removed a flag the machine config was
	// passing, so the control plane would not start at all.
	topology := &clusterspec.Topology{}
	topology.ApplyDefaults()

	assert.Equal(t, clusterspec.DefaultKubernetesVersion, topology.Kubernetes.Version)
	assert.NotEmpty(t, topology.Kubernetes.Version,
		"there must be no way to ask for whatever Talos ships")
}

func TestApplyDefaults_DoesNotOverrideAnExplicitKubernetesVersion(t *testing.T) {
	t.Parallel()

	topology := &clusterspec.Topology{}
	topology.Kubernetes.Version = "v1.35.7"
	topology.ApplyDefaults()

	assert.Equal(t, "v1.35.7", topology.Kubernetes.Version)
}

func TestEveryTopologyPresentPinsKubernetes(t *testing.T) {
	t.Parallel()

	// The default in the package is a floor, not the promise. A topology
	// states its version, so an upgrade is a line in a diff someone reviews.
	//
	// Globbed: only cluster.example.yaml is committed, and a working copy also
	// has the stack files it was copied into.
	paths, err := filepath.Glob(filepath.Join("..", "..", "..", "infra", "cluster-k8s", "cluster.*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	for _, path := range paths {
		raw, readErr := os.ReadFile(path)
		require.NoError(t, readErr, path)

		assert.Contains(t, string(raw), "version: "+clusterspec.DefaultKubernetesVersion,
			"%s should pin Kubernetes explicitly", path)
	}
}

// pool is a worker pool spec, pinned to a slot when slot is not nil.
func pool(name string, slot *int) clusterspec.WorkerPoolSpec {
	return clusterspec.WorkerPoolSpec{Name: name, Count: 1, ServerType: "cx33", AddressSlot: slot}
}

func slotAt(n int) *int { return &n }

func TestPoolSlot_IsThePinnedSlotOrThePosition(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.WorkerPools = []clusterspec.WorkerPoolSpec{pool("general", nil), pool("gpu", slotAt(3))}

	assert.Equal(t, 0, topology.PoolSlot(0), "unpinned, a pool is addressed from its position")
	assert.Equal(t, 3, topology.PoolSlot(1))
	require.NoError(t, topology.Validate())
}

func TestValidate_RefusesTwoPoolsOnOneSlot(t *testing.T) {
	t.Parallel()

	for name, pools := range map[string][]clusterspec.WorkerPoolSpec{
		"both pinned": {pool("a", slotAt(1)), pool("b", slotAt(1))},
		// The case pinning creates: the first pool keeps its position, 0,
		// and the second is pinned to it.
		"a position and a pin": {pool("a", nil), pool("b", slotAt(0))},
	} {
		topology := clusterspectest.MustParse(t, clusterspectest.Valid)
		topology.WorkerPools = pools

		err := topology.Validate()
		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "already uses", name)
	}
}

func TestValidate_RefusesANegativeSlot(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.WorkerPools = []clusterspec.WorkerPoolSpec{pool("a", slotAt(-1))}

	err := topology.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "must not be negative")
}

func TestValidate_CapacityCountsTheHighestSlot(t *testing.T) {
	t.Parallel()

	// One pool, but pinned past a gap: its slice starts at (slot+1)*stride,
	// and that is what has to fit. A /24 holds the control plane's slice and
	// slots 0 to 4; slot 5 would start at 240 and end past 255.
	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.Network.NodeSubnet = "10.0.1.0/24"

	topology.WorkerPools = []clusterspec.WorkerPoolSpec{pool("a", slotAt(4))}
	require.NoError(t, topology.Validate())

	topology.WorkerPools = []clusterspec.WorkerPoolSpec{pool("a", slotAt(5))}
	err := topology.Validate()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "up to slot 5")
}

func TestConfigContract_IsThePinOrTheVersion(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParse(t, clusterspectest.Valid)
	topology.Talos.Version = "v1.14.2"

	assert.Equal(t, "v1.14.2", topology.ConfigContract(), "a new cluster is generated for the Talos it runs")

	pinned := "v1.13.10"
	topology.Talos.ConfigVersion = &pinned

	assert.Equal(t, pinned, topology.ConfigContract(), "an upgraded cluster keeps the contract it was created with")
	require.NoError(t, topology.Validate())
}

func TestValidate_RefusesAContractNewerThanTheNodes(t *testing.T) {
	t.Parallel()

	for contract, want := range map[string]string{
		"v1.15.0": "newer than talos.version",
		"1.13":    "must look like",
	} {
		topology := clusterspectest.MustParse(t, clusterspectest.Valid)
		topology.Talos.Version = "v1.14.2"
		topology.Talos.ConfigVersion = &contract

		err := topology.Validate()
		require.Error(t, err, contract)
		assert.Contains(t, err.Error(), want, contract)
	}
}

func TestValidate_AcceptsTheLargestControlPlaneThatFits(t *testing.T) {
	t.Parallel()

	topology := clusterspectest.MustParseValid(t)
	// The largest odd count: an even one is refused for a different reason.
	topology.ControlPlane.Count = clusterspec.MaxControlPlaneCount - 1 + clusterspec.MaxControlPlaneCount%2

	require.NoError(t, topology.Validate())
}
