// Package clusterspec is the committed description of a cluster, and
// everything derived from it that does not need a cloud: the topology schema
// and its validation, the defaults, the resource labels, the address plan, the
// Talos machine-config patches and the API server's audit policy.
//
// It holds no Pulumi resource, and that is the point of it existing. It was
// part of internal/pkg/hetzner, beside the component resources, so a program
// that only reads a topology file linked the hcloud, Talos and Kubernetes
// provider SDKs to do it: `tools/topology`, which validates a YAML file,
// pulled 816 packages and compiled to 44 MB. The providers are not the weight
// — they add three packages each — it is Pulumi's own SDK underneath them, and
// nothing here needs any of it.
//
// The counterpart is internal/pkg/clusterref, which is the same cluster as the
// stack PUBLISHES it. This is the cluster as the repository DECLARES it.
package clusterspec

import (
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strings"

	"github.com/Masterminds/semver/v3"
)

// ClusterDir is the Pulumi project that holds the cluster: the one project
// that talks to the Hetzner API, so the one stack with a token in it, and the
// directory every cluster.<stack>.yaml lives in.
//
// A constant because four places had to spell it identically — the token
// resolver, the state reader, `tools/topology` and `tools/talos` — and three
// of them spelled it as a literal.
const ClusterDir = "infra/cluster-k8s"

// Topology is the committed description of a cluster: what
// infra/cluster-k8s/cluster.<stack>.yaml deserialises into.
//
// It is committed on purpose. A cluster must be reviewable in a diff before
// it exists and reproducible from a clone, which rules out parameters that
// live only in stack config somebody set by hand.
//
// Sparse by design: an omitted field keeps the default applied here, so the
// file never restates a default and a default can change in one place.
type Topology struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`

	Metadata     MetadataSpec     `json:"metadata"`
	Placement    PlacementSpec    `json:"placement"`
	Network      NetworkSpec      `json:"network"`
	Distribution string           `json:"distribution,omitempty"`
	Talos        TalosSpec        `json:"talos,omitempty"`
	K3s          K3sSpec          `json:"k3s,omitempty"`
	Kubernetes   KubernetesSpec   `json:"kubernetes"`
	ControlPlane ControlPlaneSpec `json:"controlPlane"`
	WorkerPools  []WorkerPoolSpec `json:"workerPools"`
}

// MetadataSpec names the cluster.
type MetadataSpec struct {
	// Name is the Talos cluster name, the server-name prefix and the value
	// of the label every resource in the cluster carries.
	Name string `json:"name"`
	// Domain is the public DNS name this environment is reached at, empty
	// until there is one.
	//
	// Here rather than in a layer's config because two layers must spell it
	// identically: 40-ingress points DNS records at its load balancer, and
	// 50-gitops gives Argo CD its hostname. A value two stacks each hold
	// their own copy of is a value that drifts, and the drift is silent — an
	// Ingress for one name behind a record for another is accepted by
	// everything and serves nothing.
	//
	// Optional, and the layers say so when it is unset rather than failing:
	// a cluster with no domain is the normal state of a new environment.
	Domain string `json:"domain,omitempty"`
	// DNSZone is the zone as delegated to Hetzner, when Hetzner holds the
	// authoritative DNS for Domain.
	//
	// A second field because the zone cut cannot be derived from a name:
	// `platform.example.com` could be a record in `example.com` or a zone of
	// its own, and `example.co.uk` is a zone whose registrable part is not
	// its last two labels. Guessing it would mean writing records into
	// somebody else's zone or failing to find one that exists.
	//
	// Empty is a supported state even with Domain set: the domain may be
	// hosted anywhere, and 40-ingress then creates no records and says so.
	// Domain must equal this or be a subdomain of it.
	DNSZone string `json:"dnsZone,omitempty"`
}

// PlacementSpec says where in Hetzner's estate the cluster lives.
type PlacementSpec struct {
	// Location is an hcloud location: fsn1, nbg1, hel1, ash, hil or sin.
	Location string `json:"location"`
	// NetworkZone must be the zone containing Location. Hetzner rejects the
	// mismatch at apply time; this is checked here so it fails at plan time.
	NetworkZone string `json:"networkZone"`
}

// NetworkSpec describes the private network, the address ranges inside it,
// and who may reach the cluster's control APIs.
type NetworkSpec struct {
	// IPRange is the private network range the cluster lives in.
	IPRange string `json:"ipRange"`
	// NodeSubnet is the subnet inside IPRange that nodes get addresses from.
	NodeSubnet string `json:"nodeSubnet"`
	// PodCIDR is the pod network. It must not overlap IPRange: the CCM route
	// controller programmes routes for it inside the private network, and an
	// overlap makes node and pod traffic ambiguous.
	PodCIDR string `json:"podCIDR"`
	// ServiceCIDR is the cluster service network.
	ServiceCIDR string `json:"serviceCIDR"`
	// RoutingMode is how pod traffic crosses nodes: native or tunnel.
	//
	// native sends pod packets to the private network's gateway, which routes
	// them by the per-node routes the hcloud CCM programmes. tunnel wraps them
	// in VXLAN between node addresses instead. See docs/design.md for which to
	// pick; the default is native.
	RoutingMode string `json:"routingMode,omitempty"`

	// AdminCIDRs are the only sources allowed to reach the Kubernetes API
	// (tcp/6443) and the Talos API (tcp/50000).
	//
	// It MUST contain the host running the apply: Talos machine configuration
	// is applied over the Talos API from there, and a host outside this list
	// hangs with the port filtered rather than failing cleanly.
	//
	// There is deliberately no default. An empty list is refused rather than
	// widened to 0.0.0.0/0 — a cluster whose control plane is open to the
	// internet should be something somebody typed, not something a default did.
	AdminCIDRs []string `json:"adminCIDRs"`

	// PublicIPv4 keeps a routable address on every node, and decides which
	// address Talos and the kubeconfig target. Defaults to true: machine
	// configuration is pushed over the Talos API, so an apply from anywhere
	// but inside the private network needs one.
	//
	// AllowICMP opens ping from AdminCIDRs. Defaults to false.
	//
	// Both are pointers because this file is sparse: an omitted switch is not
	// the same as a false one. PublicIPv4 defaults to TRUE, so a plain bool
	// would read an omitted field as false and silently strip every node's
	// public address — and with it the endpoint the kubeconfig points at.
	PublicIPv4 *bool `json:"publicIPv4,omitempty"`
	AllowICMP  *bool `json:"allowICMP,omitempty"`
}

// TalosSpec pins the Talos version contract and the architecture it was
// built for. Both must match the baked snapshot.
type TalosSpec struct {
	// Version is the Talos the nodes run. It must match the snapshot baked
	// into the project: the image lookup keys off this value, so bumping it
	// without re-baking finds no snapshot and fails at plan time. It also
	// picks the installer an upgrade takes.
	Version string `json:"version"`
	// ConfigVersion is the Talos version the machine configuration is
	// generated for — the contract, which Talos keeps working across upgrades
	// and which an existing cluster leaves where it was created. Unset, it is
	// Version, which is right for a new cluster. Pin it before raising Version
	// on a running one: Talos 1.14 rejects the 1.13-shaped configuration this
	// repository writes once it is generated for 1.14, and the generator here
	// cannot produce 1.14's typed documents yet.
	ConfigVersion *string `json:"configVersion,omitempty"`
	// Architecture is x86 or arm. arm selects the CAX server types.
	Architecture string `json:"architecture"`
	// ImageSelector overrides the label selector used to find the baked Talos
	// snapshot. Empty derives "os=talos,talos-version=<Version>", which is
	// what `task cluster:image:bake` writes.
	ImageSelector string `json:"imageSelector,omitempty"`
}

// KubernetesSpec pins the Kubernetes version, or leaves it to Talos.
type KubernetesSpec struct {
	// Version pins the Kubernetes version. Empty takes
	// DefaultKubernetesVersion, which is also pinned — there is no way to ask
	// for "whatever Talos ships", for the reason stated there.
	Version string `json:"version"`
}

// ControlPlaneSpec sizes the control plane and the load balancer in front of
// it.
type ControlPlaneSpec struct {
	// Count must be odd and positive: etcd needs a quorum, and an even count
	// costs more without tolerating more failures.
	Count int `json:"count"`
	// ServerType is the hcloud server type for control-plane nodes.
	ServerType string `json:"serverType"`
	// APILoadBalancerType fronts the kube-apiserver. Required once Count > 1
	// and ignored otherwise — a single control plane has nothing to fail over
	// between, so creating a load balancer would only cost money.
	APILoadBalancerType string `json:"apiLoadBalancerType"`
}

// WorkerPoolSpec is one group of identically shaped worker nodes. Node shape
// is a property of a pool, so a GPU pool and a general pool differ in server
// type, labels and taints while sharing one control plane.
type WorkerPoolSpec struct {
	Name       string `json:"name"`
	Count      int    `json:"count"`
	ServerType string `json:"serverType"`
	// Labels are applied as Kubernetes node labels on every node in the pool.
	Labels map[string]string `json:"labels,omitempty"`
	// Taints are applied as Kubernetes node taints, in the standard
	// key=value:Effect spelling.
	Taints []string `json:"taints,omitempty"`
	// AddressSlot pins which slice of network.nodeSubnet the pool's nodes
	// are addressed from, 0 being the first slice after the control plane's.
	// Unset, it is the pool's position in workerPools — which is what every
	// cluster had before this existed, and why that stays the default. A
	// position moves when a pool before it is removed or the list is
	// reordered, and every node whose address moves is replaced; a pinned
	// slot does not move.
	AddressSlot *int `json:"addressSlot,omitempty"`
}

// PoolSlot is the address slice worker pool i is addressed from: its pinned
// AddressSlot, or its position when none is pinned.
func (t *Topology) PoolSlot(i int) int {
	if slot := t.WorkerPools[i].AddressSlot; slot != nil {
		return *slot
	}

	return i
}

// NodeLabels are the Kubernetes labels every node of the pool carries: the
// pool's own name under LabelPool, then the labels the topology gives it.
//
// One function because two places need the same answer — the worker pool
// that applies it, and tools/talos, which proves Talos accepts it.
func (pool WorkerPoolSpec) NodeLabels() map[string]string {
	labels := map[string]string{LabelPool: pool.Name}
	for key, value := range pool.Labels {
		labels[key] = value
	}

	return labels
}

// TaintEffects are the effects Kubernetes defines for a taint, in the order a
// message should list them.
//
// One list rather than a set inside a regular expression and the same three
// words again in the error beside it.
var TaintEffects = []string{"NoSchedule", "PreferNoSchedule", "NoExecute"}

// The CPU architectures a topology can ask for.
//
// These spellings are the Hetzner API's own: internal/pkg/hetzner/servertypes compares
// them against the architecture the account's server types report, so a third
// name here would match nothing and reject every type.
const (
	ArchitectureX86 = "x86"
	ArchitectureARM = "arm"
)

// How pod traffic crosses nodes.
//
// Both work on Hetzner and the choice is a real trade-off, so it is a field
// rather than a constant — see docs/design.md. What does NOT work here is
// Cilium's autoDirectNodeRoutes, in either mode: it installs a route to a peer
// node's pod CIDR via that node's address, and a Hetzner private network gives
// each server a /32 with only the gateway on-link. Cilium says so and gives up:
//
//	Unable to install direct node route … route to destination 10.0.1.4
//	contains gateway 10.0.0.1, must be directly reachable
//
// which left pod-to-pod traffic across nodes with no route at all for as long
// as the cluster had more than one node.
const (
	RoutingModeNative = "native"
	RoutingModeTunnel = "tunnel"
)

// RoutingModes is every accepted value, so the validator and its message
// cannot name different sets.
var RoutingModes = []string{RoutingModeNative, RoutingModeTunnel}

// Architectures is every accepted value, so the validator and its message
// cannot name different sets. Both used to spell them out — the pair as
// literals in the comparison and again as prose in the error.
var Architectures = []string{ArchitectureX86, ArchitectureARM}

// The server types each architecture defaults to, per role.
//
// Two lines per architecture rather than one pair of constants, because a
// default server type is only meaningful next to an architecture: the cax line
// is the only Arm line Hetzner sells, so "cx23" is not a smaller default for
// an Arm topology, it is an unbootable one. Before these existed, a topology
// that said `architecture: arm` and left the server types out got cx23 and
// cx33 and was rejected at plan time by ValidateServerTypes — correctly, but
// for a choice the operator never made.
//
// Same shape on both sides, so switching architecture changes the bill and
// nothing else. Read from the API in hel1, monthly gross:
//
//	cx23    2 cores    4 GB    x86    5.49
//	cax11   2 cores    4 GB    arm    5.99
//	cx33    4 cores    8 GB    x86    8.49
//	cax21   4 cores    8 GB    arm   10.49
//
// Arm costs more here at both sizes. It is not the cheaper option on this
// provider and is not offered as one.
var (
	defaultControlPlaneServerTypes = map[string]string{
		ArchitectureX86: "cx23",
		ArchitectureARM: "cax11",
	}

	defaultWorkerServerTypes = map[string]string{
		ArchitectureX86: "cx33",
		ArchitectureARM: "cax21",
	}
)

// DefaultControlPlaneServerType is the type a control plane defaults to on the
// given architecture, and the empty string for an architecture that is not
// one of Architectures.
//
// Empty rather than a fallback to the x86 type: Validate rejects an unknown
// architecture, and filling the field in first would hand that validator a
// topology whose server type looks deliberate.
func DefaultControlPlaneServerType(arch string) string {
	return defaultControlPlaneServerTypes[arch]
}

// DefaultWorkerServerType is the type a worker pool defaults to on the given
// architecture, and the empty string for an unknown one.
func DefaultWorkerServerType(arch string) string {
	return defaultWorkerServerTypes[arch]
}

// Defaults applied to any field the committed file leaves empty.
const (
	DefaultIPRange      = "10.0.0.0/16"
	DefaultNodeSubnet   = "10.0.1.0/24"
	DefaultPodCIDR      = "10.244.0.0/16"
	DefaultServiceCIDR  = "10.96.0.0/12"
	DefaultArchitecture = ArchitectureX86
	DefaultAPILBType    = "lb11"

	// DefaultRoutingMode is native: one fewer header, and packet captures a
	// human can read. tunnel is the fallback when the private network's routing
	// is what is under suspicion.
	DefaultRoutingMode = RoutingModeNative

	// DefaultKubernetesVersion is pinned rather than left to Talos.
	//
	// An empty version used to mean "whatever the configured Talos ships",
	// which makes a Talos patch bump able to move Kubernetes a whole minor
	// without a decision or a diff. That is how this cluster ended up on
	// v1.36.0: new enough that kube-apiserver had already removed a flag the
	// machine config was passing, and the control plane would not start.
	//
	// Talos v1.14 supports v1.33 to v1.37, and the configuration contract
	// pinned in the topology does not narrow that. Bumping Talos means
	// revisiting this line deliberately — which is the point.
	DefaultKubernetesVersion = "v1.37.1"

	// PoolAddressStride is how many addresses of the node subnet each worker
	// pool owns. Pools are placed at fixed, non-overlapping offsets so that
	// adding a pool never renumbers an existing one — renumbering would
	// replace every node in it.
	PoolAddressStride = 40

	// MaxControlPlaneCount is how many control-plane nodes fit in the first
	// slice once its reserved start and the load balancers at its top are
	// taken out. See Addressing.
	MaxControlPlaneCount = PoolAddressStride - reservedPerSubnet - loadBalancerAddresses

	// MaxServerName is hcloud's limit on a server name.
	MaxServerName = 63

	// NodeNameSuffix is the room NodeName needs beyond the cluster name.
	// It builds "<cluster>-<pool>-<ordinal>", and the longest pool name this
	// repository produces on its own is the control-plane role.
	//
	// Derived from RoleControlPlane rather than counted by hand: the first
	// attempt at this constant guessed the suffix, got 48 instead of 47, and
	// would have let a name through that hcloud then rejects.
	//
	// A floor for metadata.name, not the whole check: a worker pool's name can
	// be longer and an ordinal can take two digits, so validateNodeNames holds
	// every pool to the name it will actually produce.
	NodeNameSuffix = len("-") + len(RoleControlPlane) + len("-") + 1

	// MaxClusterNameLength is what remains for metadata.name. Derived rather
	// than written as 47, so a renamed role or a longer ordinal cannot
	// silently push node names past hcloud's limit — the arithmetic is the
	// documentation.
	MaxClusterNameLength = MaxServerName - NodeNameSuffix

	apiVersion = Name + "/v1"
	kind       = "Cluster"
)

// PodSecurityExemptNamespaces are the namespaces Talos leaves out of Pod
// Security Admission.
//
// Talos enables PSA by default with `enforce: baseline` for every namespace
// and exempts exactly one — read off a running node, not assumed:
//
//	defaults:   {enforce: baseline, audit: restricted, warn: restricted}
//	exemptions: {namespaces: [kube-system]}
//
// A workload that needs host namespaces, hostPath or a hostPort can therefore
// only run here. That is not a detail: it cost two failed deploys. The
// node-exporter DaemonSet had DESIRED 1 and CURRENT 0 — no pod was created at
// all — and the only evidence was one event on the DaemonSet saying
// "violates PodSecurity baseline:latest".
var PodSecurityExemptNamespaces = []string{"kube-system"}

// KubeProxyDisabled is what this repository writes into the Talos machine
// configuration, and therefore a constraint on which CNI can be installed: a
// CNI that does not replace kube-proxy would leave the cluster with no service
// dataplane at all.
//
// A named constant rather than a literal in machineconfig.go because internal/pkg/cni
// has to be able to check against it — two halves of one decision, in one
// place, which is the same reason internal/pkg/platform exists.
const KubeProxyDisabled = true

// Defaults for the two switches. Separate from the block above because a bool
// default cannot be expressed as "the zero value is fine": DefaultPublicIPv4
// is true, which is the whole reason those fields are pointers.
var (
	DefaultPublicIPv4 = true
	DefaultAllowICMP  = false
)

// Locations is every location this platform can build in, sorted, so the
// validator, its error message, the JSON schema's enum and
// clusterref.ProbeLocation all read one set rather than four copies of it.
// Mirrors Architectures, which tools/image's factory map is held to the same
// way.
var Locations = slices.Sorted(maps.Keys(validLocations))

// validLocations maps each hcloud location to the network zone that contains
// it. Hetzner rejects a location/zone mismatch when the subnet is created,
// which is late; this map moves that failure to plan time.
var validLocations = map[string]string{
	"fsn1": "eu-central",
	"nbg1": "eu-central",
	"hel1": "eu-central",
	"ash":  "us-east",
	"hil":  "us-west",
	"sin":  "ap-southeast",
}

var (
	// dns1123 is the Kubernetes label/name shape. The cluster name becomes a
	// server-name prefix and an hcloud label value, both of which are stricter
	// than a free string.
	dns1123 = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	// domainName is a public DNS name: two or more dns1123 labels joined by
	// dots. Deliberately stricter than dns1123, which accepts a single label
	// — `platform` is a valid cluster name and not a domain, and an ACME
	// order for a single label is refused after the Ingress is already in
	// place.
	domainName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)+$`)
	// semverish accepts the vX.Y.Z spelling Talos and Kubernetes both use.
	semverish = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	// taintPattern is key=value:Effect. Value may be empty (key=:NoSchedule).
	// Built from TaintEffects so the pattern and the message it produces
	// cannot name different sets.
	taintPattern = regexp.MustCompile(`^[^=:]+=[^:]*:(` + strings.Join(TaintEffects, "|") + `)$`)
)

// ErrEmptyAdminCIDRs is returned when the admin CIDR list is missing. It is a
// named error because it is the one validation failure with a security
// consequence rather than a correctness one, and callers surface it specially.
var ErrEmptyAdminCIDRs = errors.New("network.adminCIDRs is empty: refusing to build a cluster whose Kubernetes and Talos APIs are open to the internet")

// ApplyDefaults fills in every field that has a safe default. Fields with no
// safe default — the cluster name, the admin CIDRs — are left empty for
// Validate to reject.
func (t *Topology) ApplyDefaults() {
	if t.APIVersion == "" {
		t.APIVersion = apiVersion
	}

	if t.Kind == "" {
		t.Kind = kind
	}

	if t.Placement.Location != "" && t.Placement.NetworkZone == "" {
		// Derivable with certainty from the location, so asking for it twice
		// only creates a way to write them inconsistently.
		t.Placement.NetworkZone = validLocations[t.Placement.Location]
	}

	setIfEmpty(&t.Network.IPRange, DefaultIPRange)
	setIfEmpty(&t.Network.NodeSubnet, DefaultNodeSubnet)
	setIfEmpty(&t.Network.PodCIDR, DefaultPodCIDR)
	setIfEmpty(&t.Network.ServiceCIDR, DefaultServiceCIDR)
	setIfEmpty(&t.Network.RoutingMode, DefaultRoutingMode)
	t.applyDistributionDefaults()

	// After the architecture above, and the order is load-bearing: the default
	// server types are derived from it, so filling them in first would pick
	// x86 types for an Arm topology that had simply left the architecture out.
	setIfEmpty(&t.ControlPlane.ServerType, DefaultControlPlaneServerType(t.Architecture()))

	if t.ControlPlane.Count == 0 {
		t.ControlPlane.Count = 1
	}

	if t.ControlPlane.Count > 1 {
		setIfEmpty(&t.ControlPlane.APILoadBalancerType, DefaultAPILBType)
	}

	for i := range t.WorkerPools {
		setIfEmpty(&t.WorkerPools[i].ServerType, DefaultWorkerServerType(t.Architecture()))
	}

	setBoolIfUnset(&t.Network.PublicIPv4, DefaultPublicIPv4)
	setBoolIfUnset(&t.Network.AllowICMP, DefaultAllowICMP)
}

// PublicIPv4Enabled reports whether nodes keep a routable address. Safe on a
// Topology that never went through ApplyDefaults, where the pointer is nil and
// the default — true — applies.
func (t *Topology) PublicIPv4Enabled() bool {
	return t.Network.PublicIPv4 == nil || *t.Network.PublicIPv4
}

// TotalWorkers is how many worker nodes every pool adds up to.
//
// Exported because two things read it and must agree: NewCluster turns zero
// workers into scheduling on the control plane, and infra/cluster-k8s reports that
// decision. Computed twice, the report and the cluster could disagree.
func (t *Topology) TotalWorkers() int {
	total := 0
	for _, pool := range t.WorkerPools {
		total += pool.Count
	}

	return total
}

// APILoadBalanced reports whether the API is reached through a load balancer.
//
// One control-plane node is its own endpoint; more than one needs something in
// front of them. The condition lives here rather than being written out at
// each place that cares, which is what let the decision go unreported.
func (t *Topology) APILoadBalanced() bool {
	return t.ControlPlane.Count > 1
}

// ICMPAllowed reports whether ping is open from the admin CIDRs.
func (t *Topology) ICMPAllowed() bool {
	return t.Network.AllowICMP != nil && *t.Network.AllowICMP
}

func setIfEmpty(field *string, value string) {
	if *field == "" {
		*field = value
	}
}

func setBoolIfUnset(field **bool, value bool) {
	if *field == nil {
		*field = &value
	}
}

// Validate reports every problem it finds, not just the first. A topology
// change is usually reviewed once and applied once; returning one error per
// run turns a five-mistake file into five round trips.
func (t *Topology) Validate() error {
	var problems []string

	problems = append(problems, t.validateIdentity()...)
	problems = append(problems, t.validatePlacement()...)
	problems = append(problems, t.validateNetwork()...)
	problems = append(problems, t.validateVersions()...)
	problems = append(problems, t.validateControlPlane()...)
	problems = append(problems, t.validateWorkerPools()...)
	problems = append(problems, t.validateNodeNames()...)

	if len(problems) == 0 {
		return nil
	}

	return fmt.Errorf("invalid cluster topology:\n  - %s", strings.Join(problems, "\n  - "))
}

// validateNodeNames checks the longest server name each pool will ask hcloud
// for: the cluster's name, the pool's, and the pool's largest ordinal.
//
// MaxClusterNameLength alone cannot. It leaves room for control-plane and a
// one-digit ordinal, and neither bound holds — a worker pool's name is as long
// as its author wrote it, and eleven nodes end in -10. Either way the topology
// validated and hcloud refused the server halfway through an apply. So every
// pool is checked with its own name and its own count, which are the two
// things the name is built from.
//
// Not reported when metadata.name is already over its own limit: that is the
// same problem, and validateIdentity has said it.
func (t *Topology) validateNodeNames() []string {
	if t.Metadata.Name == "" || len(t.Metadata.Name) > MaxClusterNameLength {
		return nil
	}

	var problems []string

	check := func(field, pool string, count int) {
		last := NodeName(t.Metadata.Name, pool, max(count-1, 0))
		if len(last) > MaxServerName {
			problems = append(problems, fmt.Sprintf(
				"%s names its last node %q, which is %d characters: hcloud refuses a server "+
					"name longer than %d, so shorten the pool's name or metadata.name",
				field, last, len(last), MaxServerName))
		}
	}

	check("controlPlane", RoleControlPlane, t.ControlPlane.Count)

	for i, pool := range t.WorkerPools {
		if pool.Name != "" {
			check(fmt.Sprintf("workerPools[%d]", i), pool.Name, pool.Count)
		}
	}

	return problems
}

// validateDNSZone holds the relationship between the two DNS fields.
//
// Both failures it catches are silent at apply time and expensive later. A
// zone that is not a suffix of the domain means the records are written into
// the wrong zone — Hetzner accepts them, and the name they serve is not the
// name anything asks for. A zone with no domain is a field that does nothing,
// which reads like DNS is managed and it is not.
func (t *Topology) validateDNSZone() []string {
	var problems []string

	if t.Metadata.DNSZone == "" {
		return problems
	}

	if !domainName.MatchString(t.Metadata.DNSZone) {
		problems = append(problems, fmt.Sprintf(
			"metadata.dnsZone %q is not a DNS name", t.Metadata.DNSZone))
	}

	if t.Metadata.Domain == "" {
		problems = append(problems, "metadata.dnsZone is set and metadata.domain is not: "+
			"there is no record to create")

		return problems
	}

	if t.Metadata.Domain != t.Metadata.DNSZone &&
		!strings.HasSuffix(t.Metadata.Domain, "."+t.Metadata.DNSZone) {
		problems = append(problems, fmt.Sprintf(
			"metadata.domain %q is not inside metadata.dnsZone %q: the records would go into "+
				"a zone that does not serve the name",
			t.Metadata.Domain, t.Metadata.DNSZone))
	}

	return problems
}

func (t *Topology) validateIdentity() []string {
	var problems []string

	if t.APIVersion != apiVersion {
		problems = append(problems, fmt.Sprintf("apiVersion must be %q, got %q", apiVersion, t.APIVersion))
	}

	if t.Kind != kind {
		problems = append(problems, fmt.Sprintf("kind must be %q, got %q", kind, t.Kind))
	}

	switch {
	case t.Metadata.Name == "":
		problems = append(problems, "metadata.name is required")
	case len(t.Metadata.Name) > MaxClusterNameLength:
		problems = append(problems, fmt.Sprintf(
			"metadata.name %q is longer than %d characters, leaving no room for node-name suffixes "+
				"within hcloud's %d-character server-name limit",
			t.Metadata.Name, MaxClusterNameLength, MaxServerName))
	case !dns1123.MatchString(t.Metadata.Name):
		problems = append(problems, fmt.Sprintf("metadata.name %q must be lowercase alphanumeric with internal hyphens", t.Metadata.Name))
	}

	// Only when set: a cluster with no domain is the normal state of a new
	// environment, and every consumer says so rather than failing.
	//
	// Checked at all because the failure is silent in both directions. A
	// record for one name behind an Ingress for another is accepted by
	// Kubernetes, by Traefik and by Hetzner and serves nothing; and Let's
	// Encrypt refuses an order for a name that is not a domain, after the
	// Ingress is already in place.
	if t.Metadata.Domain != "" && !domainName.MatchString(t.Metadata.Domain) {
		problems = append(problems, fmt.Sprintf(
			"metadata.domain %q is not a DNS name: expected labels separated by dots, "+
				"such as platform.example.com", t.Metadata.Domain))
	}

	problems = append(problems, t.validateDNSZone()...)

	return problems
}

func (t *Topology) validatePlacement() []string {
	var problems []string

	zone, known := validLocations[t.Placement.Location]
	if !known {
		problems = append(problems, fmt.Sprintf("placement.location %q is not an hcloud location (%s)",
			t.Placement.Location, strings.Join(Locations, ", ")))

		return problems
	}

	if t.Placement.NetworkZone != zone {
		problems = append(problems, fmt.Sprintf("placement.networkZone %q does not contain location %q (expected %q)",
			t.Placement.NetworkZone, t.Placement.Location, zone))
	}

	return problems
}

func (t *Topology) validateNetwork() []string {
	var problems []string

	ipRange, ipRangeProblem := parsePrefix("network.ipRange", t.Network.IPRange)
	ipRangeOK := record(&problems, ipRangeProblem)
	nodeSubnet, nodeSubnetProblem := parsePrefix("network.nodeSubnet", t.Network.NodeSubnet)
	nodeSubnetOK := record(&problems, nodeSubnetProblem)
	podCIDR, podCIDRProblem := parsePrefix("network.podCIDR", t.Network.PodCIDR)
	podOK := record(&problems, podCIDRProblem)
	serviceCIDR, serviceCIDRProblem := parsePrefix("network.serviceCIDR", t.Network.ServiceCIDR)
	serviceOK := record(&problems, serviceCIDRProblem)

	if ipRangeOK && nodeSubnetOK && !contains(ipRange, nodeSubnet) {
		problems = append(problems, fmt.Sprintf("network.nodeSubnet %s is not inside network.ipRange %s",
			t.Network.NodeSubnet, t.Network.IPRange))
	}

	// The three ranges that must stay disjoint. ipRange is the private
	// network the CCM route controller programmes node routes in, podCIDR is
	// what the CNI hands to pods, and serviceCIDR is what the API server
	// hands to Services — an address in two of them means two things, and the
	// symptom is intermittent rather than immediate.
	//
	// A list rather than one `if` per pair, which is how serviceCIDR came to
	// be parsed and then compared against nothing: with the pairs written out
	// by hand, the missing one is invisible. nodeSubnet is not here because
	// it is required to sit inside ipRange, which already stands for it.
	ranges := []struct {
		field  string
		prefix netip.Prefix
		known  bool
	}{
		{"network.ipRange", ipRange, ipRangeOK},
		{"network.podCIDR", podCIDR, podOK},
		{"network.serviceCIDR", serviceCIDR, serviceOK},
	}

	for i, first := range ranges {
		for _, second := range ranges[i+1:] {
			if first.known && second.known && first.prefix.Overlaps(second.prefix) {
				problems = append(problems, fmt.Sprintf("%s %s overlaps %s %s",
					second.field, second.prefix, first.field, first.prefix))
			}
		}
	}

	if len(t.Network.AdminCIDRs) == 0 {
		problems = append(problems, ErrEmptyAdminCIDRs.Error())
	}

	for i, cidr := range t.Network.AdminCIDRs {
		prefix, problem := parsePrefix(fmt.Sprintf("network.adminCIDRs[%d]", i), cidr)

		parsed := record(&problems, problem)
		if parsed && prefix.Bits() == 0 {
			problems = append(problems, fmt.Sprintf(
				"network.adminCIDRs[%d] is %s, which is the whole internet: name the operator networks explicitly", i, cidr))
		}
	}

	return problems
}

// ConfigContract is the Talos version the machine configuration and secrets
// are generated for: talos.configVersion when pinned, otherwise talos.version.
func (t *Topology) ConfigContract() string {
	if t.Talos.ConfigVersion != nil {
		return *t.Talos.ConfigVersion
	}

	return t.Talos.Version
}

func (t *Topology) validateVersions() []string {
	problems := t.validateDistribution()

	if !slices.Contains(RoutingModes, t.Network.RoutingMode) {
		problems = append(problems, fmt.Sprintf(
			"network.routingMode is %q: must be %s",
			t.Network.RoutingMode, strings.Join(RoutingModes, " or ")))
	}

	if !slices.Contains(Architectures, t.Architecture()) {
		problems = append(problems, fmt.Sprintf("%s %q must be %s",
			t.architectureField(), t.Architecture(), strings.Join(Architectures, " or ")))
	}

	return problems
}

// validateTalosVersions checks the talos block and the Kubernetes version it
// is paired with.
func (t *Topology) validateTalosVersions() []string {
	var problems []string

	if !semverish.MatchString(t.Talos.Version) {
		problems = append(problems, fmt.Sprintf("talos.version %q must look like v1.14.0", t.Talos.Version))
	}

	problems = append(problems, t.validateConfigContract()...)

	if t.Kubernetes.Version != "" && !semverish.MatchString(t.Kubernetes.Version) {
		problems = append(problems, fmt.Sprintf(
			"kubernetes.version %q must look like v1.37.1, or be empty to take the pinned default",
			t.Kubernetes.Version))
	}

	return problems
}

func (t *Topology) validateControlPlane() []string {
	var problems []string

	switch {
	case t.ControlPlane.Count < 1:
		problems = append(problems, fmt.Sprintf("controlPlane.count is %d, must be at least 1", t.ControlPlane.Count))
	case t.ControlPlane.Count > MaxControlPlaneCount:
		// The next node's address is a load balancer's, and Hetzner refuses
		// the server only once the apply has reached it.
		problems = append(problems, fmt.Sprintf("controlPlane.count is %d, more than the %d addresses the control plane owns in the node subnet",
			t.ControlPlane.Count, MaxControlPlaneCount))
	case t.ControlPlane.Count%2 == 0:
		problems = append(problems, fmt.Sprintf("controlPlane.count is %d: an even count costs more without tolerating more failures — use %d or %d",
			t.ControlPlane.Count, t.ControlPlane.Count-1, t.ControlPlane.Count+1))
	}

	if t.ControlPlane.Count > 1 && t.ControlPlane.APILoadBalancerType == "" {
		problems = append(problems, "controlPlane.apiLoadBalancerType is required when controlPlane.count > 1: without it the API has no stable address to fail over to")
	}

	if t.ControlPlane.ServerType == "" {
		problems = append(problems, "controlPlane.serverType is required")
	}

	return problems
}

func (t *Topology) validateWorkerPools() []string {
	var problems []string

	seen := make(map[string]int, len(t.WorkerPools))

	for i, pool := range t.WorkerPools {
		field := fmt.Sprintf("workerPools[%d]", i)

		switch {
		case pool.Name == "":
			problems = append(problems, field+".name is required")
		case !dns1123.MatchString(pool.Name):
			problems = append(problems, fmt.Sprintf("%s.name %q must be lowercase alphanumeric with internal hyphens", field, pool.Name))
		case pool.Name == RoleControlPlane:
			// NodeName builds control-plane names from the role, so a pool of
			// that name produces the same server names and hcloud rejects the
			// second halfway through an apply.
			problems = append(problems, fmt.Sprintf("%s.name %q is reserved for the control plane", field, pool.Name))
		}

		if first, duplicate := seen[pool.Name]; duplicate && pool.Name != "" {
			// Pool name decides node names and the pool's address offset, so a
			// duplicate is two pools fighting over the same servers.
			problems = append(problems, fmt.Sprintf("%s.name %q duplicates workerPools[%d]", field, pool.Name, first))
		} else if pool.Name != "" {
			seen[pool.Name] = i
		}

		if pool.Count < 0 {
			problems = append(problems, fmt.Sprintf("%s.count is %d, must not be negative", field, pool.Count))
		}

		if pool.Count > PoolAddressStride {
			problems = append(problems, fmt.Sprintf("%s.count is %d, more than the %d addresses a pool owns in the node subnet",
				field, pool.Count, PoolAddressStride))
		}

		if pool.ServerType == "" {
			problems = append(problems, field+".serverType is required")
		}

		problems = append(problems, validateTaints(field, pool.Taints)...)
	}

	problems = append(problems, t.validatePoolSlots()...)
	problems = append(problems, t.validatePoolCapacity()...)

	return problems
}

// validateTaints checks one pool's taints: each well formed, and no key twice.
//
// Talos keys node taints by key — machine.nodeTaints is a map, see
// BuildNodePatch — so a second taint with the same key replaces the first in
// the machine config. `gpu=true:NoSchedule` beside `gpu=true:NoExecute` is a
// pool that asked for both and gets one, and the topology read as though it
// had both.
func validateTaints(field string, taints []string) []string {
	var problems []string

	seen := make(map[string]int, len(taints))

	for j, taint := range taints {
		if !taintPattern.MatchString(taint) {
			problems = append(problems, fmt.Sprintf("%s.taints[%d] %q must be key=value:Effect where Effect is one of "+strings.Join(TaintEffects, ", "),
				field, j, taint))

			continue
		}

		key, _, _, err := ParseTaint(taint)
		if err != nil {
			continue // the pattern above has already said what is wrong
		}

		if first, repeated := seen[key]; repeated {
			problems = append(problems, fmt.Sprintf("%s.taints[%d] repeats the key %q of taints[%d]: "+
				"a node carries one taint per key, so only one of them would be applied",
				field, j, key, first))

			continue
		}

		seen[key] = j
	}

	return problems
}

// reservedSlices turns the highest slot into a slice count: slots count from
// 0, and the control plane's slice comes before all of them.
const reservedSlices = 2

// maxHostBitsChecked is where the capacity arithmetic below stops asking.
//
// A subnet with more host bits than this holds over a million addresses, which
// no pool layout this repository can express comes close to exhausting — so
// `1 << hostBits` past it computes a number to compare against nothing, and on
// a 32-bit build it would start competing with int's range instead. Named
// because a bare 20 in a shift is the one literal a reader cannot infer.
const maxHostBitsChecked = 20

// validatePoolSlots refuses a negative slot and two pools on one slot. The
// check is on the slot each pool actually gets, so an unpinned pool whose
// position equals another pool's pinned slot is caught too: two pools on one
// slice are two pools assigning the same addresses.
func (t *Topology) validatePoolSlots() []string {
	var problems []string

	owner := make(map[int]int, len(t.WorkerPools))

	for i := range t.WorkerPools {
		slot := t.PoolSlot(i)
		field := fmt.Sprintf("workerPools[%d]", i)

		if slot < 0 {
			problems = append(problems, fmt.Sprintf("%s.addressSlot is %d, must not be negative", field, slot))

			continue
		}

		if first, taken := owner[slot]; taken {
			problems = append(problems, fmt.Sprintf(
				"%s is addressed from slot %d, which workerPools[%d] already uses: pin addressSlot on one of them",
				field, slot, first))

			continue
		}

		owner[slot] = i
	}

	return problems
}

// highestPoolSlot is the largest slot any pool uses, or -1 with no pools.
func (t *Topology) highestPoolSlot() int {
	highest := -1
	for i := range t.WorkerPools {
		highest = max(highest, t.PoolSlot(i))
	}

	return highest
}

// validatePoolCapacity checks that every pool's fixed address slice fits in
// the node subnet. The control plane and the load balancers take the first
// slice, so the pool on slot N starts at (N+1)*PoolAddressStride — and it is
// the highest slot that must fit, not the number of pools, once a slot can be
// pinned past a gap.
func (t *Topology) validatePoolCapacity() []string {
	prefix, err := netip.ParsePrefix(t.Network.NodeSubnet)
	if err != nil {
		return nil // already reported by validateNetwork
	}

	hostBits := prefix.Addr().BitLen() - prefix.Bits()
	if hostBits > maxHostBitsChecked {
		return nil
	}

	capacity := 1 << hostBits
	needed := (t.highestPoolSlot() + reservedSlices) * PoolAddressStride

	if needed > capacity {
		return []string{fmt.Sprintf(
			"worker pools up to slot %d need %d addresses (%d per slot, plus one slice for the control plane) "+
				"but network.nodeSubnet %s holds %d",
			t.highestPoolSlot(), needed, PoolAddressStride, t.Network.NodeSubnet, capacity)}
	}

	return nil
}

// parsePrefix reads one CIDR field, or says what is wrong with it.
//
// It returns the problem rather than appending to a slice through a pointer.
// The pointer version read like a parser and behaved like one half of the
// validator: what it did to its caller's state was invisible at the call site,
// and the bool it returned said only whether it had already recorded something
// somewhere else.
func parsePrefix(field, value string) (netip.Prefix, string) {
	if value == "" {
		return netip.Prefix{}, field + " is required"
	}

	prefix, err := netip.ParsePrefix(value)
	if err != nil {
		return netip.Prefix{}, fmt.Sprintf("%s %q is not a CIDR: %v", field, value, err)
	}

	if prefix.Addr() != prefix.Masked().Addr() {
		return netip.Prefix{}, fmt.Sprintf("%s %q has host bits set, did you mean %s?", field, value, prefix.Masked())
	}

	return prefix, ""
}

// contains reports whether inner sits wholly inside outer.
//
// netip.Prefix offers Overlaps and Contains, and neither one is this question:
// Overlaps is true for ranges that merely intersect, and Contains takes an
// address rather than a prefix. So the check has to be written, and the
// arithmetic is the whole of it — a shorter prefix covers more, so outer must
// not be longer than inner, and inner's base address must fall inside outer.
//
// It was Overlaps, which accepted a nodeSubnet that CONTAINS ipRange rather
// than sitting in it: 10.0.0.0/8 against an ipRange of 10.0.0.0/16 intersects,
// so validation passed and the message saying "is not inside" never printed.
// Hetzner then refused the subnet during the apply that had already created
// the network — the half-built-cluster failure ValidateServerTypes exists to
// move to plan time.
//
// It also restores the reason nodeSubnet is left out of the disjointness list
// above: that list stands for it only while it is genuinely inside ipRange.
func contains(outer, inner netip.Prefix) bool {
	return outer.Bits() <= inner.Bits() && outer.Contains(inner.Masked().Addr())
}

// record keeps a problem if there is one, and answers whether the value is
// usable by the checks that follow.
func record(problems *[]string, problem string) bool {
	if problem == "" {
		return true
	}

	*problems = append(*problems, problem)

	return false
}

// validateConfigContract refuses a contract the nodes cannot honour: Talos
// keeps working with configuration generated for an older version, never a
// newer one.
func (t *Topology) validateConfigContract() []string {
	if t.Talos.ConfigVersion == nil {
		return nil
	}

	contract := *t.Talos.ConfigVersion
	if !semverish.MatchString(contract) {
		return []string{fmt.Sprintf("talos.configVersion %q must look like v1.13.10", contract)}
	}

	running, runningErr := semver.NewVersion(t.Talos.Version)
	generated, generatedErr := semver.NewVersion(contract)

	if runningErr != nil || generatedErr != nil {
		return nil // talos.version's own check reports it
	}

	if generated.GreaterThan(running) {
		return []string{fmt.Sprintf(
			"talos.configVersion %s is newer than talos.version %s: nodes run configuration generated for "+
				"their own version or an older one, never a newer one", contract, t.Talos.Version)}
	}

	return nil
}
