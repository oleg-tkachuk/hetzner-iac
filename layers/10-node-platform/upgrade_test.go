package main

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterref"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/layer"

	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	"github.com/pulumi/pulumi/sdk/v3/go/pulumi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

const testRelease = "v1.37.1+k3s1"

// upgradeMocks is the cluster tier publishing a K3s release, or none, and a
// record of every Plan the layer declares.
type upgradeMocks struct {
	stackMocks

	release string

	mu    sync.Mutex
	plans map[string]resource.PropertyMap
	types []string
}

func (m *upgradeMocks) NewResource(args pulumi.MockResourceArgs) (string, resource.PropertyMap, error) {
	if args.TypeToken == "pulumi:pulumi:StackReference" {
		outputs := m.outputs()
		outputs[resource.PropertyKey(clusterref.OutputK3sVersion)] = resource.NewStringProperty(m.release)

		return args.Name, resource.PropertyMap{"outputs": resource.NewObjectProperty(outputs)}, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.types = append(m.types, args.TypeToken)
	if args.TypeToken == "kubernetes:upgrade.cattle.io/v1:Plan" {
		m.plans[args.Name] = args.Inputs
	}

	return args.Name, args.Inputs, nil
}

// deployUpgrades runs the two upgrade components against a tier publishing
// release, and returns what they declared.
func deployUpgrades(t *testing.T, release string) *upgradeMocks {
	t.Helper()

	raw, err := json.Marshal(map[string]string{testProject + ":clusterStackRef": "acme/hetzner-cluster/test"})
	require.NoError(t, err)
	t.Setenv("PULUMI_CONFIG", string(raw))

	mocks := &upgradeMocks{release: release, plans: map[string]resource.PropertyMap{}}

	require.NoError(t, pulumi.RunErr(func(ctx *pulumi.Context) error {
		runner, newErr := layer.New(ctx)
		if newErr != nil {
			return newErr
		}

		controller, createErr := createUpgradeController(runner, nil)
		if createErr != nil {
			return createErr
		}

		var after []pulumi.Resource
		if controller != nil {
			after = append(after, controller)
		}

		_, createErr = createUpgradePlans(runner, after)

		return createErr
	}, pulumi.WithMocks(testProject, testStack, mocks)))

	return mocks
}

func TestUpgrades_OnK3sWriteBothPlansForThePublishedRelease(t *testing.T) {
	mocks := deployUpgrades(t, testRelease)

	require.Len(t, mocks.plans, 2)

	for _, name := range []string{ServerPlan, AgentPlan} {
		require.Contains(t, mocks.plans, name)

		spec := mocks.plans[name]["spec"].ObjectValue()
		assert.Equal(t, testRelease, spec["version"].StringValue(), name)
		assert.Equal(t, UpgradeServiceAccount, spec["serviceAccountName"].StringValue(), name)
		assert.Equal(t, UpgradeNamespace,
			mocks.plans[name]["metadata"].ObjectValue()["namespace"].StringValue(), name)
	}
}

func TestUpgrades_OnTalosCreateNothing(t *testing.T) {
	mocks := deployUpgrades(t, "")

	assert.Empty(t, mocks.plans)
	assert.NotContains(t, mocks.types, "kubernetes:yaml:ConfigGroup")
}

// TestAgentPlan_WaitsForTheServers holds the order Kubernetes requires: no
// kubelet newer than the API server it talks to.
func TestAgentPlan_WaitsForTheServers(t *testing.T) {
	t.Parallel()

	prepare, ok := AgentPlanSpec(testRelease)["prepare"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{"prepare", ServerPlan}, prepare["args"])
}

// TestPlans_SplitTheNodesBetweenThem: every node is either a server or an
// agent, so a node matching neither selector would never be upgraded.
func TestPlans_SplitTheNodesBetweenThem(t *testing.T) {
	t.Parallel()

	selector := func(spec map[string]any) map[string]any {
		expressions := spec["nodeSelector"].(map[string]any)["matchExpressions"].([]any)
		require.Len(t, expressions, 1)

		return expressions[0].(map[string]any)
	}

	server, agent := selector(ServerPlanSpec(testRelease)), selector(AgentPlanSpec(testRelease))

	assert.Equal(t, ControlPlaneLabel, server["key"])
	assert.Equal(t, ControlPlaneLabel, agent["key"])
	assert.Equal(t, "In", server["operator"])
	assert.Equal(t, "DoesNotExist", agent["operator"])

	// Servers are never drained: they run etcd and the API.
	assert.NotContains(t, ServerPlanSpec(testRelease), "drain")
	assert.Equal(t, 1, ServerPlanSpec(testRelease)["concurrency"])
}

// TestUpgradeManifest_NamesWhatThePlansAssume reads the vendored copy: the
// Plans name its namespace and account, and a refresh that renamed either
// would leave Plans nothing acts on.
func TestUpgradeManifest_NamesWhatThePlansAssume(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(UpgradeControllerManifest)
	require.NoError(t, err)

	found := map[string]string{}

	for _, document := range splitDocuments(string(raw)) {
		var object struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name      string            `json:"name"`
				Namespace string            `json:"namespace"`
				Labels    map[string]string `json:"labels"`
			} `json:"metadata"`
		}

		require.NoError(t, yaml.Unmarshal([]byte(document), &object))

		found[object.Kind+"/"+object.Metadata.Namespace+"/"+object.Metadata.Name] = object.Metadata.Labels["pod-security.kubernetes.io/enforce"]
	}

	assert.Contains(t, found, "ServiceAccount/"+UpgradeNamespace+"/"+UpgradeServiceAccount)

	// The Jobs are privileged and on the host's namespaces.
	assert.Equal(t, "privileged", found["Namespace//"+UpgradeNamespace])
}

// splitDocuments is a multi-document YAML file, one entry per object.
func splitDocuments(raw string) []string {
	var documents []string

	for _, document := range strings.Split(raw, "\n---\n") {
		if strings.TrimSpace(afterComments(document)) != "" {
			documents = append(documents, document)
		}
	}

	return documents
}

// afterComments drops comment lines, so the provenance header is no document.
func afterComments(document string) string {
	var kept []string

	for _, line := range strings.Split(document, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			kept = append(kept, line)
		}
	}

	return strings.Join(kept, "\n")
}

// TestBoundController_SetsResourcesOnTheDeploymentOnly reads the vendored
// Deployment through the transformation the ConfigGroup applies.
func TestBoundController_SetsResourcesOnTheDeploymentOnly(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(UpgradeControllerManifest)
	require.NoError(t, err)

	deployments := 0

	for _, document := range splitDocuments(string(raw)) {
		var state map[string]any

		require.NoError(t, yaml.Unmarshal([]byte(document), &state))
		boundController(state)

		containers := nestedContainers(state)
		if state["kind"] != "Deployment" {
			assert.Empty(t, containers)

			continue
		}

		deployments++

		require.NotEmpty(t, containers)

		for _, container := range containers {
			assert.Equal(t, UpgradeControllerResources, container.(map[string]any)["resources"])
		}
	}

	assert.Equal(t, 1, deployments)
}

func nestedContainers(state map[string]any) []any {
	spec, _ := state["spec"].(map[string]any)
	template, _ := spec["template"].(map[string]any)
	podSpec, _ := template["spec"].(map[string]any)
	containers, _ := podSpec["containers"].([]any)

	return containers
}
