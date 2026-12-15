// Package clusterref is the contract between the cluster tier and the layers
// that deploy onto it.
//
// Layers are separate Pulumi projects so each can be applied on its own. What
// they share is this: the cluster tier exports a fixed set of output names,
// and a layer reads them through a StackReference. Naming those outputs in one
// place is what stops the contract from being a set of string literals
// scattered across five programs, where a rename in the producer fails at
// apply time in the consumer.
//
// # Why the contract is versioned
//
// A stack applied before an output existed simply does not have it, and a
// StackReference resolves an absent output as an error deep inside an apply.
// Handling that per output does not scale: with twelve of them a consumer
// faces four thousand partially-filled shapes, each needing its own fallback
// and its own message. Two outputs were added in one day and each grew its
// own, worded differently.
//
// So one output answers it for all of them. ContractVersion says which shape
// the producer speaks, every output is gated on it, and a stale cluster stack
// produces one error naming one command. Adding an output is then a version
// bump rather than a new fallback in every layer that reads the tier.
//
// The contract is also total: every declared output is always exported, empty
// if there is nothing to put in it. A conditionally exported output would make
// its own absence a state each consumer handles separately, which is the thing
// the gate exists to abolish.
//
// What this does not remove is the ordering: the tier must be applied before a
// layer can read what it publishes. That is inherent to keeping the layers
// independently appliable, and the only way out would be to merge the stacks.
// What it removes is having to reason about that ordering once per output.
package clusterref

import (
	"fmt"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// ContractVersion is the shape of the outputs below.
//
// Bump it in the same commit that adds, removes or repurposes an output.
// TestDeclared_ListsEveryOutputConstant pins the set, so a change to it fails
// until this is deliberate.
//
// v2 added nodeSubnet. Traefik accepts a PROXY protocol header only from
// addresses it is told to trust, and the Hetzner load balancer reaches the
// nodes over the private network — so the ingress layer needs the subnet the
// nodes sit in, and deriving it from a default would be a second copy of a
// value the topology already decides.
//
// v3 added domain and dnsZone, for the same reason one step further out. Two layers must
// spell it identically — 40-ingress points DNS records at its load balancer
// and 50-gitops gives Argo CD its hostname — and a value each stack holds its
// own copy of is a value that drifts. The drift is silent: an Ingress for one
// name behind a record for another is accepted by everything and serves
// nothing.
//
// v4 added ingressIpv4Id and ingressIpv6Id. The ingress load balancer lives in
// 40-ingress and its addresses must outlive it, so the tier keeps them as
// Primary IPs and the layer creates the load balancer on them.
//
// v5 added distribution, apiServiceHost and apiServicePort, when K3s joined
// Talos as a cluster tier. The CNI reaches the API server somewhere the
// distribution decides — KubePrism on the node for Talos, the API's private
// address for K3s — so the tier publishes it instead of 10-node-platform
// assuming Talos. talosconfig stays in the contract and is empty on K3s,
// because the contract is total.
//
// v6 added k3sVersion, for K3s upgrades. 10-node-platform writes the
// system-upgrade-controller Plans that roll nodes to a release, and the
// topology is where the release is declared: a second copy in the layer's
// config is a second answer to "which K3s runs here". Empty on Talos.
const ContractVersion = 6

// Output names exported by the cluster tier. Renaming one is a breaking change
// to every layer, which is why they are constants rather than literals.
const (
	OutputContractVersion   = "contractVersion"
	OutputKubeconfig        = "kubeconfig"
	OutputTalosconfig       = "talosconfig"
	OutputEndpoint          = "endpoint"
	OutputAPILoadBalancerIP = "apiLoadBalancerIp"
	OutputNetworkID         = "networkId"
	OutputNodeSubnet        = "nodeSubnet"
	OutputPodCIDR           = "podCidr"
	OutputServiceCIDR       = "serviceCidr"
	OutputClusterName       = "clusterName"
	OutputLocation          = "location"
	OutputHcloudToken       = "hcloudToken"
	OutputControlPlaneCount = "controlPlaneCount"
	OutputRoutingMode       = "routingMode"
	OutputDomain            = "domain"
	OutputDNSZone           = "dnsZone"
	OutputIngressIPv4ID     = "ingressIpv4Id"
	OutputIngressIPv6ID     = "ingressIpv6Id"
	OutputDistribution      = "distribution"
	OutputAPIServiceHost    = "apiServiceHost"
	OutputAPIServicePort    = "apiServicePort"
	OutputK3sVersion        = "k3sVersion"
)

// ProbeLocation is the Hetzner location every test fixture and every render
// probe uses, and it is one spelling on purpose.
//
// It was sixteen literals — three fixtures in internal/pkg/clusterspec, one each
// in internal/pkg/layer, this package and layers/10-node-platform, three in
// tools/image, two in tools/topology, plus the CSI render probe in
// internal/pkg/charts and the template probe in internal/pkg/values.
// Every one wrote `hel1`.
//
// A fixture inventing its own is not harmless. The topology validator rejects
// a location it does not know, so a fixture naming one tests a cluster that
// cannot exist and reports green.
//
// HERE RATHER THAN IN internal/pkg/platform, and the axis is the reason. That
// package names what two PEER LAYERS must spell identically — a storage class
// one registers and another claims. A location is not horizontal: the cluster
// tier declares it in the topology, validates it, and publishes it, and the
// layers only read it. That is this package's whole subject, and
// OutputLocation above is the name it travels under. It was in platform first,
// which put a vertical contract on the horizontal axis.
//
// Three tests hold it, all in internal/ci because they cross packages: it is
// a member of hetzner.Locations, it is what the JSON schema's enum accepts,
// and it is what infra/cluster-k8s/cluster.example.yaml actually names — the
// committed cluster config, which is where a location comes from.
//
// Nothing in production reads it. The real location travels
// placement.location → hetzner.Topology → OutputLocation → Cluster.Location,
// and the layers that need it — the ingress load balancer, the Storage Box,
// the CSI controller — take it from there.
const ProbeLocation = "hel1"

// Declared is every output the cluster tier must export, in one list so the
// producer and the consumer cannot drift apart. A constant added above without
// a line here fails TestDeclared_ListsEveryOutputConstant; a line here the
// tier does not export fails infra/cluster-k8s's
// TestExports_CoverEveryDeclaredOutput. Either way a test rather than an
// apply.
var Declared = []string{
	OutputContractVersion,
	OutputKubeconfig,
	OutputTalosconfig,
	OutputEndpoint,
	OutputAPILoadBalancerIP,
	OutputNetworkID,
	OutputNodeSubnet,
	OutputPodCIDR,
	OutputServiceCIDR,
	OutputClusterName,
	OutputLocation,
	OutputHcloudToken,
	OutputControlPlaneCount,
	OutputRoutingMode,
	OutputDomain,
	OutputDNSZone,
	OutputIngressIPv4ID,
	OutputIngressIPv6ID,
	OutputDistribution,
	OutputAPIServiceHost,
	OutputAPIServicePort,
	OutputK3sVersion,
}

// Cluster is the resolved view of the cluster tier's outputs.
//
// Every field is required. None is a pointer and none has a fallback: the
// version gate has already established that the producer speaks this shape, so
// a field missing anyway is a broken producer rather than an old one.
type Cluster struct {
	// Kubeconfig is cluster-admin. It stays a secret output all the way
	// through: a layer that logs it, or exports it again unwrapped, leaks it
	// into that layer's state.
	Kubeconfig pulumi.StringOutput
	Endpoint   pulumi.StringOutput
	NetworkID  pulumi.IntOutput

	// NodeSubnet is the private range the nodes are addressed in. A consumer
	// needs it to decide which source addresses to trust: the load balancer
	// reaches the nodes from inside this range, and Traefik rejects a PROXY
	// header from anywhere it is not told about.
	NodeSubnet pulumi.StringOutput

	PodCIDR     pulumi.StringOutput
	ServiceCIDR pulumi.StringOutput
	ClusterName pulumi.StringOutput
	Location    pulumi.StringOutput

	// HcloudToken is the Hetzner API token the cluster tier was built with,
	// re-exported so a layer that must call the Hetzner API does not need a
	// second copy of the same credential in its own config. It travels the
	// channel that already carries the kubeconfig and the talosconfig, both
	// strictly more powerful.
	//
	// Empty when the tier itself has no token in stack config — a cluster
	// built from an environment variable. A consumer that needs it says so.
	HcloudToken pulumi.StringOutput

	// RoutingMode is how the topology says pod traffic crosses nodes: native or
	// tunnel. The CNI layer needs it because Cilium is what implements the
	// choice, and the cluster tier is where it is declared — the two must agree
	// or the cluster has a datapath nobody configured.
	RoutingMode pulumi.StringOutput
	// Domain is the public DNS name this environment is reached at, empty
	// until the topology names one. Every consumer says so when it is empty
	// rather than failing: a cluster with no domain is the normal state of a
	// new environment.
	Domain pulumi.StringOutput
	// DNSZone is the zone as delegated to Hetzner, empty when the domain's
	// authoritative DNS is somewhere else — a supported state, and one the
	// ingress layer reports rather than failing on.
	DNSZone pulumi.StringOutput

	// IngressIPv4ID and IngressIPv6ID are the Primary IPs the ingress load
	// balancer is created on. The tier keeps them so a replaced load balancer
	// comes back on the addresses the domain's records name.
	IngressIPv4ID pulumi.IntOutput
	IngressIPv6ID pulumi.IntOutput

	// ControlPlaneCount is how many control-plane nodes the topology declares.
	// A consumer needs it to size anything that cannot put two replicas on one
	// node — Cilium's operator binds a host port, so it is one.
	ControlPlaneCount pulumi.IntOutput

	// Distribution is talos or k3s. APIServiceHost and APIServicePort are
	// where host-network components such as the CNI reach the API server
	// before any Service exists.
	Distribution   pulumi.StringOutput
	APIServiceHost pulumi.StringOutput
	APIServicePort pulumi.IntOutput

	// K3sVersion is the K3s release the topology declares, e.g.
	// v1.37.1+k3s1, and empty on Talos. The node-platform layer rolls every
	// node to it through system-upgrade-controller.
	K3sVersion pulumi.StringOutput

	// ContractCheck resolves to the producer's contract version, or fails with
	// the command that republishes it.
	//
	// A separate field rather than something every value is routed through,
	// and that distinction is the whole lesson of this type. Routing the
	// values through it put the check into the kubernetes provider's INPUTS,
	// so the provider's identity changed and Pulumi planned to replace it —
	// and with it every release and secret in every layer. On a live cluster
	// that is the CNI, the cloud controller manager and the CSI driver being
	// destroyed and recreated to improve an error message.
	//
	// internal/pkg/layer exports it, which is what makes the engine await it: an output
	// nothing consumes is never resolved, so the error would never surface.
	ContractCheck pulumi.IntOutput

	// stack is kept for K3sRelease, the one value a layer must know before it
	// decides which resources exist.
	stack *pulumi.StackReference
}

// K3sRelease is K3sVersion read now rather than as an output, and empty on
// Talos.
//
// A layer can only decline a component from a plain value: an output decides
// what a resource contains, never whether it is declared. 10-node-platform
// installs system-upgrade-controller and its Plans on K3s alone, so it needs
// the answer while the program is still declaring resources. The stack
// reference resolves during preview too, so the plan shows the decision.
//
// A producer older than v6 has no such output, which reads as empty here —
// and ContractCheck fails that run anyway.
func (c *Cluster) K3sRelease() (string, error) {
	details, err := c.stack.GetOutputDetails(OutputK3sVersion)
	if err != nil {
		return "", fmt.Errorf("stack reference output %q: %w", OutputK3sVersion, err)
	}

	switch value := details.Value.(type) {
	case nil:
		return "", nil
	case string:
		return value, nil
	default:
		return "", fmt.Errorf("stack reference output %q: expected a string, got %T", OutputK3sVersion, value)
	}
}

// Resolve reads the cluster tier's outputs from another stack.
//
// ref is a fully qualified stack name — <org>/<project>/<stack>, e.g.
// acme/hetzner-cluster/prod. It is configuration rather than a constant
// because the same layer code deploys against staging and production.
func Resolve(ctx *pulumi.Context, ref string) (*Cluster, error) {
	if ref == "" {
		return nil, fmt.Errorf("cluster stack reference is empty: set `clusterStackRef` to <org>/<project>/<stack>")
	}

	stack, err := pulumi.NewStackReference(ctx, ref, nil)
	if err != nil {
		return nil, fmt.Errorf("stack reference %q: %w", ref, err)
	}

	return &Cluster{
		// The check is a field, not a wrapper. See ContractCheck.
		ContractCheck: publishedVersion(stack, ref),

		// The typed accessors keep the secretness of the kubeconfig and the
		// token intact, which a manual ApplyT(string) round-trip would quietly
		// drop.
		Kubeconfig:        stack.GetStringOutput(pulumi.String(OutputKubeconfig)),
		Endpoint:          stack.GetStringOutput(pulumi.String(OutputEndpoint)),
		NetworkID:         stack.GetIntOutput(pulumi.String(OutputNetworkID)),
		NodeSubnet:        stack.GetStringOutput(pulumi.String(OutputNodeSubnet)),
		PodCIDR:           stack.GetStringOutput(pulumi.String(OutputPodCIDR)),
		ServiceCIDR:       stack.GetStringOutput(pulumi.String(OutputServiceCIDR)),
		ClusterName:       stack.GetStringOutput(pulumi.String(OutputClusterName)),
		Location:          stack.GetStringOutput(pulumi.String(OutputLocation)),
		HcloudToken:       stack.GetStringOutput(pulumi.String(OutputHcloudToken)),
		ControlPlaneCount: stack.GetIntOutput(pulumi.String(OutputControlPlaneCount)),
		RoutingMode:       stack.GetStringOutput(pulumi.String(OutputRoutingMode)),
		Domain:            stack.GetStringOutput(pulumi.String(OutputDomain)),
		DNSZone:           stack.GetStringOutput(pulumi.String(OutputDNSZone)),
		IngressIPv4ID:     stack.GetIntOutput(pulumi.String(OutputIngressIPv4ID)),
		IngressIPv6ID:     stack.GetIntOutput(pulumi.String(OutputIngressIPv6ID)),
		Distribution:      stack.GetStringOutput(pulumi.String(OutputDistribution)),
		APIServiceHost:    stack.GetStringOutput(pulumi.String(OutputAPIServiceHost)),
		APIServicePort:    stack.GetIntOutput(pulumi.String(OutputAPIServicePort)),
		K3sVersion:        stack.GetStringOutput(pulumi.String(OutputK3sVersion)),

		stack: stack,
	}, nil
}

// publishedVersion reads the producer's contract version, or fails with the
// command that publishes it.
//
// This is the one place an absent output is an ordinary state rather than a
// defect: a stack applied before versioning existed has no such output, which
// means version zero. Every other output can then be read with the typed
// accessor that fails an absent one, because this has already ruled it out.
func publishedVersion(stack *pulumi.StackReference, ref string) pulumi.IntOutput {
	// The legacy ApplyT, and pulumix.ApplyErr is wrong here — the one place in
	// this repository where it is. pulumix resolves its argument before
	// calling: `await expected interface {}, got <nil>` is a panic inside the
	// engine, not an error this function could report. The absent output is
	// exactly what this reads, so the callback has to be the one that sees the
	// nil. The assertion below is unchecked for the same reason it is correct:
	// ApplyT's result type follows from the callback's signature, two lines up.
	return stack.GetOutput(pulumi.String(OutputContractVersion)).
		ApplyT(func(value any) (int, error) {
			published := 0

			switch typed := value.(type) {
			case nil:
			case float64:
				// Pulumi sends JSON numbers as float64.
				published = int(typed)
			case int:
				published = typed
			default:
				return 0, fmt.Errorf("stack reference output %q: expected a number, got %T",
					OutputContractVersion, value)
			}

			if published < ContractVersion {
				return 0, fmt.Errorf(
					"the cluster stack %s publishes contract v%d, and this layer needs v%d.\n"+
						"Apply the cluster tier so it republishes what the layers read:\n"+
						"  task cluster:apply stack=<stack>",
					ref, published, ContractVersion)
			}

			// Newer is refused as well. A bump is an output added, removed or
			// repurposed, so a tier applied from a newer checkout may no
			// longer publish what this one reads — and an absent output fails
			// deep inside the apply, which is what the version exists to stop.
			if published > ContractVersion {
				return 0, fmt.Errorf(
					"the cluster stack %s publishes contract v%d, and this checkout reads v%d.\n"+
						"The cluster tier was applied from a newer checkout: update this one\n"+
						"before applying a layer against it",
					ref, published, ContractVersion)
			}

			return published, nil
		}).(pulumi.IntOutput)
}
