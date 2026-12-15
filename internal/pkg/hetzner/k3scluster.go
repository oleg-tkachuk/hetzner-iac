package hetzner

import (
	"fmt"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"

	"github.com/pulumi/pulumi-hcloud/sdk/go/hcloud"
	"github.com/pulumi/pulumi-random/sdk/v4/go/random"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumix"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const typeK3sCluster = clusterspec.K3sClusterResourceType

// k3sTokenLength is the join token's length. Every node presents it, and it
// also encrypts the bootstrap data K3s keeps in etcd.
const k3sTokenLength = 48

// controlPlaneTaint keeps workloads off K3s servers when the topology has
// worker pools, which is what Talos does by default.
const controlPlaneTaint = "node-role.kubernetes.io/control-plane:NoSchedule"

// K3sCluster is a K3s cluster on Hetzner: the same network, perimeter, API
// load balancer and ingress addresses as the Talos cluster, with servers that
// boot a stock image and install K3s through cloud-init.
type K3sCluster struct {
	pulumi.ResourceState

	Network  *Network         `pulumi:"-"`
	Firewall *Firewall        `pulumi:"-"`
	Servers  []*hcloud.Server `pulumi:"-"`

	Kubeconfig        pulumi.StringOutput      `pulumi:"kubeconfig"`
	Endpoint          pulumi.StringOutput      `pulumi:"endpoint"`
	APILoadBalancerIP pulumi.StringOutput      `pulumi:"apiLoadBalancerIp"`
	APIServiceHost    pulumi.StringOutput      `pulumi:"apiServiceHost"`
	NetworkID         pulumi.IntOutput         `pulumi:"networkId"`
	PodCIDR           pulumi.StringOutput      `pulumi:"podCidr"`
	ServiceCIDR       pulumi.StringOutput      `pulumi:"serviceCidr"`
	IngressIPv4ID     pulumi.IntOutput         `pulumi:"ingressIpv4Id"`
	IngressIPv6ID     pulumi.IntOutput         `pulumi:"ingressIpv6Id"`
	NodeAddresses     pulumi.StringArrayOutput `pulumi:"nodeAddresses"`
}

// K3sClusterArgs is the resolved topology plus the secrets bundle from stack
// config.
type K3sClusterArgs struct {
	Topology *clusterspec.Topology
	// Secrets is the JSON bundle `task cluster-k3s:secrets` stored, as a
	// secret output.
	Secrets pulumi.StringInput
}

// k3sPlan is what every node's configuration is derived from.
type k3sPlan struct {
	topology   *clusterspec.Topology
	base       foundation
	tokens     pulumi.StringArrayOutput
	secrets    pulumi.StringOutput
	firstIP    string
	apiHost    string
	apiSANs    []string
	dependsOn  []pulumi.Resource
	placement  pulumi.IntPtrInput
	parentOpts pulumi.ResourceOption
}

// NewK3sCluster builds the whole K3s cluster.
func NewK3sCluster(ctx *pulumi.Context, name string, args *K3sClusterArgs, opts ...pulumi.ResourceOption) (*K3sCluster, error) {
	if args == nil || args.Topology == nil || args.Secrets == nil {
		return nil, fmt.Errorf("NewK3sCluster(%s): topology and secrets are required", name)
	}

	topology := args.Topology
	if err := topology.ExpectDistribution(clusterspec.DistributionK3s); err != nil {
		return nil, err
	}

	if err := ValidateServerTypes(ctx, topology); err != nil {
		return nil, err
	}

	component := &K3sCluster{}
	if err := ctx.RegisterComponentResource(typeK3sCluster, name, component, opts...); err != nil {
		return nil, fmt.Errorf("register %s: %w", typeK3sCluster, err)
	}

	parent := pulumi.Parent(component)

	plan, err := newK3sPlan(ctx, name, args, parent)
	if err != nil {
		return nil, err
	}

	_, loadBalancerIP, err := apiEndpointAddress(ctx, name, topology, plan.base, parent)
	if err != nil {
		return nil, err
	}

	nodes, err := newK3sServers(ctx, plan)
	if err != nil {
		return nil, err
	}

	workers, err := newK3sWorkers(ctx, plan)
	if err != nil {
		return nil, err
	}

	ingress, err := NewIngressAddresses(ctx, name, topology, parent)
	if err != nil {
		return nil, err
	}

	addresses, kubeconfig, err := k3sOperatorAccess(topology, plan, nodes)
	if err != nil {
		return nil, err
	}

	servers := make([]*hcloud.Server, 0, len(nodes)+len(workers))
	for _, node := range nodes {
		servers = append(servers, node.server)
	}

	servers = append(servers, workers...)

	component.Network = plan.base.network
	component.Firewall = plan.base.firewall
	component.Servers = servers
	component.Kubeconfig = kubeconfig
	component.Endpoint = nodes[0].address.ApplyT(clusterspec.APIURL).(pulumi.StringOutput)
	component.APILoadBalancerIP = loadBalancerIP
	component.APIServiceHost = pulumi.String(plan.apiHost).ToStringOutput()
	component.NetworkID = plan.base.network.NetworkID
	component.PodCIDR = pulumi.String(topology.Network.PodCIDR).ToStringOutput()
	component.ServiceCIDR = pulumi.String(topology.Network.ServiceCIDR).ToStringOutput()
	component.IngressIPv4ID = ingress.IPv4ID
	component.IngressIPv6ID = ingress.IPv6ID
	component.NodeAddresses = addresses

	if err := ctx.RegisterResourceOutputs(component, pulumi.Map{
		"kubeconfig":        component.Kubeconfig,
		"endpoint":          component.Endpoint,
		"apiLoadBalancerIp": component.APILoadBalancerIP,
		"apiServiceHost":    component.APIServiceHost,
		"networkId":         component.NetworkID,
		"podCidr":           component.PodCIDR,
		"serviceCidr":       component.ServiceCIDR,
		"ingressIpv4Id":     component.IngressIPv4ID,
		"ingressIpv6Id":     component.IngressIPv6ID,
		"nodeAddresses":     component.NodeAddresses,
	}); err != nil {
		return nil, fmt.Errorf("register k3s cluster outputs: %w", err)
	}

	return component, nil
}

// newK3sPlan creates what precedes the nodes and settles every address a
// node's configuration names, all of which are known before anything boots.
func newK3sPlan(ctx *pulumi.Context, name string, args *K3sClusterArgs, parent pulumi.ResourceOption) (k3sPlan, error) {
	topology := args.Topology

	base, err := newFoundation(ctx, name, &ClusterArgs{
		Topology:   topology,
		PublicIPv4: topology.PublicIPv4Enabled(),
		AllowICMP:  topology.ICMPAllowed(),
	}, parent)
	if err != nil {
		return k3sPlan{}, err
	}

	firstIP, err := base.addressing.ControlPlaneIP(0)
	if err != nil {
		return k3sPlan{}, fmt.Errorf("control-plane 0: %w", err)
	}

	// Host-network clients — Cilium, and agents joining — reach the API
	// through the load balancer when there is one, and through the only
	// server when there is not. Both are private addresses.
	apiHost := firstIP

	var apiSANs []string

	if topology.APILoadBalanced() {
		apiHost, err = base.addressing.APILoadBalancerIP()
		if err != nil {
			return k3sPlan{}, fmt.Errorf("api load balancer private address: %w", err)
		}

		apiSANs = []string{apiHost}
	}

	// Two tokens, because a worker must not hold what admits a server: the
	// server token joins the control plane and decrypts the bootstrap data,
	// the CA keys included. Workers get the agent token only.
	token, err := newK3sToken(ctx, name+"-k3s-token", parent)
	if err != nil {
		return k3sPlan{}, err
	}

	agentToken, err := newK3sToken(ctx, name+"-k3s-agent-token", parent)
	if err != nil {
		return k3sPlan{}, err
	}

	placementGroup, err := hcloud.NewPlacementGroup(ctx, name+"-control-plane", &hcloud.PlacementGroupArgs{
		Name:   pulumi.Sprintf("%s-control-plane", topology.Metadata.Name),
		Type:   pulumi.String("spread"),
		Labels: toStringMap(clusterspec.ResourceLabels(topology.Metadata.Name, nil)),
	}, parent)
	if err != nil {
		return k3sPlan{}, fmt.Errorf("hcloud placement group: %w", err)
	}

	secrets, err := asSecret("k3s secrets", args.Secrets.ToStringOutput())
	if err != nil {
		return k3sPlan{}, err
	}

	return k3sPlan{
		topology:   topology,
		base:       base,
		tokens:     pulumi.StringArray{token.Result, agentToken.Result}.ToStringArrayOutput(),
		secrets:    secrets,
		firstIP:    firstIP,
		apiHost:    apiHost,
		apiSANs:    apiSANs,
		dependsOn:  []pulumi.Resource{base.network.Subnet, base.firewall.Firewall},
		placement:  idToIntPtr(placementGroup.ID()),
		parentOpts: parent,
	}, nil
}

// newK3sServers creates the control plane. The first server forms the
// cluster with the CAs from the bundle; the others join it directly, not
// through the load balancer, which has no healthy target until they exist.
func newK3sServers(ctx *pulumi.Context, plan k3sPlan) ([]controlPlaneNode, error) {
	topology := plan.topology
	cluster := topology.Metadata.Name

	var taints []string
	if topology.TotalWorkers() > 0 {
		taints = []string{controlPlaneTaint}
	}

	nodes := make([]controlPlaneNode, 0, topology.ControlPlane.Count)

	for i := range topology.ControlPlane.Count {
		privateIP, err := plan.base.addressing.ControlPlaneIP(i)
		if err != nil {
			return nil, fmt.Errorf("control-plane %d: %w", i, err)
		}

		hostname := clusterspec.NodeName(cluster, clusterspec.RoleControlPlane, i)
		labels := clusterspec.ResourceLabels(cluster, map[string]string{
			clusterspec.LabelRole: clusterspec.RoleControlPlane,
			clusterspec.LabelPool: clusterspec.RoleControlPlane,
		})

		spec := serverSpec{
			name:             hostname,
			serverType:       topology.ControlPlane.ServerType,
			location:         topology.Placement.Location,
			imageID:          pulumi.String(topology.K3s.Image),
			networkID:        plan.base.network.NetworkID,
			privateIP:        privateIP,
			placementGroupID: plan.placement,
			labels:           labels,
			publicIPv4:       topology.PublicIPv4Enabled(),
			protect:          true,
			stableAddress:    true,
		}

		address, err := newPrimaryIP(ctx, spec, plan.parentOpts)
		if err != nil {
			return nil, err
		}

		spec.primaryIP = address

		init := i == 0
		joinURL := ""

		if !init {
			joinURL = clusterspec.APIURL(plan.firstIP)
		}

		spec.userData = k3sUserData(plan, func(tokens k3sTokens, bundle, publicIP string) (clusterspec.K3sNodeArgs, error) {
			node := clusterspec.K3sNodeArgs{
				Topology:   topology,
				Hostname:   hostname,
				PrivateIP:  privateIP,
				PublicIP:   publicIP,
				Server:     true,
				Init:       init,
				JoinURL:    joinURL,
				Token:      tokens.server,
				AgentToken: tokens.agent,
				APISANs:    plan.apiSANs,
				Taints:     taints,
			}

			secrets, parseErr := clusterspec.ParseK3sSecrets(bundle)
			if parseErr != nil {
				return node, parseErr
			}

			if init {
				node.Secrets = secrets
			} else {
				node.ServerCACert = secrets.ServerCA.Cert
			}

			return node, nil
		}, address.IpAddress)

		server, err := newServer(ctx, spec, plan.parentOpts, pulumi.DependsOn(plan.dependsOn))
		if err != nil {
			return nil, err
		}

		nodes = append(nodes, controlPlaneNode{
			hostname:  hostname,
			server:    server,
			address:   nodeAddress(server, spec.publicIPv4, privateIP),
			privateIP: privateIP,
		})
	}

	return nodes, nil
}

// newK3sWorkers creates every worker pool's agents, joined through the API
// host: the load balancer, or the only server.
func newK3sWorkers(ctx *pulumi.Context, plan k3sPlan) ([]*hcloud.Server, error) {
	topology := plan.topology
	cluster := topology.Metadata.Name

	var servers []*hcloud.Server

	for p, pool := range topology.WorkerPools {
		slot := topology.PoolSlot(p)
		labels := pool.NodeLabels()

		for i := range pool.Count {
			privateIP, err := plan.base.addressing.WorkerIP(slot, i)
			if err != nil {
				return nil, fmt.Errorf("worker pool %q node %d: %w", pool.Name, i, err)
			}

			hostname := clusterspec.NodeName(cluster, pool.Name, i)
			taints := pool.Taints

			spec := serverSpec{
				name:       hostname,
				serverType: pool.ServerType,
				location:   topology.Placement.Location,
				imageID:    pulumi.String(topology.K3s.Image),
				networkID:  plan.base.network.NetworkID,
				privateIP:  privateIP,
				labels: clusterspec.ResourceLabels(cluster, map[string]string{
					clusterspec.LabelRole: clusterspec.RoleWorker,
					clusterspec.LabelPool: pool.Name,
				}),
				publicIPv4: topology.PublicIPv4Enabled(),
			}

			spec.userData = k3sUserData(plan, func(tokens k3sTokens, bundle, _ string) (clusterspec.K3sNodeArgs, error) {
				secrets, parseErr := clusterspec.ParseK3sSecrets(bundle)
				if parseErr != nil {
					return clusterspec.K3sNodeArgs{}, parseErr
				}

				return clusterspec.K3sNodeArgs{
					Topology:     topology,
					Hostname:     hostname,
					PrivateIP:    privateIP,
					JoinURL:      clusterspec.APIURL(plan.apiHost),
					Token:        tokens.agent,
					ServerCACert: secrets.ServerCA.Cert,
					Labels:       labels,
					Taints:       taints,
				}, nil
			}, pulumi.String("").ToStringOutput())

			server, err := newServer(ctx, spec, plan.parentOpts, pulumi.DependsOn(plan.dependsOn))
			if err != nil {
				return nil, err
			}

			servers = append(servers, server)
		}
	}

	return servers, nil
}

// k3sUserData renders a node's cloud-init once the token, the bundle and the
// node's public address are known. The result is secret: it carries the
// token, and on the first server the CA keys.
func k3sUserData(
	plan k3sPlan,
	node func(tokens k3sTokens, bundle, publicIP string) (clusterspec.K3sNodeArgs, error),
	publicIP pulumi.StringOutput,
) pulumi.StringOutput {
	return pulumix.Cast[pulumi.StringOutput](pulumix.Apply3Err(plan.tokens, plan.secrets, publicIP,
		func(tokens []string, bundle, address string) (string, error) {
			if len(tokens) != 2 {
				return "", fmt.Errorf("k3s tokens: want the server and the agent token, got %d", len(tokens))
			}

			args, err := node(k3sTokens{server: tokens[0], agent: tokens[1]}, bundle, address)
			if err != nil {
				return "", err
			}

			return clusterspec.BuildK3sUserData(args)
		}))
}

// k3sOperatorAccess is every server's public address and the admin
// kubeconfig, with one context per server as the Talos tier writes it.
func k3sOperatorAccess(
	topology *clusterspec.Topology,
	plan k3sPlan,
	nodes []controlPlaneNode,
) (pulumi.StringArrayOutput, pulumi.StringOutput, error) {
	raw := pulumix.Cast[pulumi.StringOutput](pulumix.ApplyErr(plan.secrets, func(bundle string) (string, error) {
		return k3sKubeconfig(topology.Metadata.Name, bundle, clusterspec.APIURL(plan.firstIP))
	}))

	addresses, operatorKubeconfig := operatorAccess(nodes, raw)

	kubeconfig, err := asSecret("kubeconfig", operatorKubeconfig)
	if err != nil {
		return pulumi.StringArrayOutput{}, pulumi.StringOutput{}, err
	}

	return addresses, kubeconfig, nil
}

// k3sTokens are the two join tokens: the server token for the control plane
// and the agent token for workers.
type k3sTokens struct {
	server string
	agent  string
}

// newK3sToken is one protected join token.
func newK3sToken(ctx *pulumi.Context, name string, parent pulumi.ResourceOption) (*random.RandomPassword, error) {
	token, err := random.NewRandomPassword(ctx, name, &random.RandomPasswordArgs{
		Length:  pulumi.Int(k3sTokenLength),
		Special: pulumi.Bool(false),
	}, parent, pulumi.Protect(true))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}

	return token, nil
}

// k3sKubeconfig is the admin kubeconfig: the bundle's server CA and admin
// certificate, pointed at one server. Named the way Talos names its own, so
// operatorAccess can add one context per control-plane node to either.
func k3sKubeconfig(cluster, bundle, server string) (string, error) {
	secrets, err := clusterspec.ParseK3sSecrets(bundle)
	if err != nil {
		return "", err
	}

	user := contextUserPrefix + cluster

	config := clientcmdapi.NewConfig()
	config.Clusters[cluster] = &clientcmdapi.Cluster{
		Server:                   server,
		CertificateAuthorityData: []byte(secrets.ServerCA.Cert),
	}
	config.AuthInfos[user] = &clientcmdapi.AuthInfo{
		ClientCertificateData: []byte(secrets.Admin.Cert),
		ClientKeyData:         []byte(secrets.Admin.Key),
	}
	config.Contexts[user] = &clientcmdapi.Context{Cluster: cluster, AuthInfo: user}
	config.CurrentContext = user

	out, err := clientcmd.Write(*config)
	if err != nil {
		return "", fmt.Errorf("write kubeconfig: %w", err)
	}

	return string(out), nil
}
