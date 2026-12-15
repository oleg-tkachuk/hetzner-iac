package clusterspec

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"
)

// K3s nodes are configured by cloud-init: the server boots a stock image,
// writes the files below and runs the K3s installer pinned to the topology's
// release. Unlike Talos nothing is pushed to the node after it boots, so the
// user data is the whole configuration, and it is built here as typed values
// and marshalled for the same reason the Talos patches are: a template that
// interpolates an address into YAML is one bad value away from a document
// that parses as something else.
//
// The user data carries the join token on every node and the CA keys on the
// first control-plane node. It is visible to anything on the node that
// reaches the Hetzner metadata service, which is why
// layers/20-network-policy denies pods that address whatever else it allows,
// and cloud-init keeps copies of it on disk, which k3sScrubScript removes.

// Paths on a K3s node.
const (
	k3sConfigPath      = "/etc/rancher/k3s/config.yaml"
	k3sAuditPolicyPath = "/etc/rancher/k3s/audit-policy.yaml"
	k3sAuditLogPath    = "/var/lib/rancher/k3s/server/logs/audit.log"
	k3sTLSDir          = "/var/lib/rancher/k3s/server/tls"
	k3sInstallerURL    = "https://raw.githubusercontent.com/k3s-io/k3s/%s/install.sh"
	k3sInstallPath     = "/usr/local/sbin/k3s-first-boot"
	// k3sScrubPath is in cloud-init's per-boot directory, so the copies it
	// removes are removed again on every boot that rewrites them.
	k3sScrubPath = "/var/lib/cloud/scripts/per-boot/k3s-scrub-user-data"
)

// k3sUserDataCopies are where cloud-init keeps the user data, or a structure
// it parsed from it, on the node: the raw and processed documents and the
// merged cloud-config under the instance directory, the cached datasource
// that holds the raw document again, and the merged config and sensitive
// instance data under /run. The files it wrote, config.yaml and the CAs, are
// what K3s runs from and are not copies.
//
// Every boot rewrites some of them: cloud-init stores the user data from its
// cache, or, with the cache gone, from the metadata service. The scrub
// therefore runs on every boot, and removing the cache costs one fetch per
// boot; the per-instance modules stay done, since cloud-init recognises the
// instance by the id under /var/lib/cloud/data.
var k3sUserDataCopies = []string{
	"/var/lib/cloud/instance/user-data.txt",
	"/var/lib/cloud/instance/user-data.txt.i",
	"/var/lib/cloud/instance/cloud-config.txt",
	"/var/lib/cloud/instance/obj.pkl",
	"/run/cloud-init/combined-cloud-config.json",
	"/run/cloud-init/instance-data-sensitive.json",
}

// The first-boot install retries, because cloud-init runs it exactly once and
// the server's user data is ignored after creation: a node whose one curl
// failed on a network that was not up yet would stay empty while Pulumi
// reports it created, and only a deliberate replace would fix it.
const (
	k3sInstallAttempts = 30
	k3sInstallBackoff  = 20
)

// K3sDisabledComponents are what K3s bundles and the layers replace: Cilium
// is the CNI and network policy, Traefik comes from 40-ingress, the hcloud
// CCM and CSI replace servicelb and local-storage, and metrics-server comes
// from 30-cluster-services. Left on, each would fight its replacement.
var K3sDisabledComponents = []string{"traefik", "servicelb", "local-storage", "metrics-server"}

// K3sNodeArgs is one node's configuration.
type K3sNodeArgs struct {
	Topology *Topology

	Hostname  string
	PrivateIP string
	// PublicIP is the node's stable public address, when it has one known
	// before it boots — the control plane's Primary IPs. It joins the
	// serving certificate's SANs so the kubeconfig can verify it.
	PublicIP string

	// Server is true for a control-plane node. Init marks the one that forms
	// the cluster; every other node joins through JoinURL.
	Server  bool
	Init    bool
	JoinURL string
	// Token is what the node joins with: the server token on a server, the
	// agent token on an agent. AgentToken is set on servers only, which is
	// what makes them accept agents presenting it — so a worker's user data
	// never carries the token that admits a server, and with it the
	// bootstrap data and the CA keys in the datastore.
	Token      string
	AgentToken string

	// ServerCACert is the cluster's server CA, PEM. A joining node's token
	// carries its hash, so the node refuses a server that presents any other
	// CA on first contact instead of trusting whichever answers.
	ServerCACert string

	// APISANs are further names on the API serving certificate: the API load
	// balancer's private address.
	APISANs []string

	Labels map[string]string
	Taints []string

	// Secrets are written only on the init node, which seeds the cluster's
	// CAs from them before K3s first starts. Every other server reads them
	// from the datastore when it joins.
	Secrets *K3sSecrets
}

// k3sConfig is /etc/rancher/k3s/config.yaml. Field names are the K3s flags.
type k3sConfig struct {
	Token       string `json:"token"`
	AgentToken  string `json:"agent-token,omitempty"`
	ClusterInit bool   `json:"cluster-init,omitempty"`
	Server      string `json:"server,omitempty"`

	NodeName         string   `json:"node-name"`
	NodeIP           string   `json:"node-ip"`
	NodeExternalIP   string   `json:"node-external-ip,omitempty"`
	NodeLabel        []string `json:"node-label,omitempty"`
	NodeTaint        []string `json:"node-taint,omitempty"`
	KubeletArg       []string `json:"kubelet-arg"`
	AdvertiseAddress string   `json:"advertise-address,omitempty"`

	TLSSAN                 []string `json:"tls-san,omitempty"`
	ClusterCIDR            string   `json:"cluster-cidr,omitempty"`
	ServiceCIDR            string   `json:"service-cidr,omitempty"`
	FlannelBackend         string   `json:"flannel-backend,omitempty"`
	DisableNetworkPolicy   bool     `json:"disable-network-policy,omitempty"`
	DisableKubeProxy       bool     `json:"disable-kube-proxy,omitempty"`
	DisableCloudController bool     `json:"disable-cloud-controller,omitempty"`
	Disable                []string `json:"disable,omitempty"`
	SecretsEncryption      bool     `json:"secrets-encryption,omitempty"`
	KubeAPIServerArg       []string `json:"kube-apiserver-arg,omitempty"`
	WriteKubeconfigMode    string   `json:"write-kubeconfig-mode,omitempty"`
}

type cloudConfig struct {
	WriteFiles []cloudFile `json:"write_files"`
	RunCmd     []string    `json:"runcmd"`
}

type cloudFile struct {
	Path        string `json:"path"`
	Permissions string `json:"permissions"`
	Content     string `json:"content"`
}

// BuildK3sUserData renders the cloud-init user data for one node.
func BuildK3sUserData(args K3sNodeArgs) (string, error) {
	if err := args.check(); err != nil {
		return "", err
	}

	config, err := yaml.Marshal(args.config())
	if err != nil {
		return "", fmt.Errorf("k3s config for %s: %w", args.Hostname, err)
	}

	files := []cloudFile{{Path: k3sConfigPath, Permissions: "0600", Content: string(config)}}

	if args.Server {
		policy, policyErr := k3sAuditPolicy()
		if policyErr != nil {
			return "", policyErr
		}

		files = append(files, cloudFile{Path: k3sAuditPolicyPath, Permissions: "0600", Content: policy})
	}

	if args.Init {
		files = append(files, args.Secrets.files()...)
	}

	role := "agent"
	if args.Server {
		role = "server"
	}

	files = append(files,
		cloudFile{
			Path:        k3sInstallPath,
			Permissions: "0700",
			Content:     k3sInstallScript(args.Topology.K3s.Version, role),
		},
		cloudFile{Path: k3sScrubPath, Permissions: "0700", Content: k3sScrubScript()},
	)

	document, err := yaml.Marshal(cloudConfig{
		WriteFiles: files,
		RunCmd:     []string{k3sInstallPath},
	})
	if err != nil {
		return "", fmt.Errorf("cloud-init for %s: %w", args.Hostname, err)
	}

	return "#cloud-config\n" + string(document), nil
}

// k3sInstallScript downloads the installer pinned to the release and runs it,
// retrying both: the installer fetches the binary itself, and either request
// can meet a network that is not up yet. The version is interpolated only
// after Topology validation has matched it against k3sVersion.
func k3sInstallScript(version, role string) string {
	installer := fmt.Sprintf(k3sInstallerURL, strings.ReplaceAll(version, "+", "%2B"))

	return fmt.Sprintf(`#!/bin/sh
set -u
attempt=1
while :; do
  if curl -sfL --retry 3 -o /run/k3s-install.sh '%s' &&
    INSTALL_K3S_VERSION='%s' INSTALL_K3S_EXEC='%s' sh /run/k3s-install.sh; then
    exec %s
  fi
  if [ "$attempt" -ge %d ]; then
    echo "k3s install failed after $attempt attempts" >&2
    exit 1
  fi
  attempt=$((attempt + 1))
  sleep %d
done
`, installer, version, role, k3sScrubPath, k3sInstallAttempts, k3sInstallBackoff)
}

// k3sScrubScript removes cloud-init's copies of the user data. Cloud-init
// runs it on every boot, the first included, and the install runs it again
// once K3s has started.
// It removes nothing K3s reads, so it is safe at any point: the CAs and the
// config are where K3s keeps them, not copies.
func k3sScrubScript() string {
	return "#!/bin/sh\nrm -f " + strings.Join(k3sUserDataCopies, " ") + "\n"
}

func (args K3sNodeArgs) check() error {
	var problems []string

	if args.Topology == nil || !args.Topology.IsK3s() {
		problems = append(problems, "the topology is not a K3s one")
	}

	if args.Hostname == "" || args.PrivateIP == "" {
		problems = append(problems, "hostname and private address are required")
	}

	problems = append(problems, args.checkTokens()...)

	if args.Init && !args.Server {
		problems = append(problems, "only a control-plane node can form the cluster")
	}

	if args.Init && args.Secrets == nil {
		problems = append(problems, "the init node needs the cluster's CAs")
	}

	if !args.Init && args.JoinURL == "" {
		problems = append(problems, "a joining node needs the URL it joins through")
	}

	if len(problems) == 0 {
		return nil
	}

	return fmt.Errorf("k3s node %s: %s", args.Hostname, strings.Join(problems, "; "))
}

// checkTokens holds the split between the two tokens: a server carries both,
// an agent only the one it joins with.
func (args K3sNodeArgs) checkTokens() []string {
	var problems []string

	if args.Token == "" {
		problems = append(problems, "the join token is empty")
	}

	if !args.Init && args.ServerCACert == "" {
		problems = append(problems, "a joining node needs the server CA its token pins")
	}

	if args.Server && args.AgentToken == "" {
		problems = append(problems, "a server needs the agent token workers join with")
	}

	if !args.Server && args.AgentToken != "" {
		problems = append(problems, "an agent must not carry the agent token servers accept")
	}

	return problems
}

func (args K3sNodeArgs) config() k3sConfig {
	config := k3sConfig{
		Token:          args.Token,
		NodeName:       args.Hostname,
		NodeIP:         args.PrivateIP,
		NodeExternalIP: args.PublicIP,
		NodeLabel:      labelArgs(args.Labels),
		NodeTaint:      args.Taints,
		// The hcloud CCM initialises the node, as it does on Talos. The
		// kubelet's serving certificate needs no CSR here: K3s signs it with
		// the server CA, which is the CA metrics-server already trusts, so
		// 30-cluster-services' approver simply finds nothing to approve.
		KubeletArg: []string{"cloud-provider=external"},
	}

	if args.Init {
		config.ClusterInit = true
	} else {
		config.Server = args.JoinURL
		config.Token = secureToken(args.ServerCACert, args.Server, args.Token)
	}

	if !args.Server {
		return config
	}

	network := args.Topology.Network

	config.AgentToken = args.AgentToken
	config.AdvertiseAddress = args.PrivateIP
	config.TLSSAN = dedupe(append([]string{args.PrivateIP, args.PublicIP}, args.APISANs...))
	config.ClusterCIDR = network.PodCIDR
	config.ServiceCIDR = network.ServiceCIDR
	config.FlannelBackend = "none"
	config.DisableNetworkPolicy = true
	config.DisableKubeProxy = KubeProxyDisabled
	config.DisableCloudController = true
	config.Disable = K3sDisabledComponents
	config.SecretsEncryption = true
	config.WriteKubeconfigMode = "0600"
	config.KubeAPIServerArg = []string{
		argServiceAccountIssuer + "=" + ServiceAccountIssuer,
		"audit-policy-file=" + k3sAuditPolicyPath,
		"audit-log-path=" + k3sAuditLogPath,
		"audit-log-maxage=30",
		"audit-log-maxbackup=10",
		"audit-log-maxsize=100",
	}

	return config
}

// secureToken is a join token in K3s's secure format, K10<hash>::<user>:<pw>,
// where hash is the SHA-256 of the CA bundle the server serves at /cacerts —
// here exactly the server CA file the init node was given. The user is server
// for the server token and node for the agent token.
func secureToken(serverCA string, server bool, password string) string {
	user := "node"
	if server {
		user = "server"
	}

	sum := sha256.Sum256([]byte(serverCA))

	return "K10" + hex.EncodeToString(sum[:]) + "::" + user + ":" + password
}

func labelArgs(labels map[string]string) []string {
	if len(labels) == 0 {
		return nil
	}

	args := make([]string, 0, len(labels))
	for _, key := range slices.Sorted(maps.Keys(labels)) {
		args = append(args, key+"="+labels[key])
	}

	return args
}

func k3sAuditPolicy() (string, error) {
	policy, err := AuditPolicy()
	if err != nil {
		return "", err
	}

	out, err := yaml.Marshal(policy)
	if err != nil {
		return "", fmt.Errorf("audit policy: %w", err)
	}

	return string(out), nil
}

// ErrK3sSecretsIncomplete is a secrets bundle missing one of its parts.
var ErrK3sSecretsIncomplete = errors.New("k3s secrets bundle is incomplete")
