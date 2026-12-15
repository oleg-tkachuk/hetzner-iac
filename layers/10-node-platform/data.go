// The data half of this layer: what each chart's values template is rendered
// with, and the numbers only these functions read.
//
// Split out of main.go for the reason create.go was.
package main

import (
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/charts"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/platform"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumix"
)

// OperatorReplicasWanted is how many Cilium operator replicas to run wherever
// there is somewhere to run them.
const OperatorReplicasWanted = 2

// operatorReplicas caps the operator at one replica per control-plane node.
//
// Each replica binds a host port, so two cannot share a node: on a single-node
// cluster the second stays Pending for ever, reporting `didn't have free ports
// for the requested pod ports` and leaving a permanently red pod in
// `kubectl get pods -A` — which teaches a reader to ignore red pods.
//
// No absent case: internal/pkg/clusterref gates every output on the producer's contract
// version, so by the time a count arrives here the tier has been established
// to publish one. A count below one is a broken producer, and sizing against
// it would scale a working operator to nothing.
func operatorReplicas(controlPlaneCount int) int {
	if controlPlaneCount < 1 {
		return OperatorReplicasWanted
	}

	return min(controlPlaneCount, OperatorReplicasWanted)
}

// The cilium values live in internal/pkg/charts/cilium.yaml.tmpl.
//
// It is a named function rather than an inline literal so the settings that
// are coupled to decisions made in the cluster tier can be asserted in a test.
// A mismatch in any of them does not fail an apply — it produces a cluster
// that comes up and then misbehaves:
//
//   - kubeProxyReplacement must be on, because Talos was configured with
//     kube-proxy disabled. Without it there is no service dataplane at all and
//     every ClusterIP silently blackholes.
//   - k8sServiceHost and k8sServicePort are where the cluster tier says the
//     API is reachable from the host network. On Talos that is KubePrism on
//     localhost, a node-local load balancer over the control plane, so Cilium
//     keeps working while a control-plane node is replaced. On K3s it is the
//     API load balancer's private address, or the only control-plane node's.
//   - Native routing depends on the hcloud CCM's route controller, enabled in
//     this layer. With routes but no native routing the packets are
//     encapsulated for no reason; with native routing but no routes they are
//     dropped.
//
// CiliumData resolves what the cilium template needs.
//
// Separated from the component so a test can render the template without a
// Pulumi run.
func CiliumData(
	podCIDR pulumi.StringInput,
	controlPlaneCount pulumi.IntInput,
	routingMode pulumi.StringInput,
	apiHost pulumi.StringInput,
	apiPort pulumi.IntInput,
) pulumi.Output {
	// Apply3 takes the three outputs as TYPED arguments. The pulumi.All form
	// it replaces handed the callback a []any and left all three to be
	// recovered by position: two of them are strings, so swapping the CIDR and
	// the routing mode still compiles, still runs, and configures Cilium with
	// a routing mode of "10.244.0.0/16".
	return pulumix.Apply5(
		podCIDR.ToStringOutput(), controlPlaneCount.ToIntOutput(), routingMode.ToStringOutput(),
		apiHost.ToStringOutput(), apiPort.ToIntOutput(),
		func(podCIDR string, controlPlaneCount int, routingMode string, apiHost string, apiPort int) any {
			return charts.CiliumValues{
				PodCIDR:          podCIDR,
				APIHost:          apiHost,
				APIPort:          apiPort,
				OperatorReplicas: operatorReplicas(controlPlaneCount),
				RoutingMode:      routingMode,
			}
		},
	)
}

// CSIData resolves what the hcloud-csi template needs.
//
// Separated from the component so a test can render the template without a
// Pulumi run, the same shape as CiliumData and CCMData.
//
// The class names are not optional, and leaving them out is not a compile
// error: a struct field this does not set is the zero string, the template
// renders `name:` with nothing after it, and Pulumi's own diff showed exactly
// that — `name: <null>` on a storage class the chart would then have created
// unnamed. Caught by a preview against a live stack, which is why
// TestCSIData_CarriesBothStorageClasses exists.
func CSIData(location pulumi.StringInput) pulumi.Output {
	return location.ToStringOutput().ApplyT(func(name string) any {
		return charts.HcloudCSIValues{
			Location:             name,
			StorageClass:         platform.StorageClass,
			StorageClassDatabase: platform.StorageClassDatabase,
		}
	})
}

// CCMData resolves what the cloud-controller-manager template needs.
func CCMData(podCIDR pulumi.StringInput) pulumi.Output {
	return podCIDR.ToStringOutput().ApplyT(func(cidr string) any {
		return charts.CCMValues{PodCIDR: cidr}
	})
}
