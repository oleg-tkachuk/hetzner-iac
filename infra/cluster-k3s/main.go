// Command hetzner-cluster-k3s provisions the K3s cluster tier.
//
// The counterpart of infra/cluster-k8s for a K3s topology. It publishes the same
// versioned contract, so a layer reads this stack exactly as it reads the
// Talos one; talosconfig is exported empty, because the contract is total.
//
// Bring-up:
//
//	cd infra/cluster-k3s
//	cp cluster.example.yaml cluster.dev.yaml   # then edit adminCIDRs
//	pulumi stack init dev
//	pulumi config set --secret hcloud:token <token>
//	task cluster-k3s:secrets stack=dev          # once: the cluster's CAs
//	pulumi up
package main

import (
	"errors"
	"fmt"
	"io/fs"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterref"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/hcloudtoken"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/hetzner"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/pulumilog"

	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/config"
)

// Operator-facing outputs, outside the versioned contract for the reason
// infra/cluster-k8s gives.
const (
	OutputControlPlaneAddresses = "controlPlaneAddresses"
	OutputKubernetesVersion     = "kubernetesVersion"
)

func main() {
	pulumi.Run(program)
}

func program(ctx *pulumi.Context) error {
	path := clusterspec.TopologyFile(ctx.Stack())

	topology, err := clusterspec.LoadTopology(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("no topology for stack %q: create %s", ctx.Stack(), path)
		}

		return err
	}

	if distErr := topology.ExpectDistribution(clusterspec.DistributionK3s); distErr != nil {
		return distErr
	}

	secrets, err := k3sSecrets(ctx)
	if err != nil {
		return err
	}

	report(pulumilog.New(ctx), topology)

	cluster, err := hetzner.NewK3sCluster(ctx, topology.Metadata.Name, &hetzner.K3sClusterArgs{
		Topology: topology,
		Secrets:  secrets,
	})
	if err != nil {
		return err
	}

	for name, value := range exports(topology, cluster, clusterToken(ctx)) {
		ctx.Export(name, value)
	}

	for name, value := range information(topology, cluster) {
		ctx.Export(name, value)
	}

	return nil
}

// k3sSecrets is the CA bundle from stack config, refused up front when it is
// missing: without it there is no CA to seed and no kubeconfig to write.
func k3sSecrets(ctx *pulumi.Context) (pulumi.StringOutput, error) {
	if config.Get(ctx, clusterspec.K3sSecretsConfigKey) == "" {
		return pulumi.StringOutput{}, fmt.Errorf(
			"stack %s has no %s in its config: generate the cluster's CAs first with\n"+
				"  task cluster-k3s:secrets stack=%s",
			ctx.Stack(), clusterspec.K3sSecretsConfigKey, ctx.Stack())
	}

	return config.GetSecret(ctx, clusterspec.K3sSecretsConfigKey), nil
}

// report says out loud what the topology decided.
func report(log *pulumilog.Logger, topology *clusterspec.Topology) {
	workers := topology.TotalWorkers()

	log.Step("control-plane", fmt.Sprintf("%d node(s) of %s in %s",
		topology.ControlPlane.Count, topology.ControlPlane.ServerType, topology.Placement.Location))

	if topology.APILoadBalanced() {
		log.Step("api", "reached through a load balancer of type "+topology.ControlPlane.APILoadBalancerType)
	} else {
		log.Skipped("api", "one control-plane node, so it is its own endpoint and no load balancer is created")
	}

	if workers == 0 {
		log.Step("scheduling", "no worker pools, so workloads are allowed on the control plane")
	} else {
		log.Step("workers", fmt.Sprintf("%d node(s) across %d pool(s)", workers, len(topology.WorkerPools)))
	}

	log.Step("k3s", topology.K3s.Version+" "+topology.K3s.Architecture+" on "+topology.K3s.Image)
}

// exports pairs every output name in the contract with this tier's value.
func exports(topology *clusterspec.Topology, cluster *hetzner.K3sCluster, token pulumi.StringInput) map[string]pulumi.Input {
	return map[string]pulumi.Input{
		clusterref.OutputContractVersion: pulumi.Int(clusterref.ContractVersion),
		clusterref.OutputKubeconfig:      cluster.Kubeconfig,

		// K3s has no Talos API. Exported empty, because the contract is total.
		clusterref.OutputTalosconfig: pulumi.ToSecret(pulumi.String("")),

		clusterref.OutputEndpoint:          cluster.Endpoint,
		clusterref.OutputAPILoadBalancerIP: cluster.APILoadBalancerIP,
		clusterref.OutputNetworkID:         cluster.NetworkID,
		clusterref.OutputNodeSubnet:        pulumi.String(topology.Network.NodeSubnet),
		clusterref.OutputPodCIDR:           cluster.PodCIDR,
		clusterref.OutputServiceCIDR:       cluster.ServiceCIDR,
		clusterref.OutputControlPlaneCount: pulumi.Int(topology.ControlPlane.Count),
		clusterref.OutputRoutingMode:       pulumi.String(topology.Network.RoutingMode),
		clusterref.OutputDomain:            pulumi.String(topology.Metadata.Domain),
		clusterref.OutputDNSZone:           pulumi.String(topology.Metadata.DNSZone),
		clusterref.OutputClusterName:       pulumi.String(topology.Metadata.Name),
		clusterref.OutputLocation:          pulumi.String(topology.Placement.Location),
		clusterref.OutputHcloudToken:       token,
		clusterref.OutputIngressIPv4ID:     cluster.IngressIPv4ID,
		clusterref.OutputIngressIPv6ID:     cluster.IngressIPv6ID,

		// No KubePrism: Cilium reaches the API at its private address.
		clusterref.OutputDistribution:   pulumi.String(clusterspec.DistributionK3s),
		clusterref.OutputAPIServiceHost: cluster.APIServiceHost,
		clusterref.OutputAPIServicePort: pulumi.Int(clusterspec.PortKubeAPI),

		// What 10-node-platform's upgrade Plans roll every node to.
		clusterref.OutputK3sVersion: pulumi.String(topology.K3s.Version),
	}
}

// information pairs every operator-facing output name with its value.
func information(topology *clusterspec.Topology, cluster *hetzner.K3sCluster) map[string]pulumi.Input {
	return map[string]pulumi.Input{
		OutputControlPlaneAddresses: cluster.NodeAddresses,
		OutputKubernetesVersion:     pulumi.String(topology.Kubernetes.Version),
	}
}

// clusterToken is the Hetzner token as the contract publishes it, for the
// reason infra/cluster-k8s's clusterToken gives.
func clusterToken(ctx *pulumi.Context) pulumi.StringOutput {
	log := pulumilog.New(ctx)

	if config.Get(ctx, hcloudtoken.TokenConfigKey) == "" {
		log.Warn("hcloud-token",
			"not in stack config, so it is exported empty: layers needing it must set their own")

		return pulumi.String("").ToStringOutput()
	}

	log.Done("hcloud-token", "exported for the layers that call the Hetzner API")

	return config.GetSecret(ctx, hcloudtoken.TokenConfigKey)
}
