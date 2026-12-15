package main

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
)

// sparse is a topology that states only what has no default, which is the
// shape every committed one has. Loading it is what fills in the
// architecture and the server types.
const sparse = `
apiVersion: hetzner-iac/v1
kind: Cluster
metadata:
  name: platform-dev
placement:
  location: hel1
network:
  adminCIDRs: [203.0.113.4/32]
talos:
  version: v1.13.10
kubernetes:
  version: v1.37.1
controlPlane:
  count: 3
`

// armWithAPool exercises the other architecture and a worker pool, because
// both change what the node column has to say.
const armWithAPool = `
apiVersion: hetzner-iac/v1
kind: Cluster
metadata:
  name: platform-arm
placement:
  location: fsn1
network:
  adminCIDRs: [203.0.113.4/32]
talos:
  version: v1.13.10
  architecture: arm
kubernetes:
  version: v1.37.1
controlPlane:
  count: 1
workerPools:
  - name: general
    count: 2
`

// counted is a listing's resource count, which the SDK leaves nil when the
// backend sends none.
func counted(n int) *int { return &n }

func loaded(t *testing.T, raw string) topologyFile {
	t.Helper()

	topology, err := clusterspec.ParseTopology([]byte(raw))
	require.NoError(t, err)

	return topologyFile{Topology: topology}
}

// TestMerge_IsTheUnionOfBothSources keeps an environment from disappearing
// because one half of it is absent.
//
// The two halves are independent: the backend knows which stacks exist and
// the working copy holds the topologies, and `cluster.<stack>.yaml` is
// gitignored — so a stack whose description lives in somebody else's clone is
// the normal case rather than an error, and a topology for a stack nobody has
// created yet is what a new environment looks like before init.
func TestMerge_IsTheUnionOfBothSources(t *testing.T) {
	t.Parallel()

	listing := []auto.StackSummary{
		{Name: "dev", LastUpdate: "2026-09-15T13:42:52.000Z", ResourceCount: counted(24)},
		{Name: "orphan", ResourceCount: counted(0)},
	}

	environments := merge(listing, map[string]topologyFile{
		"dev":     loaded(t, sparse),
		"planned": loaded(t, armWithAPool),
		"broken":  {Err: assert.AnError},
	})

	names := make([]string, 0, len(environments))
	for _, environment := range environments {
		names = append(names, environment.Name)
	}

	assert.Equal(t, []string{"broken", "dev", "orphan", "planned"}, names,
		"sorted by name, and every environment from either source is present")

	byName := map[string]Environment{}
	for _, environment := range environments {
		byName[environment.Name] = environment
	}

	assert.Equal(t, "yes", state(byName["dev"]), "both halves")
	assert.Equal(t, 24, byName["dev"].Resources)

	assert.Equal(t, "missing", state(byName["orphan"]),
		"a stack with no topology in this working copy")
	assert.Equal(t, "no stack", state(byName["planned"]),
		"a topology for a stack that has not been created")
	assert.Equal(t, "invalid", state(byName["broken"]),
		"a topology that is there and unreadable is not the same as one that is absent")
}

// TestMerge_MatchesAStackTheBackendQualifiesByOrganisation is Pulumi Cloud's
// listing, which names a stack `acme/dev` while its topology is
// cluster.dev.yaml.
//
// Matched exactly, the one environment read as two rows: a stack with no
// topology, and a topology with no stack — both wrong, and the second invites
// an init over a stack that exists.
func TestMerge_MatchesAStackTheBackendQualifiesByOrganisation(t *testing.T) {
	t.Parallel()

	listing := []auto.StackSummary{
		{Name: "acme/dev", ResourceCount: counted(24)},
		{Name: "acme/predev", ResourceCount: counted(3)},
	}

	environments := merge(listing, map[string]topologyFile{"dev": loaded(t, sparse)})

	byName := map[string]Environment{}
	for _, environment := range environments {
		byName[environment.Name] = environment
	}

	require.Len(t, environments, 2, "one environment per stack, not one per spelling of its name")
	assert.Equal(t, "yes", state(byName["dev"]), "both halves")
	assert.Equal(t, 24, byName["dev"].Resources)
	assert.Equal(t, "missing", state(byName["acme/predev"]),
		"a stack whose name merely ends in the same letters is another stack")
}

// TestMerge_AStackWithNoCountHoldsNone is a stack created and never updated:
// the backend sends no resource count, the SDK leaves it nil, and the row says
// zero rather than failing or dropping the stack.
func TestMerge_AStackWithNoCountHoldsNone(t *testing.T) {
	t.Parallel()

	environments := merge([]auto.StackSummary{{Name: "fresh"}}, nil)

	require.Len(t, environments, 1)
	assert.True(t, environments[0].InBackend)
	assert.Equal(t, 0, environments[0].Resources)
	assert.Equal(t, "missing", state(environments[0]))
}

// TestTable_LeavesNoCellBlank pins the marker rather than the widths: a blank
// cell reads as a value of nothing, and every one of these means "not knowable
// from here".
func TestTable_LeavesNoCellBlank(t *testing.T) {
	t.Parallel()

	environments := merge([]auto.StackSummary{{Name: "orphan", ResourceCount: counted(0)}},
		map[string]topologyFile{"planned": loaded(t, armWithAPool)})

	rendered := table(environments)
	lines := strings.Split(strings.TrimSpace(rendered), "\n")
	require.Len(t, lines, 3, "a header and one line per environment")

	assert.Contains(t, lines[0], "STACK")
	assert.Contains(t, lines[0], "RESOURCES")

	// The stack with no topology: the topology columns cannot be filled.
	assert.Contains(t, lines[1], "orphan")
	assert.Contains(t, lines[1], missing)
	assert.Contains(t, lines[1], "never", "a stack that exists and was never updated")

	// The topology with no stack: the backend columns cannot be filled.
	assert.Contains(t, lines[2], "planned")
	assert.Contains(t, lines[2], "fsn1")
	assert.Contains(t, lines[2], "arm")
}

// TestSummary_NamesTheEffectiveServerTypes is the reason this reads a loaded
// topology rather than the file.
//
// Every committed topology leaves the server types out and takes the default
// for its architecture, so printing the field verbatim would show a blank for
// the commonest case.
func TestSummary_NamesTheEffectiveServerTypes(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "3 x cx23", summary(loaded(t, sparse).Topology),
		"the x86 default, which the file does not state")
	assert.Equal(t, "1 x cax11, 2 x cax21", summary(loaded(t, armWithAPool).Topology),
		"the arm defaults, control plane first and then each pool")
}

func TestWhen_SaysNeverRatherThanNothing(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "never", when(""))
	assert.Equal(t, "2026-09-15 13:42Z", when("2026-09-15T13:42:52.000Z"))
	assert.Equal(t, "whenever", when("whenever"),
		"an unparseable stamp is Pulumi's own value, shown rather than dropped")
}

func TestRun_ListTakesOneArgument(t *testing.T) {
	t.Parallel()

	for name, args := range map[string][]string{
		"no directory": {"list"},
		"too many":     {"list", "infra/cluster-k8s", "dev"},
		"none":         {},
		// exists, ensure and ref moved to pulumi-kit. Naming one here must
		// fail rather than be silently ignored, or a taskfile left on the old
		// spelling would look like it ran.
		"ensure": {"ensure", "infra/cluster-k8s", "dev"},
		"ref":    {"ref", "infra/cluster-k8s", "dev"},
	} {
		err := run(context.Background(), args, deps{})

		require.Error(t, err, name)
		assert.Contains(t, err.Error(), "usage: stack list <cluster-dir>", name)
	}
}

func TestTopologies_ListsOnlyTheNamesTheClusterTierLoads(t *testing.T) {
	t.Parallel()

	// cluster.a.b.yaml is no stack's file, and the template is no environment.
	dir := t.TempDir()
	for _, name := range []string{"cluster.dev.yaml", "cluster.a.b.yaml", "cluster.example.yaml", "Pulumi.yaml"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(sparse), 0o600))
	}

	files, err := topologies(dir)
	require.NoError(t, err)

	assert.Equal(t, []string{"dev"}, slices.Collect(maps.Keys(files)))
	assert.NoError(t, files["dev"].Err)
}
