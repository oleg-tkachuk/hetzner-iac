// CrossGuard policy pack for hetzner-iac.
//
// WHY A POLICY PACK WHEN THE COMPONENTS ALREADY VALIDATE. Because component
// validation binds only the callers that go through the component, and this
// repository has a measured example. internal/pkg/clusterspec.BuildFirewallRules refuses an
// empty AdminCIDRs — ErrEmptyAdminCIDRs exists for exactly that — and then
// appends FirewallRuleOptions.Extra verbatim. Its per-rule validate() checks
// the protocol, the port and that the source list is non-empty. It does not
// look at what the sources ARE, so this passes today:
//
//	BuildFirewallRules([]string{"203.0.113.4/32"}, FirewallRuleOptions{
//	    Extra: []FirewallRule{{Protocol: "tcp", Port: "6443",
//	        SourceIPs: []string{"0.0.0.0/0"}}},
//	})
//
// A world-open kube-apiserver, accepted by the validator whose whole purpose is
// to refuse one. CrossGuard runs over the RESOURCES a program declares rather
// than the constructors it called, so it holds regardless of which code path
// produced them — including a layer that skips internal/pkg/hetzner entirely.
//
// Written in Go via pulumi/policyx: the same language as the rest of the
// repository, so no Node or Python runtime is dragged into CI for it.
//
// ENFORCEMENT. `pulumi preview --policy-pack ./policy` is a local mode, which
// means a policy can be skipped by omitting the flag — it is a CI gate, not an
// unbypassable control. This repository's state lives in Pulumi Cloud, so the
// organisation policy-group mode IS available here and would make these
// mandatory for every stack without a flag to forget. Doing that is an
// organisation setting rather than a repository change, so it is noted in
// docs/configuration.md instead of pretended to here.
package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/blang/semver"
	"github.com/pulumi/pulumi/sdk/v3/go/property"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi/policyx"

	// Only for the repository's own name, which PulumiPolicy.yaml also
	// declares. The comment on adminPorts below explains why the PORTS are
	// spelled here as strings rather than imported, and that argument does not
	// reach this: internal/pkg/clusterspec carries no Pulumi SDK — a gate
	// refuses one — and this program already links it through policyx.
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/talossecrets"
)

// The resource type tokens the policies match on. Spelled once: a typo here is
// a policy that inspects nothing and reports success, which is the one failure
// mode a policy pack must not have.
const (
	typeHcloudFirewall     = "hcloud:index/firewall:Firewall"
	typeHcloudServer       = "hcloud:index/server:Server"
	typeHcloudLoadBalancer = "hcloud:index/loadBalancer:LoadBalancer"
	typeRandomPassword     = "random:index/randomPassword:RandomPassword"
	typeHelmRelease        = "kubernetes:helm.sh/v3:Release"
)

// stackLevel is the URN a stack policy reports against when the violation is
// about the stack as a whole — a resource that is missing has no URN.
const stackLevel = ""

// worldCIDR is "the whole internet" in the only spelling hcloud accepts for
// IPv4. The IPv6 form is checked beside it: a rule can be opened to either.
const (
	worldCIDR     = "0.0.0.0/0"
	worldCIDRIPv6 = "::/0"
)

// adminPorts are the ports that must never be reachable from the whole
// internet, and what each one would hand over.
//
// Derived from the same two constants internal/pkg/clusterspec opens in the baseline rule
// set — PortKubeAPI and PortTalosdAPI — but spelled here as strings because a
// policy reads them out of resource properties, where they are strings. The
// parity is held by a test rather than by an import: the policy pack is a
// separate program and importing the cluster package into it would pull the
// whole provider SDK into the policy plugin.
var adminPorts = map[string]string{
	"6443":  "the Kubernetes API",
	"50000": "the Talos API, which can apply machine config and reset a node",
}

// portAny is hcloud's spelling of every port of the rule's protocol.
const portAny = "any"

func main() {
	// The same line and the same exit code as every other program here. It
	// panicked, which printed a Go stack trace over the one sentence that
	// matters and exited 2 rather than 1 — and the gate that unified this read
	// only tools/*/main.go, so policy/ was outside its scope.
	if err := policyx.Main(newPolicyPack); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

//nolint:ireturn // policyx.NewPolicyPack returns the interface; so must this.
func newPolicyPack(_ *pulumi.Context) (policyx.PolicyPack, error) {
	pack, err := policyx.NewPolicyPack(
		// The same name PulumiPolicy.yaml declares, and
		// TestPolicyPack_IsNamedOnce holds the two equal.
		clusterspec.Name,
		semver.MustParse("1.0.0"),
		policyx.EnforcementLevelMandatory,
		[]policyx.Policy{
			firewallAdminPortsNotWorldOpen(),
			serverJoinsPrivateNetwork(),
			serverDeletesBeforeReplace(),
			helmReleasePinsVersion(),
			clusterTierKeepsItsProtections(),
		},
	)
	if err != nil {
		return nil, fmt.Errorf("build the policy pack: %w", err)
	}

	return pack, nil
}

// firewallAdminPortsNotWorldOpen is the policy this pack exists for, and the
// one with a measured hole behind it — see the package comment.
//
//nolint:ireturn // policyx.ResourceValidationPolicy IS the SDK's policy type.
func firewallAdminPortsNotWorldOpen() policyx.ResourceValidationPolicy {
	return policyx.NewResourceValidationPolicy(
		"hcloud-admin-ports-not-world-open",
		policyx.ResourceValidationPolicyArgs{
			ConfigSchema: nil, // this policy takes no configuration
			Description: "hcloud firewalls must not expose the Kubernetes or Talos API " +
				"to the whole internet.",
			EnforcementLevel: policyx.EnforcementLevelMandatory,
			ValidateResource: func(_ context.Context, args policyx.ResourceValidationArgs) error {
				if args.Resource.Type != typeHcloudFirewall {
					return nil
				}

				for _, rule := range arrayOf(args.Resource.Properties, "rules") {
					if !rule.IsMap() {
						continue
					}

					for _, violation := range worldOpenAdminPorts(rule.AsMap()) {
						args.Manager.ReportViolation(violation, args.Resource.URN)
					}
				}

				return nil
			},
		})
}

// worldOpenAdminPorts is the judgement, separated from the SDK plumbing so it
// can be tested without running a policy plugin. It returns one message per
// world-open admin port in the rule, and nothing for a rule that is fine.
func worldOpenAdminPorts(rule property.Map) []string {
	spec := stringOf(rule, "port")

	var out []string

	for _, port := range slices.Sorted(maps.Keys(adminPorts)) {
		if !portSpecCovers(spec, port) {
			continue
		}

		for _, source := range arrayOf(rule, "sourceIps") {
			if !source.IsString() {
				continue
			}

			cidr := source.AsString()
			if cidr != worldCIDR && cidr != worldCIDRIPv6 {
				continue
			}

			out = append(out, fmt.Sprintf(
				"firewall rule port %s opens port %s (%s) to %s. Restrict it to network.adminCIDRs "+
					"in the topology: a world-open Talos API is a remote node reset, and a "+
					"world-open Kubernetes API is an authentication attempt away from the cluster.",
				spec, port, adminPorts[port], cidr))
		}
	}

	return out
}

// portSpecCovers reports whether a rule's port field — a port, a "low-high"
// range or "any", the three forms hcloud accepts — includes port. A malformed
// spec covers nothing: hcloud rejects it before it can open anything.
func portSpecCovers(spec, port string) bool {
	if spec == portAny || spec == port {
		return true
	}

	low, high, isRange := strings.Cut(spec, "-")
	if !isRange {
		return false
	}

	lo, loErr := strconv.Atoi(low)
	hi, hiErr := strconv.Atoi(high)
	p, pErr := strconv.Atoi(port)

	if loErr != nil || hiErr != nil || pErr != nil {
		return false
	}

	return lo <= p && p <= hi
}

// serverJoinsPrivateNetwork guards the assumption the whole design rests on.
//
// etcd advertises its peers on network.nodeSubnet and kubelet pins its node IP
// to the same subnet — both added when the control plane went to three members,
// because etcd on the public interface is filtered by the firewall and the
// members never form a quorum. A server created without a network attachment
// still joins the cluster, so nothing looks broken until something needs the
// private path.
//
//nolint:ireturn // policyx.ResourceValidationPolicy IS the SDK's policy type.
func serverJoinsPrivateNetwork() policyx.ResourceValidationPolicy {
	return policyx.NewResourceValidationPolicy(
		"hcloud-server-joins-private-network",
		policyx.ResourceValidationPolicyArgs{
			ConfigSchema:     nil, // this policy takes no configuration
			Description:      "hcloud servers must attach to the cluster's private network.",
			EnforcementLevel: policyx.EnforcementLevelMandatory,
			ValidateResource: func(_ context.Context, args policyx.ResourceValidationArgs) error {
				if args.Resource.Type != typeHcloudServer {
					return nil
				}

				if len(arrayOf(args.Resource.Properties, "networks")) > 0 {
					return nil
				}

				args.Manager.ReportViolation(
					"server has no private network attachment. etcd advertises its peers on "+
						"network.nodeSubnet and kubelet pins its node IP to it, so cluster traffic "+
						"would cross the public interface — where the firewall filters it and the "+
						"cloud controller manager writes no routes.",
					args.Resource.URN)

				return nil
			},
		})
}

// serverDeletesBeforeReplace holds the one replacement order a Hetzner server
// allows. A server name is unique in the project, so Pulumi's default
// create-before-delete has its create rejected — `server name is already used`
// — with the old server still standing, measured on a deliberate replacement.
//
//nolint:ireturn // policyx.ResourceValidationPolicy IS the SDK's policy type.
func serverDeletesBeforeReplace() policyx.ResourceValidationPolicy {
	return policyx.NewResourceValidationPolicy(
		"hcloud-server-deletes-before-replace",
		policyx.ResourceValidationPolicyArgs{
			ConfigSchema:     nil, // this policy takes no configuration
			Description:      "hcloud servers must be replaced delete-first.",
			EnforcementLevel: policyx.EnforcementLevelMandatory,
			ValidateResource: func(_ context.Context, args policyx.ResourceValidationArgs) error {
				if args.Resource.Type != typeHcloudServer || args.Resource.Options.DeleteBeforeReplace {
					return nil
				}

				args.Manager.ReportViolation(
					"server is replaced create-first. A Hetzner server name is unique in the project, "+
						"so the create is refused while the old server stands and the replacement "+
						"fails having changed nothing. Set pulumi.DeleteBeforeReplace.",
					args.Resource.URN)

				return nil
			},
		})
}

// clusterTierKeepsItsProtections holds, across the whole stack, the
// protections a teardown task and the secrets export rely on.
//
// Each is already set by internal/pkg/hetzner and pinned by its tests. This
// binds the resources rather than that code path, and it is the one place a
// MISSING resource can be seen: a resource policy runs per resource, so
// "exactly one secrets bundle" has nothing to run on when there are none.
//
//nolint:ireturn // policyx.StackValidationPolicy IS the SDK's policy type.
func clusterTierKeepsItsProtections() policyx.StackValidationPolicy {
	return policyx.NewStackValidationPolicy(
		"cluster-tier-keeps-its-protections",
		policyx.StackValidationPolicyArgs{
			ConfigSchema: nil, // this policy takes no configuration
			Description: "The cluster tier holds one protected Talos secrets bundle, and protects " +
				"its control plane and its API load balancer.",
			EnforcementLevel: policyx.EnforcementLevelMandatory,
			ValidateStack: func(_ context.Context, args policyx.StackValidationArgs) error {
				for _, found := range clusterTierViolations(args.Resources) {
					args.Manager.ReportViolation(found.message, found.urn)
				}

				return nil
			},
		})
}

// violation is one report, separated from the manager so the judgement can be
// tested on its own.
type violation struct {
	message string
	urn     string
}

// clusterTierViolations is the judgement behind clusterTierKeepsItsProtections.
//
// A stack with no hcloud server is not the cluster tier — the backup tier and
// the layers declare none — and nothing here applies to it.
func clusterTierViolations(resources []policyx.AnalyzerResource) []violation {
	var (
		out     []violation
		bundles int
	)

	servers, k3s := tierShape(resources)

	if servers == 0 {
		return nil
	}

	for _, res := range resources {
		switch {
		case k3s && res.Type == typeRandomPassword:
			out = append(out, k3sTokenViolations(res)...)
		case res.Type == talossecrets.SecretsResourceType:
			bundles++

			if !res.Options.Protect {
				out = append(out, violation{
					"the Talos secrets bundle is not protected. It is the cluster CA, nothing " +
						"regenerates it, and task cluster:destroy keeps it only because Protect refuses the delete.",
					res.URN,
				})
			}
		case res.Type == typeHcloudServer && isControlPlane(res) && !res.Options.Protect:
			out = append(out, violation{
				"control-plane server is not protected. etcd is on its disk, and a replacement " +
					"planned by an innocent-looking edit takes the member with it.",
				res.URN,
			})
		case res.Type == typeHcloudLoadBalancer && !res.Options.Protect:
			out = append(out, violation{
				"the API load balancer is not protected. Its address is the cluster endpoint in " +
					"every certificate and machine configuration, and a replacement hands back another.",
				res.URN,
			})
		}
	}

	// A K3s tier keeps its CAs in stack config, not in a resource.
	if !k3s && bundles != 1 {
		out = append(out, violation{
			fmt.Sprintf("the cluster tier holds %d Talos secrets bundles, not one. Every certificate "+
				"descends from a single CA, and task cluster:secrets:export reads exactly one.", bundles),
			stackLevel,
		})
	}

	return out
}

// tierShape counts the servers in a stack and says whether it is a K3s tier.
func tierShape(resources []policyx.AnalyzerResource) (servers int, k3s bool) {
	for _, res := range resources {
		switch res.Type {
		case typeHcloudServer:
			servers++
		case clusterspec.K3sClusterResourceType:
			k3s = true
		}
	}

	return servers, k3s
}

// k3sTokenViolations checks the K3s join token: every node presents it and it
// encrypts the bootstrap data in etcd, so a regenerated one admits no node
// that joins afterwards.
func k3sTokenViolations(res policyx.AnalyzerResource) []violation {
	if res.Options.Protect {
		return nil
	}

	return []violation{{
		"the K3s join token is not protected. It encrypts the cluster's bootstrap data, " +
			"and a regenerated one admits no new node.",
		res.URN,
	}}
}

// isControlPlane reads the role label the cluster tier puts on every server.
func isControlPlane(res policyx.AnalyzerResource) bool {
	labels, ok := res.Properties.GetOk("labels")
	if !ok || !labels.IsMap() {
		return false
	}

	return stringOf(labels.AsMap(), clusterspec.LabelRole) == clusterspec.RoleControlPlane
}

// helmReleasePinsVersion catches a chart that never went through internal/pkg/charts.
//
// That registry rejects a floating version with its own pattern, and
// tools/charts reports what is outdated — but both only see the charts declared
// in the registry. A Release built straight from the Kubernetes provider
// resolves to whatever the repository serves at apply time, so the same commit
// produces different clusters on different days.
//
//nolint:ireturn // policyx.ResourceValidationPolicy IS the SDK's policy type.
func helmReleasePinsVersion() policyx.ResourceValidationPolicy {
	return policyx.NewResourceValidationPolicy(
		"helm-release-pins-chart-version",
		policyx.ResourceValidationPolicyArgs{
			ConfigSchema:     nil, // this policy takes no configuration
			Description:      "Helm releases must pin an explicit chart version.",
			EnforcementLevel: policyx.EnforcementLevelMandatory,
			ValidateResource: func(_ context.Context, args policyx.ResourceValidationArgs) error {
				if args.Resource.Type != typeHelmRelease {
					return nil
				}

				if strings.TrimSpace(stringOf(args.Resource.Properties, "version")) != "" {
					return nil
				}

				args.Manager.ReportViolation(
					"Helm release pins no chart version: it resolves to whatever the repository "+
						"serves at apply time, so the same commit yields different clusters. Declare "+
						"the chart in internal/pkg/charts, which is the version source of record.",
					args.Resource.URN)

				return nil
			},
		})
}

// stringOf reads a string property, and answers "" for a missing one or one of
// another type. A policy must not panic on a resource shape it did not expect:
// that fails the whole preview with a stack trace instead of a verdict.
func stringOf(m property.Map, key string) string {
	value, ok := m.GetOk(key)
	if !ok || !value.IsString() {
		return ""
	}

	return value.AsString()
}

// arrayOf reads an array property as a plain slice, and answers nil for a
// missing one or one of another type — same reason as stringOf.
func arrayOf(m property.Map, key string) []property.Value {
	value, ok := m.GetOk(key)
	if !ok || !value.IsArray() {
		return nil
	}

	return value.AsArray().AsSlice()
}
