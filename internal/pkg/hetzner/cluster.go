// Package hetzner builds a Talos-based Kubernetes cluster on Hetzner Cloud:
// the private network, the public-interface firewall, the control plane and
// the worker pools.
//
// Hetzner has no managed Kubernetes, so this package builds the cluster rather
// than requesting one. It stops at "a Kubernetes API that answers": the CNI is
// not installed here, it belongs to layers/10-node-platform, because a cluster
// and its CNI have different lifecycles and pinning them together makes a CNI
// upgrade a cluster change.
//
// Pulumi resources only. What a cluster IS — the topology, its validation, the
// labels, the machine-config patches — is internal/pkg/clusterspec, which needs
// no provider and which the command-line tools read without linking one.
package hetzner

import (
	"fmt"
	"strconv"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/pulumiopts"

	"github.com/pulumi/pulumi-hcloud/sdk/go/hcloud"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumix"
	talosclient "github.com/pulumiverse/pulumi-talos/sdk/go/talos/client"
	talosmachine "github.com/pulumiverse/pulumi-talos/sdk/go/talos/machine"
)

// Cluster is a complete Talos Kubernetes cluster on Hetzner Cloud: the private
// network, the perimeter firewall, the control plane, the worker pools and the
// credentials to reach them.
//
// It stops at "a Kubernetes API that answers". No CNI is installed — the
// layers/10-node-platform owns that — so nodes stay NotReady until it runs. That
// intended handover point, not an incomplete cluster.
type Cluster struct {
	pulumi.ResourceState

	Network      *Network      `pulumi:"-"`
	Firewall     *Firewall     `pulumi:"-"`
	ControlPlane *ControlPlane `pulumi:"-"`
	WorkerPools  []*WorkerPool `pulumi:"-"`

	// Kubeconfig and Talosconfig are both cluster-admin credentials, hence
	// secret outputs. Talosconfig is the more powerful of the two: it can
	// reset nodes and read etcd.
	Kubeconfig  pulumi.StringOutput `pulumi:"kubeconfig"`
	Talosconfig pulumi.StringOutput `pulumi:"talosconfig"`

	// Endpoint is the API URL the kubeconfig points at, which an operator can
	// reach. APILoadBalancerIP is the load balancer's private address, empty
	// on a single control plane; the nodes reach the API through it.
	Endpoint          pulumi.StringOutput `pulumi:"endpoint"`
	APILoadBalancerIP pulumi.StringOutput `pulumi:"apiLoadBalancerIp"`
	NetworkID         pulumi.IntOutput    `pulumi:"networkId"`
	PodCIDR           pulumi.StringOutput `pulumi:"podCidr"`
	ServiceCIDR       pulumi.StringOutput `pulumi:"serviceCidr"`

	// IngressIPv4ID and IngressIPv6ID are the Primary IPs the ingress load
	// balancer is created on, kept here so they outlive it.
	IngressIPv4ID pulumi.IntOutput `pulumi:"ingressIpv4Id"`
	IngressIPv6ID pulumi.IntOutput `pulumi:"ingressIpv6Id"`

	// TalosImage is the snapshot id a node created now would boot. Not what
	// the running nodes booted: servers ignore changes to their image, so a
	// node keeps the snapshot it was created from across Talos upgrades.
	TalosImage pulumi.StringOutput `pulumi:"talosImage"`
}

// ClusterArgs is the resolved topology plus anything that must not live in a
// committed file.
type ClusterArgs struct {
	Topology *clusterspec.Topology

	// ImageSelector overrides the label selector used to find the Talos
	// snapshot. Empty derives it from the Talos version, which is what
	// `task cluster:image:bake` labels the snapshot with.
	ImageSelector string

	// PublicIPv4 keeps a routable address on every node. Required unless the
	// apply runs from inside the private network, because Talos configuration
	// is pushed over the Talos API.
	PublicIPv4 bool

	// AllowICMP opens ping from the admin CIDRs.
	AllowICMP bool
}

// foundation is what has to exist before any node can: the address plan, the
// private network the nodes take addresses in, and the perimeter around them.
type foundation struct {
	addressing *clusterspec.Addressing
	network    *Network
	firewall   *Firewall
}

// machineConfig is what a node is configured WITH, as against what it runs on:
// the image it boots, the root of trust it joins against, and the two patches
// applied to every machine.
type machineConfig struct {
	image        pulumi.StringOutput
	secrets      *talosmachine.Secrets
	clusterPatch string
	etcdPatch    string
}

// NewCluster builds the whole cluster.
//
// A sequence of steps rather than one body, and the sequence is the point: each
// takes only what the ones before it produced, so the order they have to happen
// in is the order they are written in and nothing is threaded past the step
// that needs it.
func NewCluster(ctx *pulumi.Context, name string, args *ClusterArgs, opts ...pulumi.ResourceOption) (*Cluster, error) {
	if args == nil || args.Topology == nil {
		return nil, fmt.Errorf("NewCluster(%s): topology is required", name)
	}

	topology := args.Topology

	// Before anything is registered. A bad server type used to surface on the
	// eleventh resource, after ten had been created, leaving a half-built
	// cluster in state for the next run to reconcile.
	if err := ValidateServerTypes(ctx, topology); err != nil {
		return nil, err
	}

	component := &Cluster{}
	if err := ctx.RegisterComponentResource(typeCluster, name, component, opts...); err != nil {
		return nil, fmt.Errorf("register %s: %w", typeCluster, err)
	}

	parent := pulumi.Parent(component)

	base, err := newFoundation(ctx, name, args, parent)
	if err != nil {
		return nil, err
	}

	config, err := newMachineConfig(ctx, name, args, parent)
	if err != nil {
		return nil, err
	}

	apiAddress, loadBalancerIP, err := apiEndpointAddress(ctx, name, topology, base, parent)
	if err != nil {
		return nil, err
	}

	controlPlane, err := newControlPlane(ctx, name, args, base, config, apiAddress, parent)
	if err != nil {
		return nil, err
	}

	pools, err := newWorkerPools(ctx, name, args, base, config, controlPlane, parent)
	if err != nil {
		return nil, err
	}

	ingress, err := NewIngressAddresses(ctx, name, topology, parent)
	if err != nil {
		return nil, err
	}

	talosconfig, err := asSecret("talosconfig", talosconfigFor(ctx, topology, config.secrets, controlPlane))
	if err != nil {
		return nil, err
	}

	component.Network = base.network
	component.Firewall = base.firewall
	component.ControlPlane = controlPlane
	component.WorkerPools = pools
	component.Kubeconfig = controlPlane.Kubeconfig
	component.Talosconfig = talosconfig
	component.Endpoint = controlPlane.ClientEndpoint
	component.APILoadBalancerIP = loadBalancerIP
	component.NetworkID = base.network.NetworkID
	component.PodCIDR = pulumi.String(topology.Network.PodCIDR).ToStringOutput()
	component.ServiceCIDR = pulumi.String(topology.Network.ServiceCIDR).ToStringOutput()
	component.IngressIPv4ID = ingress.IPv4ID
	component.IngressIPv6ID = ingress.IPv6ID
	component.TalosImage = config.image

	// Literals, and the same names as the fields' own tags — which is what
	// TestComponentOutputs_AreTheFieldsTheyAreTaggedAs holds, since a Go tag
	// cannot be a constant. Every one of them also reads like
	// clusterref.Output*, and that is not a contract: those are the stack's
	// exported names, which layers and shell read, while these belong to the
	// component and nothing outside this program sees them. They agree because
	// they publish the same values, not because anything requires it.
	if err := ctx.RegisterResourceOutputs(component, pulumi.Map{
		"kubeconfig":        component.Kubeconfig,
		"talosconfig":       component.Talosconfig,
		"endpoint":          component.Endpoint,
		"apiLoadBalancerIp": component.APILoadBalancerIP,
		"networkId":         component.NetworkID,
		"podCidr":           component.PodCIDR,
		"serviceCidr":       component.ServiceCIDR,
		"ingressIpv4Id":     component.IngressIPv4ID,
		"ingressIpv6Id":     component.IngressIPv6ID,
		"talosImage":        component.TalosImage,
	}); err != nil {
		return nil, fmt.Errorf("register cluster outputs: %w", err)
	}

	return component, nil
}

// newFoundation lays out the addresses and creates the network and firewall.
func newFoundation(ctx *pulumi.Context, name string, args *ClusterArgs, parent pulumi.ResourceOption) (foundation, error) {
	topology := args.Topology

	addressing, err := clusterspec.NewAddressing(topology.Network.NodeSubnet, clusterspec.PoolAddressStride)
	if err != nil {
		return foundation{}, err
	}

	network, err := NewNetwork(ctx, name+"-network", &NetworkArgs{
		ClusterName: topology.Metadata.Name,
		IPRange:     topology.Network.IPRange,
		NodeSubnet:  topology.Network.NodeSubnet,
		NetworkZone: topology.Placement.NetworkZone,
	}, parent)
	if err != nil {
		return foundation{}, err
	}

	firewall, err := NewFirewall(ctx, name+"-firewall", &FirewallArgs{
		ClusterName:  topology.Metadata.Name,
		AdminCIDRs:   topology.Network.AdminCIDRs,
		AllowICMP:    args.AllowICMP,
		Distribution: topology.Distribution,
	}, parent)
	if err != nil {
		return foundation{}, err
	}

	return foundation{addressing: addressing, network: network, firewall: firewall}, nil
}

// newMachineConfig resolves the image and builds the root of trust and the
// patches every node is applied.
func newMachineConfig(ctx *pulumi.Context, name string, args *ClusterArgs, parent pulumi.ResourceOption) (machineConfig, error) {
	topology := args.Topology

	// Talos secrets are the cluster's root of trust: the CA keys every node
	// and client certificate descends from. Protect stops a `pulumi destroy`
	// from taking them out from under a cluster that still exists.
	// TalosVersion is read when the bundle is generated and never again: an
	// upgrade that reached this input would plan a replacement of the cluster
	// CA, which only Protect would refuse.
	secrets, err := talosmachine.NewSecrets(ctx, name+"-secrets", &talosmachine.SecretsArgs{
		TalosVersion: pulumi.String(topology.ConfigContract()),
	}, parent, pulumi.Protect(true), pulumi.IgnoreChanges([]string{"talosVersion"}))
	if err != nil {
		return machineConfig{}, fmt.Errorf("talos secrets: %w", err)
	}

	etcdPatch, err := clusterspec.BuildEtcdPatch(topology.Network.NodeSubnet)
	if err != nil {
		return machineConfig{}, err
	}

	clusterPatch, err := clusterspec.BuildClusterPatch(clusterspec.ClusterPatchArgs{
		PodCIDR:     topology.Network.PodCIDR,
		ServiceCIDR: topology.Network.ServiceCIDR,
		NodeSubnet:  topology.Network.NodeSubnet,
		IPRange:     topology.Network.IPRange,
		// With no worker pool the control plane is the only place a pod can
		// run, so scheduling has to be allowed there or nothing starts.
		AllowSchedulingOnControlPlanes: topology.TotalWorkers() == 0,
		PublicIPv4:                     args.PublicIPv4,
	})
	if err != nil {
		return machineConfig{}, err
	}

	return machineConfig{
		image:        lookupTalosImage(ctx, args),
		secrets:      secrets,
		clusterPatch: clusterPatch,
		etcdPatch:    etcdPatch,
	}, nil
}

// newControlPlane creates the control-plane nodes and the spread group that
// keeps them apart.
func newControlPlane(
	ctx *pulumi.Context,
	name string,
	args *ClusterArgs,
	base foundation,
	config machineConfig,
	apiAddress pulumi.StringInput,
	parent pulumi.ResourceOption,
) (*ControlPlane, error) {
	topology := args.Topology

	// Anti-affinity for the control plane only. It puts three etcd members on
	// three physical hosts rather than three VMs that can share one — inside one
	// location, which this does not spread across. Worker pools skip it because a spread group holds at
	// most ten servers, which would cap pool size at an arbitrary number.
	placementGroup, err := hcloud.NewPlacementGroup(ctx, name+"-control-plane", &hcloud.PlacementGroupArgs{
		Name:   pulumi.Sprintf("%s-control-plane", topology.Metadata.Name),
		Type:   pulumi.String("spread"),
		Labels: toStringMap(clusterspec.ResourceLabels(topology.Metadata.Name, nil)),
	}, parent)
	if err != nil {
		return nil, fmt.Errorf("hcloud placement group: %w", err)
	}

	return NewControlPlane(ctx, name+"-control-plane", &ControlPlaneArgs{
		ClusterName:         topology.Metadata.Name,
		Count:               topology.ControlPlane.Count,
		ServerType:          topology.ControlPlane.ServerType,
		Location:            topology.Placement.Location,
		Addressing:          base.addressing,
		ImageID:             config.image,
		NetworkID:           base.network.NetworkID,
		PlacementGroupID:    idToIntPtr(placementGroup.ID()),
		APIAddress:          apiAddress,
		KubernetesVersion:   topology.Kubernetes.Version,
		TalosVersion:        topology.ConfigContract(),
		ClusterPatch:        pulumi.String(config.clusterPatch),
		EtcdPatch:           pulumi.String(config.etcdPatch),
		MachineSecrets:      config.secrets.MachineSecrets,
		ClientConfiguration: config.secrets.ClientConfiguration,
		PublicIPv4:          args.PublicIPv4,
	}, parent,
		// The subnet must exist before a server can take an address in it, and
		// the firewall before a node is reachable — otherwise there is a window
		// where a control-plane node is up with no perimeter.
		pulumi.DependsOn([]pulumi.Resource{base.network.Subnet, base.firewall.Firewall}))
}

// newWorkerPools creates one pool per entry in the topology, in order: the
// index decides the pool's slice of the node subnet, so reordering the file
// readdresses every node in it.
func newWorkerPools(
	ctx *pulumi.Context,
	name string,
	args *ClusterArgs,
	base foundation,
	config machineConfig,
	controlPlane *ControlPlane,
	parent pulumi.ResourceOption,
) ([]*WorkerPool, error) {
	topology := args.Topology

	pools := make([]*WorkerPool, 0, len(topology.WorkerPools))

	for i, spec := range topology.WorkerPools {
		pool, err := NewWorkerPool(ctx, fmt.Sprintf("%s-%s", name, spec.Name), &WorkerPoolArgs{
			ClusterName:         topology.Metadata.Name,
			PoolName:            spec.Name,
			PoolIndex:           topology.PoolSlot(i),
			Count:               spec.Count,
			ServerType:          spec.ServerType,
			Location:            topology.Placement.Location,
			Addressing:          base.addressing,
			ImageID:             config.image,
			NetworkID:           base.network.NetworkID,
			Labels:              spec.Labels,
			Taints:              spec.Taints,
			TalosVersion:        topology.ConfigContract(),
			KubernetesVersion:   topology.Kubernetes.Version,
			ClusterPatch:        pulumi.String(config.clusterPatch),
			Endpoint:            controlPlane.Endpoint,
			MachineSecrets:      config.secrets.MachineSecrets,
			ClientConfiguration: config.secrets.ClientConfiguration,
			PublicIPv4:          args.PublicIPv4,
			Bootstrap:           controlPlane.Bootstrap,
		}, parent, pulumi.DependsOn([]pulumi.Resource{base.network.Subnet, base.firewall.Firewall}))
		if err != nil {
			return nil, err
		}

		pools = append(pools, pool)
	}

	return pools, nil
}

// talosconfigFor is the client configuration an operator uses, pointed at the
// first control-plane node.
func talosconfigFor(
	ctx *pulumi.Context,
	topology *clusterspec.Topology,
	secrets *talosmachine.Secrets,
	controlPlane *ControlPlane,
) pulumi.StringOutput {
	config := talosclient.GetConfigurationOutput(ctx, talosclient.GetConfigurationOutputArgs{
		ClusterName: pulumi.String(topology.Metadata.Name),
		ClientConfiguration: talosclient.GetConfigurationClientConfigurationArgs{
			CaCertificate:     secrets.ClientConfiguration.CaCertificate(),
			ClientCertificate: secrets.ClientConfiguration.ClientCertificate(),
			ClientKey:         secrets.ClientConfiguration.ClientKey(),
		},
		// The first node only. Listing every node as an endpoint was tried:
		// with the first one silent, as a powered-off server is, talosctl
		// timed out after 20 seconds rather than moving to the next. A dead
		// first node is `talosctl -e <another node>` away instead.
		Endpoints: pulumi.StringArray{controlPlane.FirstNodeAddress},
		Nodes:     pulumi.StringArray{controlPlane.FirstNodeAddress},
	})

	return config.TalosConfig()
}

// apiEndpointAddress returns the address the cluster endpoint points at, and
// the load-balancer IP when there is one.
//
// A single control plane gets no load balancer: there is nothing to fail over
// between, so one would only cost money. The endpoint then resolves to the
// node's own address, which is why replacing a single control-plane node
// changes the endpoint — an accepted property of a non-HA cluster.
func apiEndpointAddress(
	ctx *pulumi.Context,
	name string,
	topology *clusterspec.Topology,
	base foundation,
	opts ...pulumi.ResourceOption,
) (pulumi.StringInput, pulumi.StringOutput, error) {
	if !topology.APILoadBalanced() {
		return nil, pulumi.String("").ToStringOutput(), nil
	}

	network := base.network

	privateIP, err := base.addressing.APILoadBalancerIP()
	if err != nil {
		return nil, pulumi.StringOutput{}, fmt.Errorf("api load balancer private address: %w", err)
	}

	// Protected for the same reason the control-plane nodes are, and it is not
	// about data: this load balancer's address IS the cluster endpoint. Every
	// certificate names it, the kubeconfig and the talosconfig point at it, and
	// a replacement hands back a different address — so the cluster is
	// unreachable until every machine configuration has been rewritten and
	// re-applied. `placement.location` is enough to plan that, measured.
	loadBalancer, err := hcloud.NewLoadBalancer(ctx, name+"-api", &hcloud.LoadBalancerArgs{
		Name:             pulumi.Sprintf("%s-api", topology.Metadata.Name),
		LoadBalancerType: pulumi.String(topology.ControlPlane.APILoadBalancerType),
		Location:         pulumi.String(topology.Placement.Location),
		Labels:           toStringMap(clusterspec.ResourceLabels(topology.Metadata.Name, nil)),
	}, pulumiopts.With(opts, pulumi.Protect(true))...)
	if err != nil {
		return nil, pulumi.StringOutput{}, fmt.Errorf("hcloud api load balancer: %w", err)
	}

	// Kept, not discarded: the target below cannot exist until this has.
	//
	// No public interface. A Hetzner firewall attaches to servers, never to a
	// load balancer, and the load balancer reaches its targets over the
	// private network, so nothing behind it sees the client's address. A
	// public interface here was a port 6443 open to the internet beside a
	// firewall that admits only network.adminCIDRs. The load balancer is the
	// endpoint the nodes use; operators reach a node, through the firewall.
	//
	// A pinned address, not Hetzner's pick: left unset it takes the first free
	// one in the node subnet, which a control-plane node is configured with.
	//
	// Pinned at creation only. This address is the cluster endpoint, so an
	// attachment created before the pin keeps the address Hetzner gave it:
	// moving it resets the service-account issuer and every node's endpoint,
	// which is a migration to plan, not a side effect of an apply.
	attachment, err := hcloud.NewLoadBalancerNetwork(ctx, name+"-api-network", &hcloud.LoadBalancerNetworkArgs{
		LoadBalancerId:        idToInt(loadBalancer.ID()),
		NetworkId:             network.NetworkID,
		Ip:                    pulumi.String(privateIP),
		EnablePublicInterface: pulumi.Bool(false),
	}, pulumiopts.With(opts,
		pulumi.DependsOn([]pulumi.Resource{network.Subnet}),
		pulumi.DeleteBeforeReplace(attachmentDeleteFirst),
		pulumi.IgnoreChanges([]string{fieldIP}))...)
	if err != nil {
		return nil, pulumi.StringOutput{}, fmt.Errorf("hcloud api load balancer network: %w", err)
	}

	if _, err := hcloud.NewLoadBalancerService(ctx, name+"-api-service", &hcloud.LoadBalancerServiceArgs{
		LoadBalancerId:  loadBalancer.ID().ToStringOutput(),
		Protocol:        pulumi.String("tcp"),
		ListenPort:      pulumi.Int(clusterspec.PortKubeAPI),
		DestinationPort: pulumi.Int(clusterspec.PortKubeAPI),
		HealthCheck: &hcloud.LoadBalancerServiceHealthCheckArgs{
			Protocol: pulumi.String("tcp"),
			Port:     pulumi.Int(clusterspec.PortKubeAPI),
			Interval: pulumi.Int(healthCheckInterval),
			Timeout:  pulumi.Int(healthCheckTimeout),
			Retries:  pulumi.Int(healthCheckRetries),
		},
	}, opts...); err != nil {
		return nil, pulumi.StringOutput{}, fmt.Errorf("hcloud api load balancer service: %w", err)
	}

	// Targets are selected by label so a replaced control-plane node is picked
	// up without a diff on the load balancer.
	//
	// DependsOn the network ATTACHMENT, not just the subnet. UsePrivateIp is
	// what makes that ordering load-bearing: Hetzner refuses a private-address
	// target on a load balancer that is not in a network yet, and with only the
	// subnet in the list Pulumi is free to create the two in parallel. It did,
	// and the first real HA apply this repository ever ran failed with
	//
	//   add label selector target: load balancer is not attached to a network
	//   (load_balancer_not_attached_to_network)
	//
	// after creating everything else — which is the shape of bug a commented
	// configuration hides: the code was never wrong anywhere a test could see.
	if _, err := hcloud.NewLoadBalancerTarget(ctx, name+"-api-targets", &hcloud.LoadBalancerTargetArgs{
		LoadBalancerId: idToInt(loadBalancer.ID()),
		Type:           pulumi.String(targetLabelSelector),
		LabelSelector:  pulumi.String(clusterspec.ControlPlaneSelector(topology.Metadata.Name)),
		UsePrivateIp:   pulumi.Bool(true),
	}, pulumiopts.With(opts, pulumi.DependsOn([]pulumi.Resource{network.Subnet, attachment}))...); err != nil {
		return nil, pulumi.StringOutput{}, fmt.Errorf("hcloud api load balancer target: %w", err)
	}

	return attachment.Ip, attachment.Ip, nil
}

// lookupTalosImage resolves the snapshot the nodes boot from.
//
// Pulumi only LOOKS the snapshot up. Hetzner has no custom-image upload API —
// an image becomes usable only as a snapshot taken from a rescue-booted
// server — so baking is a deliberate out-of-band step (`task cluster:image:bake`).
// Doing it inside the stack would mean dd-over-SSH in the provisioning path,
// re-run on every unrelated `pulumi up`.
func lookupTalosImage(ctx *pulumi.Context, args *ClusterArgs) pulumi.StringOutput {
	selector := args.ImageSelector
	if selector == "" {
		selector = clusterspec.TalosImageSelector(args.Topology.Talos.Version)
	}

	image := hcloud.GetImageOutput(ctx, hcloud.GetImageOutputArgs{
		WithSelector:     pulumi.String(selector),
		WithArchitecture: pulumi.String(args.Topology.Talos.Architecture),
		WithStatuses:     pulumi.ToStringArray([]string{"available"}),
		MostRecent:       pulumi.Bool(true),
	})

	// Failing here is deliberate. Falling back to a stock OS image would build
	// a cluster of Debian nodes that join nothing, and the failure would only
	// surface much later as a cluster that never bootstraps.
	return pulumix.Cast[pulumi.StringOutput](pulumix.ApplyErr(image.Id(), func(id *int) (string, error) {
		if id == nil || *id == 0 {
			return "", fmt.Errorf("no available Talos snapshot matches selector %q for architecture %s — run `task cluster:image:bake`",
				selector, args.Topology.Talos.Architecture)
		}

		return strconv.Itoa(*id), nil
	}))
}

func idToIntPtr(id pulumi.IDOutput) pulumi.IntPtrInput {
	return idToInt(id).ToIntPtrOutput()
}
