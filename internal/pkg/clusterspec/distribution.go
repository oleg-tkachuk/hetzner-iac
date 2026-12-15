package clusterspec

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The Kubernetes distributions a topology can ask for.
//
// One topology schema serves both, because almost all of it — placement,
// network, control-plane and worker-pool shape — describes Hetzner, not the
// distribution. What differs is one block (talos or k3s) and the project that
// reads the file: infra/cluster builds Talos, infra/cluster-k3s builds K3s,
// and each refuses the other's topology rather than half-building it.
const (
	DistributionTalos = "talos"
	DistributionK3s   = "k3s"
)

// Distributions lists every accepted value of the distribution field.
var Distributions = []string{DistributionTalos, DistributionK3s}

// DefaultDistribution is what an omitted field means, so every topology
// written before the field existed keeps describing the Talos cluster it did.
const DefaultDistribution = DistributionTalos

// K3sClusterDir is the Pulumi project that builds a K3s cluster: the
// counterpart of ClusterDir, holding its own cluster.<stack>.yaml files.
const K3sClusterDir = "infra/cluster-k3s"

// K3sClusterResourceType is the component a K3s cluster tier registers: what
// tells the policy pack a stack holds a K3s cluster rather than a Talos one.
const K3sClusterResourceType = Name + ":cluster:K3sCluster"

// DefaultK3sImage is the stock Hetzner image a K3s node boots. K3s installs on
// a general-purpose OS through cloud-init, so there is nothing to bake.
const DefaultK3sImage = "ubuntu-24.04"

// K3sSpec pins the K3s release and what it runs on.
type K3sSpec struct {
	// Version is the K3s release, e.g. v1.37.1+k3s1. It also fixes the
	// Kubernetes version, so kubernetes.version may only repeat it.
	Version string `json:"version"`
	// Architecture is x86 or arm, as for Talos: it picks the server types.
	Architecture string `json:"architecture,omitempty"`
	// Image is the Hetzner OS image the nodes boot. Default ubuntu-24.04.
	Image string `json:"image,omitempty"`
}

// k3sVersion is a K3s release tag: the Kubernetes version plus the K3s build.
var k3sVersion = regexp.MustCompile(`^(v\d+\.\d+\.\d+)\+k3s\d+$`)

// K3sKubernetesVersion is the Kubernetes version a K3s release ships, or ""
// when the release does not parse.
func K3sKubernetesVersion(release string) string {
	match := k3sVersion.FindStringSubmatch(release)
	if match == nil {
		return ""
	}

	return match[1]
}

// IsK3s reports whether the topology describes a K3s cluster.
func (t *Topology) IsK3s() bool {
	return t.Distribution == DistributionK3s
}

// Architecture is the CPU architecture the nodes run, from whichever
// distribution block the topology uses.
func (t *Topology) Architecture() string {
	if t.IsK3s() {
		return t.K3s.Architecture
	}

	return t.Talos.Architecture
}

// architectureField names the field Architecture reads, for error messages.
func (t *Topology) architectureField() string {
	if t.IsK3s() {
		return "k3s.architecture"
	}

	return "talos.architecture"
}

// applyDistributionDefaults fills the distribution and its block. It runs
// before the server-type defaults, which are derived from the architecture.
func (t *Topology) applyDistributionDefaults() {
	setIfEmpty(&t.Distribution, DefaultDistribution)

	if !t.IsK3s() {
		setIfEmpty(&t.Talos.Architecture, DefaultArchitecture)
		setIfEmpty(&t.Kubernetes.Version, DefaultKubernetesVersion)

		return
	}

	setIfEmpty(&t.K3s.Architecture, DefaultArchitecture)
	setIfEmpty(&t.K3s.Image, DefaultK3sImage)
	// The release decides the Kubernetes version; an empty field takes it so
	// every reader of Kubernetes.Version sees the real one.
	setIfEmpty(&t.Kubernetes.Version, K3sKubernetesVersion(t.K3s.Version))
}

// validateDistribution checks the distribution and the block that belongs to
// it, and that the other block is absent.
func (t *Topology) validateDistribution() []string {
	if !slices.Contains(Distributions, t.Distribution) {
		return []string{fmt.Sprintf("distribution %q must be %s",
			t.Distribution, strings.Join(Distributions, " or "))}
	}

	if !t.IsK3s() {
		if t.K3s != (K3sSpec{}) {
			return []string{"k3s is set, but distribution is talos: remove it or set distribution: k3s"}
		}

		return t.validateTalosVersions()
	}

	var problems []string

	if t.Talos != (TalosSpec{}) {
		problems = append(problems, "talos is set, but distribution is k3s: remove it")
	}

	kubernetes := K3sKubernetesVersion(t.K3s.Version)
	if kubernetes == "" {
		problems = append(problems, fmt.Sprintf("k3s.version %q must look like v1.37.1+k3s1", t.K3s.Version))
	} else if t.Kubernetes.Version != kubernetes {
		problems = append(problems, fmt.Sprintf(
			"kubernetes.version %s disagrees with k3s.version %s, which ships %s: leave it empty",
			t.Kubernetes.Version, t.K3s.Version, kubernetes))
	}

	if !t.PublicIPv4Enabled() {
		problems = append(problems, "network.publicIPv4 is off, but K3s nodes download their release "+
			"at first boot and have no other route out")
	}

	if t.K3s.Image == "" {
		problems = append(problems, "k3s.image is empty")
	}

	return problems
}

// ExpectDistribution refuses a topology meant for the other cluster project.
func (t *Topology) ExpectDistribution(want string) error {
	if t.Distribution == want {
		return nil
	}

	dir := ClusterDir
	if t.IsK3s() {
		dir = K3sClusterDir
	}

	return fmt.Errorf("topology %s describes a %s cluster, which %s builds, not this project",
		t.Metadata.Name, t.Distribution, dir)
}
