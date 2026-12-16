// The upgrade half of this layer: system-upgrade-controller and the two Plans
// that roll a K3s cluster to the release its topology declares.
//
// K3s nodes are configured once, by cloud-init, and the cluster tier ignores
// user data after a server exists — so changing k3s.version in the topology
// reaches a new node and no running one. The controller closes that gap the
// way K3s documents: a Plan names a release, and the controller runs a Job on
// each matching node that swaps the binary and restarts K3s.
//
// The release is the cluster tier's, published as k3sVersion, so the topology
// stays the one place it is written. Talos publishes it empty and upgrades
// through talosctl, so on Talos neither component creates anything.
package main

import (
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/layer"

	apiextensions "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/apiextensions"
	metav1 "github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/meta/v1"
	"github.com/pulumi/pulumi-kubernetes/sdk/v4/go/kubernetes/yaml"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
)

// Component names, and the files the controller is installed from.
const (
	UpgradeControllerComponent = "system-upgrade-controller"
	UpgradePlansComponent      = "k3s-upgrade-plans"

	UpgradeControllerManifest = "manifests/system-upgrade-controller.yaml"
	UpgradeCRDManifest        = "manifests/system-upgrade-controller-crd.yaml"
)

// What the vendored manifest creates, and what the Plans must name: a Plan
// is only acted on in the controller's own namespace, and its Jobs run as
// this account, which is the one the manifest binds the drain role to.
const (
	UpgradeNamespace      = "system-upgrade"
	UpgradeServiceAccount = "system-upgrade"
)

// The Plans, by name. The agent Plan's prepare step waits on the server one
// by this name, which is what makes workers upgrade only after every server.
const (
	ServerPlan = "k3s-server"
	AgentPlan  = "k3s-agent"
)

// UpgradeImage is the image K3s publishes for exactly this: it carries the
// k3s binary of the tag the controller derives from the Plan's version, `+`
// spelled `-`.
const UpgradeImage = "rancher/k3s-upgrade"

// ControlPlaneLabel is the label K3s puts on every server.
const ControlPlaneLabel = "node-role.kubernetes.io/control-plane"

// DrainSkipWaitSeconds bounds how long a drain waits on a pod already being
// deleted before it moves on, so one slow finaliser cannot hold a worker
// cordoned for the Job's whole deadline.
const DrainSkipWaitSeconds = 60

// DrainTimeout bounds the whole drain below the Job's deadline (the vendored
// SYSTEM_UPGRADE_JOB_ACTIVE_DEADLINE_SECONDS, 900s), so an eviction a
// PodDisruptionBudget refuses fails in the drain's own log rather than as a
// Job killed for its deadline.
const DrainTimeout = "10m"

// UpgradeKubectlImage is the kubectl the controller cordons and drains with.
// Upstream pins rancher/kubectl:v1.30.3, far outside kubectl's one-minor skew
// against the releases the topology declares; TestUpgradeKubectl_* keeps
// this within one minor of the example topology's release.
const UpgradeKubectlImage = "rancher/kubectl:v1.36.2"

// The vendored ConfigMap the controller reads its Job defaults from, and the
// key that names the kubectl image.
const (
	UpgradeControllerEnv = "default-controller-env"
	KubectlImageKey      = "SYSTEM_UPGRADE_JOB_KUBECTL_IMAGE"
)

// createUpgradeController installs the vendored CRD and controller, on K3s.
//
// A ConfigGroup over the committed copies, as 30-cluster-services installs
// its approver: nothing is fetched at apply time and the diff is reviewable.
func createUpgradeController(r *layer.Runner, dependencies []pulumi.Resource) (pulumi.Resource, error) {
	release, err := r.Cluster.K3sRelease()
	if err != nil {
		return nil, err
	}

	if release == "" {
		r.Log.Skipped(UpgradeControllerComponent, "the cluster is not K3s; Talos upgrades through talosctl")

		return nil, nil
	}

	r.Log.Step(UpgradeControllerComponent, "installed, so nodes follow the topology's K3s release")

	return yaml.NewConfigGroup(r.Ctx, UpgradeControllerComponent, &yaml.ConfigGroupArgs{
		Files:           []string{UpgradeCRDManifest, UpgradeControllerManifest},
		Transformations: []yaml.Transformation{boundController},
	}, r.With(layer.DependsOn(dependencies)...)...)
}

// UpgradeControllerResources bound the controller, which upstream ships with
// none — on a control-plane node that also runs etcd. Set here rather than
// in the vendored copy, so the copy still matches its recorded digest.
var UpgradeControllerResources = map[string]any{
	"requests": map[string]any{"cpu": "10m", "memory": "32Mi"},
	"limits":   map[string]any{"memory": "128Mi"},
}

// boundController sets UpgradeControllerResources on the controller's
// containers and UpgradeKubectlImage in its Job defaults, and leaves every
// other object as vendored.
func boundController(state map[string]any, _ ...pulumi.ResourceOption) {
	switch state["kind"] {
	case "Deployment":
		boundContainers(state)
	case "ConfigMap":
		metadata, _ := state["metadata"].(map[string]any)
		if metadata["name"] != UpgradeControllerEnv {
			return
		}

		data, _ := state["data"].(map[string]any)
		if data == nil {
			data = map[string]any{}
			state["data"] = data
		}

		data[KubectlImageKey] = UpgradeKubectlImage
	}
}

func boundContainers(state map[string]any) {
	spec, _ := state["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)

	for _, container := range containers {
		if typed, ok := container.(map[string]any); ok {
			typed["resources"] = UpgradeControllerResources
		}
	}
}

// createUpgradePlans writes the server and agent Plans for the release.
//
// Returned as the agent Plan, which depends on the server one, so a
// component ordered after this one follows both.
func createUpgradePlans(r *layer.Runner, dependencies []pulumi.Resource) (pulumi.Resource, error) {
	release, err := r.Cluster.K3sRelease()
	if err != nil {
		return nil, err
	}

	if release == "" {
		r.Log.Skipped(UpgradePlansComponent, "the cluster is not K3s")

		return nil, nil
	}

	r.Log.Step(UpgradePlansComponent, "every node rolled to "+release+", servers first, one node at a time")

	server, err := newPlan(r, ServerPlan, ServerPlanSpec(release), dependencies)
	if err != nil {
		return nil, err
	}

	return newPlan(r, AgentPlan, AgentPlanSpec(release), append(dependencies, server))
}

func newPlan(r *layer.Runner, name string, spec map[string]any, dependencies []pulumi.Resource) (pulumi.Resource, error) {
	// Untyped for the reason the ClusterIssuer is: the CRD is installed by
	// the component this follows, not known at compile time.
	return apiextensions.NewCustomResource(r.Ctx, name, &apiextensions.CustomResourceArgs{
		ApiVersion: pulumi.String("upgrade.cattle.io/v1"),
		Kind:       pulumi.String("Plan"),
		Metadata: &metav1.ObjectMetaArgs{
			Name:      pulumi.String(name),
			Namespace: pulumi.String(UpgradeNamespace),
		},
		OtherFields: map[string]any{"spec": spec},
	}, r.With(layer.DependsOn(dependencies)...)...)
}

// ServerPlanSpec upgrades the control plane, one server at a time.
//
// Cordoned, not drained: a server in this topology runs etcd and the API, and
// draining it evicts what the API needs while it restarts. One at a time,
// because etcd keeps quorum only while a majority is up.
func ServerPlanSpec(release string) map[string]any {
	return map[string]any{
		"version":            release,
		"concurrency":        1,
		"cordon":             true,
		"serviceAccountName": UpgradeServiceAccount,
		"nodeSelector": map[string]any{
			"matchExpressions": []any{
				map[string]any{"key": ControlPlaneLabel, "operator": "In", "values": []any{"true"}},
			},
		},
		"tolerations": tolerateEverything(),
		"upgrade":     map[string]any{"image": UpgradeImage},
	}
}

// AgentPlanSpec upgrades the workers after the servers, one at a time.
//
// The prepare step blocks until the server Plan is complete: Kubernetes
// allows a kubelet older than the API server and refuses the reverse.
// Workers are drained, so their pods move before K3s restarts under them.
func AgentPlanSpec(release string) map[string]any {
	return map[string]any{
		"version":            release,
		"concurrency":        1,
		"serviceAccountName": UpgradeServiceAccount,
		"nodeSelector": map[string]any{
			"matchExpressions": []any{
				map[string]any{"key": ControlPlaneLabel, "operator": "DoesNotExist"},
			},
		},
		"tolerations": tolerateEverything(),
		"prepare": map[string]any{
			"image": UpgradeImage,
			"args":  []any{"prepare", ServerPlan},
		},
		"drain": map[string]any{
			"force":                    true,
			"timeout":                  DrainTimeout,
			"skipWaitForDeleteTimeout": DrainSkipWaitSeconds,
		},
		"upgrade": map[string]any{"image": UpgradeImage},
	}
}

// tolerateEverything lets the Job onto a node whatever it is tainted with —
// the control-plane taint, or a worker pool's own. The Job is pinned to one
// node by name, so this decides only that a tainted node is upgraded too.
func tolerateEverything() []any {
	return []any{map[string]any{"operator": "Exists"}}
}
