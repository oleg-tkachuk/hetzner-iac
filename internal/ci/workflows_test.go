package ci

import (
	"cmp"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/oleg-tkachuk/hetzner-iac/internal/ci/citest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// runDefaults is a `defaults.run` block, which a workflow and each of its jobs
// may carry.
type runDefaults struct {
	Run struct {
		WorkingDirectory string `json:"working-directory"`
	} `json:"run"`
}

// workflow is the part of a GitHub Actions workflow this test walks.
type workflow struct {
	Defaults runDefaults `json:"defaults"`
	Jobs     map[string]struct {
		Defaults runDefaults `json:"defaults"`
		Steps    []struct {
			Name             string `json:"name"`
			Run              string `json:"run"`
			WorkingDirectory string `json:"working-directory"`
		} `json:"steps"`
	} `json:"jobs"`
}

// relativeGoRun is how a step runs a tool by a path relative to where it
// stands.
const relativeGoRun = "go run ./"

// TestWorkflows_RunGoToolsFromTheWorkspace catches a relative package path
// that resolves against the wrong directory.
//
// `go run ./tools/stack` is correct in a step that runs at the repository
// root and wrong in one that sets working-directory: under
// infra/cluster-k8s it resolves to infra/cluster-k8s/tools/stack, and Go's answer is
// `stat .../infra/cluster-k8s/tools/stack: directory not found`. It failed the
// drift-detection workflow in exactly that way.
//
// Neither actionlint nor a compiler sees it: the path is a string until the
// step runs, and the step only runs on a schedule. The fix is the taskfiles'
// own idiom — address the tool absolutely, from $GITHUB_WORKSPACE.
func TestWorkflows_RunGoToolsFromTheWorkspace(t *testing.T) {
	t.Parallel()

	dir := filepath.Join("..", "..", ".github", "workflows")

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	var examined, wrong int

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".yaml") {
			continue
		}

		raw, readErr := os.ReadFile(filepath.Join(dir, entry.Name()))
		require.NoError(t, readErr)

		var parsed workflow
		require.NoError(t, yaml.Unmarshal(raw, &parsed), entry.Name())

		for job, spec := range parsed.Jobs {
			for _, step := range spec.Steps {
				if !strings.Contains(step.Run, relativeGoRun) {
					continue
				}

				examined++

				// The directory a step runs in is its own, else its job's
				// default, else the workflow's — GitHub's order. Reading the
				// step alone let a `defaults.run` on the job move every step
				// under it without this test seeing any of them.
				dir := cmp.Or(step.WorkingDirectory,
					spec.Defaults.Run.WorkingDirectory,
					parsed.Defaults.Run.WorkingDirectory)
				if dir == "" {
					continue
				}

				wrong++

				assert.Fail(t,
					"a relative go package path in a step that changed directory",
					"%s job %q step %q runs `go run ./…` from %s, where the package path does not resolve — address it as $GITHUB_WORKSPACE/…",
					entry.Name(), job, step.Name, dir)
			}
		}
	}

	// A step that runs a tool relatively must exist for the check above to
	// have asked anything. Without it, a renamed key in the struct would
	// match nothing and report a clean tree.
	assert.Positive(t, examined, "no step runs %s…, so nothing was checked", relativeGoRun)
	assert.Zero(t, wrong)
}

// gate is the part of a workflow these tests read: what a job is conditional
// on, and what the job it depends on publishes.
type gate struct {
	Jobs map[string]struct {
		If      string            `json:"if"`
		Outputs map[string]string `json:"outputs"`
	} `json:"jobs"`
}

// The two workflows whose gates these tests guard.
const (
	ciWorkflow       = "ci.yaml"
	securityWorkflow = "security.yaml"
)

func readGate(t *testing.T) gate {
	t.Helper()

	return readWorkflowGate(t, ciWorkflow)
}

func readWorkflowGate(t *testing.T, name string) gate {
	t.Helper()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
	require.NoError(t, err)

	var parsed gate
	require.NoError(t, yaml.Unmarshal(raw, &parsed))

	return parsed
}

// scannersThatAlwaysRun are the jobs in the security workflow with no
// `inputs.code` guard, each with the reason it is exempt.
var scannersThatAlwaysRun = map[string]string{
	"secrets": "a credential can arrive in any kind of file, and gitleaks reads the whole history rather than the diff",
}

// TestSecurityWorkflow_SkipsWhatAProseChangeCannotAffect holds the scope of
// the security workflow to what its scanners actually read.
//
// Four of the five answer from files a prose change does not touch — the
// module and the advisory database, go.sum and the manifests, the workflow
// files twice over — so running them on a documentation-only pull request
// re-asserts what the previous run asserted, for ten minutes. The fifth reads
// every file and is exempt above, by name and with its reason.
//
// The `!= false` form is the load-bearing part. On a schedule or a manual run
// there is no workflow_call, `inputs` is empty, and the input reads as null:
// plain truthiness would skip every scanner on exactly the run this workflow
// exists for, the one where the advisory database moved and the code did not.
func TestSecurityWorkflow_SkipsWhatAProseChangeCannotAffect(t *testing.T) {
	t.Parallel()

	workflow := readWorkflowGate(t, securityWorkflow)
	require.NotEmpty(t, workflow.Jobs, "%s declares no jobs; this test is checking nothing", securityWorkflow)

	for name, job := range workflow.Jobs {
		if reason, exempt := scannersThatAlwaysRun[name]; exempt {
			assert.NotContains(t, job.If, "inputs.code",
				"%s is listed as always running — %s — and carries an inputs.code guard anyway",
				name, reason)

			continue
		}

		assert.Contains(t, job.If, "inputs.code != false",
			"job %q in %s has no `if: inputs.code != false`, so it runs on a change it "+
				"cannot be affected by — or, if it must always run, belongs in "+
				"scannersThatAlwaysRun with the reason", name, securityWorkflow)
	}

	// The caller has to pass the answer, and the input's default is true — so
	// a half-finished rename fails safe by running everything, silently. This
	// is what says it out loud.
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", ciWorkflow))
	require.NoError(t, err)

	assert.Contains(t, string(raw), "code: ${{ needs.changes.outputs.relevant == 'true' }}",
		"%s calls the security workflow without passing `code`, so every scanner falls back "+
			"to the default and a prose change runs all of them", ciWorkflow)
}

// outputReference finds `needs.<job>.outputs.<name>` in a condition.
var outputReference = regexp.MustCompile(`needs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)`)

// TestCI_EveryGateNamesAnOutputThatExists is the guard for the cheapest and
// worst failure this workflow can have.
//
// A job whose `if:` reads an output that does not exist — a rename, a typo —
// evaluates to the empty string, compares unequal to 'true', and skips. The
// job reports as skipped, branch protection accepts a skipped required check
// as success, and the pull request goes green having run nothing at all.
// Nothing else in this repository would notice.
func TestCI_EveryGateNamesAnOutputThatExists(t *testing.T) {
	t.Parallel()

	workflow := readGate(t)

	var checked int

	for name, job := range workflow.Jobs {
		for _, found := range outputReference.FindAllStringSubmatch(job.If, -1) {
			producer, output := found[1], found[2]

			declared, ok := workflow.Jobs[producer]
			require.True(t, ok, "job %q is gated on job %q, which does not exist", name, producer)

			require.Contains(t, declared.Outputs, output,
				"job %q reads needs.%s.outputs.%s, which %s does not declare — "+
					"the condition would be empty and the job would skip silently",
				name, producer, output, producer)

			checked++
		}
	}

	assert.NotZero(t, checked, "no job is gated on a changed-path output any more")
}

// TestCI_EveryDeclaredOutputIsRead catches the other direction: an output
// nothing consumes is a gate somebody meant to wire up and did not.
func TestCI_EveryDeclaredOutputIsRead(t *testing.T) {
	t.Parallel()

	workflow := readGate(t)

	// The whole file, because a reader is not always a condition: the reusable
	// security workflow takes the same answer as a `with:` input.
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", ciWorkflow))
	require.NoError(t, err)

	for producer, job := range workflow.Jobs {
		for output := range job.Outputs {
			assert.Contains(t, string(raw), "needs."+producer+".outputs."+output,
				"job %q declares output %q that nothing reads", producer, output)
		}
	}
}

// inertPattern lifts the classifier out of the workflow's shell.
//
// Kept to the subset grep -E and Go's regexp read identically — alternation,
// anchors, character classes, escaped dots — so that testing it here is
// testing what CI runs, not an approximation of it.
var inertPattern = regexp.MustCompile(`(?m)^\s*inert='([^']+)'`)

// TestCI_ClassifiesDocumentationAsInert pins the one decision the gate makes.
//
// Both directions are failures, and they are not symmetrical. Calling a
// relevant file inert skips a check that would have failed — silent, green,
// and the reason this list excludes documentation rather than including code:
// the previous inclusion list skipped the test suite for a change to
// Taskfile.yaml or to a layer's manifests, both of which the suite asserts
// against. Calling documentation relevant only wastes eleven minutes.
func TestCI_ClassifiesDocumentationAsInert(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", ciWorkflow))
	require.NoError(t, err)

	found := inertPattern.FindStringSubmatch(string(raw))
	require.NotNil(t, found, "no inert pattern in %s", ciWorkflow)

	pattern, err := regexp.Compile(found[1])
	require.NoError(t, err, "the workflow's pattern does not compile as a regexp")

	for path, inert := range map[string]bool{
		// Documentation, and the files only the docs job reads: its links
		// check and the internal/ci/docs tests, which ignore relevance.
		"README.md":                       true,
		"docs/design.md":                  true,
		"docs/img/topology.png":           true,
		"LICENSE":                         true,
		".gitignore":                      true,
		".github/SECURITY.md":             true,
		".github/ISSUE_TEMPLATE/bug.yaml": true,

		// Code, and every other input a check reads. The taskfiles, the
		// manifests, the topology and these workflows are all asserted
		// against by the Go suite, which is why none of them may be inert.
		"internal/pkg/layer/runner.go":                   false,
		"go.mod":                                         false,
		"go.sum":                                         false,
		".golangci.yaml":                                 false,
		"internal/pkg/charts/argo-cd.yaml.tmpl":          false,
		"Taskfile.yaml":                                  false,
		"Taskfile.dev.yaml":                              false,
		"tasks/platform.task.yaml":                       false,
		"layers/20-network-policy/Pulumi.yaml":           false,
		"layers/20-network-policy/manifests/10-dns.yaml": false,
		"infra/cluster-k8s/cluster.example.yaml":             false,
		".github/workflows/ci.yaml":                      false,
		".github/actions/setup-go/action.yml":            false,
		".checkov.yaml":                                  false,
		"internal/ci/docs/gitignore_test.go":             false,
		// A kind of file nobody has classified yet. Relevant by default is
		// what makes forgetting safe.
		"tools/something/new.awk": false,
	} {
		assert.Equal(t, inert, pattern.MatchString(path), "%q", path)
	}
}

// TestCI_DocumentationLinkGateIgnoresRelevance holds the one thing about the
// docs job that a tidy-up would get wrong. It runs the links check and the
// documentation tests, and both are only worth anything ungated.
//
// Every other check in ci.yaml is gated on `changes.outputs.relevant`, and
// adding that `&&` here reads like consistency. It would disable the gate in
// the case it exists for. Documentation is INERT by design — see
// TestCI_ClassifiesDocumentationAsInert — so a prose-only change reports
// relevant=false, and a link gate that honours relevance would never run on a
// change to the documents whose links it checks.
//
// The other direction is covered too, and it is the less obvious half: a link
// breaks when the file it points at MOVES, or when a heading is renamed. Those
// are code and documentation changes with nothing broken in their own diff.
// The gate has to run on both, which means on everything.
func TestCI_DocumentationLinkGateIgnoresRelevance(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", ciWorkflow))
	require.NoError(t, err)

	// The job's own `if:`, taken from the block that starts at `  docs:` and
	// ends where the next job begins.
	block := regexp.MustCompile(`(?ms)^  docs:\n(.*?)(?:^  [a-z][a-z0-9-]*:\n)`).
		FindStringSubmatch(string(raw))
	require.Len(t, block, 2, "no docs job in %s", ciWorkflow)

	condition := regexp.MustCompile(`(?m)^\s*if:\s*(.+)$`).FindStringSubmatch(block[1])
	require.Len(t, condition, 2, "the docs job has no if: condition")

	assert.NotContains(t, condition[1], "relevant",
		"the documentation link gate is gated on changed-path relevance. Documentation is "+
			"inert, so that switches the gate off for exactly the changes it checks:\n  if: %s",
		condition[1])

	// And it still has to be a pull-request job rather than running on every
	// push, which is how every other job in this workflow is scoped.
	assert.Contains(t, condition[1], "pull_request",
		"the documentation link gate runs outside a pull request:\n  if: %s", condition[1])
}

// docsTestTask runs the tests that read documentation, in the one job a
// prose-only pull request does not skip.
const docsTestTask = "docs:check"

// docsTestPackage is where those tests live, relative to the repository root.
const docsTestPackage = "./internal/ci/docs/"

// TestCI_DocsJobRunsTheDocumentationTests keeps the documentation tests on the
// job that ignores relevance.
//
// Documentation is inert, so on a prose-only pull request the build job is
// skipped and `go test ./...` never reads the ADR index, the diagrams or
// .gitignore. Those tests ran only there once, and a change that broke one
// went green and failed on main.
func TestCI_DocsJobRunsTheDocumentationTests(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", ciWorkflow))
	require.NoError(t, err)

	block := regexp.MustCompile(`(?ms)^  docs:\n(.*?)(?:^  [a-z][a-z0-9-]*:\n)`).
		FindStringSubmatch(string(raw))
	require.Len(t, block, 2, "no docs job in %s", ciWorkflow)

	assert.Contains(t, block[1], "task -t "+citest.DevTaskfile+" "+docsTestTask,
		"the docs job does not run %s, so a prose-only pull request skips the tests that read prose",
		docsTestTask)

	devTaskfile, err := os.ReadFile(filepath.Join("..", "..", citest.DevTaskfile))
	require.NoError(t, err)

	body, declared := tasksIn(string(devTaskfile))[docsTestTask]
	require.True(t, declared, "%s declares no %s task", citest.DevTaskfile, docsTestTask)

	assert.Contains(t, body, "go test "+docsTestPackage,
		"the %s task does not test %s, which is where the documentation tests live",
		docsTestTask, docsTestPackage)

	_, statErr := os.Stat(filepath.Join("..", "..", docsTestPackage))
	assert.NoError(t, statErr, "%s is not there", docsTestPackage)
}

// TestDocsLinkTask_ChecksFragmentsOffline pins the two flags that decide what
// the gate is worth.
//
// Neither is cosmetic and neither fails loudly if dropped. Without
// --include-fragments the gate stops checking anchors, and a renamed heading
// leaves every link to it pointing at the top of the page — which is how
// GitHub renders a fragment it cannot find, with no error anywhere. Without
// --offline the gate starts depending on other people's uptime: GitHub's own
// release downloads returned 504 for twenty minutes while this was written,
// which would have failed a run that had nothing to do with them.
func TestDocsLinkTask_ChecksFragmentsOffline(t *testing.T) {
	t.Parallel()

	// In the dev taskfile, not the root one: the root manages the IaC, and the
	// checks live beside each other in the other entry point.
	raw, err := os.ReadFile(filepath.Join("..", "..", citest.DevTaskfile))
	require.NoError(t, err)

	block := regexp.MustCompile(`(?ms)^  docs:links:\n(.*?)(?:^  [a-z][a-z0-9:-]*:\n)`).
		FindStringSubmatch(string(raw))
	require.Len(t, block, 2, "no docs:links task in %s", citest.DevTaskfile)

	for _, flag := range []string{"--offline", "--include-fragments"} {
		assert.Contains(t, block[1], flag,
			"the docs:links task no longer passes %s", flag)
	}
}

// cacheReaders are the ways a job actually reads the shared Go build cache:
// a go command, or a tool that runs the compiler itself. A job restoring the
// cache must match one of these or it is restoring gigabytes for no reader.
var cacheReaders = []string{
	"go test", "go vet", "go run", "go build",
	// golangci-lint compiles every package it lints.
	"golangci/golangci-lint-action",
	// gosec type-checks the tree, through the task an operator runs. Named
	// without the `task` verb because the invocation carries `-t
	// Taskfile.dev.yaml` between the two — see
	// TestWorkflows_CallTasksThroughTheDevTaskfile.
	"security:gosec",
}

// cacheModes that mean the job is not restoring the shared cache for nothing:
// "off" reads none of it, "save" is the one writer and has to fill it.
var cacheModesWithoutAReader = map[string]bool{"off": true, "save": true}

// TestWorkflows_RestoreTheGoCacheOnlyWhereSomethingReadsIt catches the
// expensive mistake this workflow has made five times.
//
// The shared cache expands 789 MB into 4.4 GB. A job that compiles nothing
// gains nothing from it and pays the restore anyway, and the failure is
// invisible: the job goes green, just slowly, and the whole expensive half of
// CI queues behind it. Each of the five fixed jobs carries the measurement —
// 313 seconds of a 355-second checkov job, 300 for a two-second gitleaks scan,
// 184 for fifteen seconds of trivy.
//
// The sixth was the documentation job, found while scoping CI down for
// prose-only changes: 211 of its 220 seconds, on the one job such a change
// always runs.
func TestWorkflows_RestoreTheGoCacheOnlyWhereSomethingReadsIt(t *testing.T) {
	t.Parallel()

	var checked int

	for _, name := range []string{ciWorkflow, securityWorkflow} {
		raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		require.NoError(t, err, name)

		var parsed struct {
			Jobs map[string]struct {
				Steps []struct {
					Uses string            `json:"uses"`
					Run  string            `json:"run"`
					With map[string]string `json:"with"`
				} `json:"steps"`
			} `json:"jobs"`
		}

		require.NoError(t, yaml.Unmarshal(raw, &parsed), name)

		for job, declared := range parsed.Jobs {
			var restores bool

			for _, step := range declared.Steps {
				// The composite action, not upstream's actions/setup-go: only
				// the composite one touches the shared cache.
				if !strings.Contains(step.Uses, "./.github/actions/setup-go") {
					continue
				}

				mode := step.With["cache-mode"]
				if mode == "" {
					mode = "restore"
				}

				restores = !cacheModesWithoutAReader[mode]

				break
			}

			if !restores {
				continue
			}

			checked++

			var reads bool

			for _, step := range declared.Steps {
				for _, reader := range cacheReaders {
					if strings.Contains(step.Run, reader) || strings.Contains(step.Uses, reader) {
						reads = true
					}
				}
			}

			assert.True(t, reads,
				"job %q in %s restores the shared Go build cache and no step reads it: "+
					"pass cache-mode \"off\", or add the tool that compiles here to cacheReaders",
				job, name)
		}
	}

	assert.Positive(t, checked, "no job restores the shared cache any more; this test is checking nothing")
}

// privilegedByIssue are the workflows a GitHub issue can start. Each one is
// checked below for a guard on WHO wrote the issue.
var privilegedByIssue = []string{"renovate.yaml"}

// TestWorkflows_AnIssueCannotStartAJobForAStranger is a public-repository
// check written while the repository was still private.
//
// Renovate's Dependency Dashboard is an issue, and a ticked checkbox in it is
// meant to start a run at once rather than at the next cron — so the workflow
// listens for `issues: [edited]` and holds RENOVATE_TOKEN. The guard used to
// be the issue's TITLE, which is enough only while nobody else can open an
// issue: anyone may call theirs `Dependency Dashboard`.
//
// The author is what cannot be forged. Renovate opens the dashboard with
// RENOVATE_TOKEN, a personal access token of the repository owner, so
// `github.event.issue.user.login == github.repository_owner` is the exact
// test, and this holds it in place for whoever edits the trigger next. Not
// `renovate[bot]`: that is the hosted app's identity, which this repository
// does not use.
func TestWorkflows_AnIssueCannotStartAJobForAStranger(t *testing.T) {
	t.Parallel()

	var checked int

	for _, name := range privilegedByIssue {
		raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		require.NoError(t, err, name)

		text := string(raw)

		// Only workflows an issue can actually start. One that stops
		// listening needs no guard, and should not be failed for dropping it.
		if !strings.Contains(text, "issues:") {
			continue
		}

		checked++

		assert.Contains(t, text, "github.event.issue.user.login == github.repository_owner",
			".github/workflows/%s runs on an issue event without checking who wrote the "+
				"issue, so anyone who can open one can start it", name)
	}

	assert.Positive(t, checked, "no workflow listens for issues; this test is checking nothing")
}

// freeDiskAction is the composite action that makes room for the shared cache.
const freeDiskAction = ".github/actions/free-disk/action.yml"

// diskThreshold matches the shell variable holding how much room a cold build
// needs; bareMegabytes, a number a shell line could compare free space with.
// Three digits rather than five: a second guard at 9000 MB is as much a second
// standard as one at 15000, and nothing on an executable line of the action
// needs a number that large for any other reason.
var (
	diskThreshold = regexp.MustCompile(`(?m)^\s*need=(\d+)\s*$`)
	bareMegabytes = regexp.MustCompile(`\b\d{3,}\b`)
)

// compositeAction is the part of a composite action these tests read: the
// scripts its steps run.
type compositeAction struct {
	Runs struct {
		Steps []struct {
			Run string `json:"run"`
		} `json:"steps"`
	} `json:"runs"`
}

// TestFreeDisk_HasOneThresholdAndUsesItTwice keeps the decision to make room
// and the check that enough was made from disagreeing.
//
// They are the same standard: below it every preinstalled toolchain goes,
// above it nothing is removed, and after a removal the job fails if it is
// still short. Written as two numbers, one of them drifts — and the drift is
// silent in the worst direction, an action that frees nothing and then passes
// its own guard.
func TestFreeDisk_HasOneThresholdAndUsesItTwice(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", freeDiskAction))
	require.NoError(t, err)

	body := string(raw)

	found := diskThreshold.FindAllStringSubmatch(body, -1)
	require.Len(t, found, 1, "%s must name its threshold exactly once", freeDiskAction)

	threshold := found[0][1]

	// Both readers, by name rather than by value.
	for _, use := range []string{`[ "$before" -ge "$need" ]`, `[ "$after" -lt "$need" ]`} {
		assert.Contains(t, body, use,
			"%s no longer reads its threshold through $need at %q, so the two places can "+
				"disagree about how much room a cold build needs", freeDiskAction, use)
	}

	// And nowhere a second copy of the number, nor a second number. Only the
	// scripts are read, and only the lines a shell executes: the description
	// and the comments quote measurements — "87 476 MB", a run ID — which are
	// history rather than a standard. Every other line must name the
	// threshold through $need; a literal there, the same value or another,
	// is a second standard that drifts on its own.
	//
	// This loop once skipped exactly the value it should have found, and only
	// refused a second `need=` — which the Len above already refuses. A
	// hard-coded threshold in a message and a second guard at 15000 both
	// passed it.
	var action compositeAction
	require.NoError(t, yaml.Unmarshal(raw, &action), freeDiskAction)

	var lines int

	for _, step := range action.Runs.Steps {
		for line := range strings.Lines(step.Run) {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || diskThreshold.MatchString(line) {
				continue
			}

			lines++

			assert.Empty(t, bareMegabytes.FindAllString(line, -1),
				"%s spells a number where it should read $need (%s): %q",
				freeDiskAction, threshold, line)
		}
	}

	assert.Positive(t, lines, "%s has no script lines, so nothing was checked", freeDiskAction)
}

// FloatingRunner is the label that makes the OS under a job change on a date
// nobody here chose.
const FloatingRunner = "ubuntu-latest"

// pinnedRunner is the shape every job's runner takes instead: an Ubuntu label
// that names its release. The release itself is not spelled here — Renovate
// moves it across the workflows and cannot move it in this file, so a test
// naming one fails every runner bump for the wrong reason.
var pinnedRunner = regexp.MustCompile(`^ubuntu-\d+\.\d+$`)

// runsOnLine captures the runner label of one `runs-on:` line.
var runsOnLine = regexp.MustCompile(`(?m)^\s*runs-on:\s*(\S+)\s*$`)

// runnerProblems returns what is wrong with the runners the given workflows
// ask for, keyed by file name: a label that is not a pinned release, or more
// than one release across them. It also returns how many jobs it checked.
func runnerProblems(workflows map[string]string) ([]string, int) {
	var problems []string

	labels := map[string]bool{}
	checked := 0

	for name, text := range workflows {
		for _, match := range runsOnLine.FindAllStringSubmatch(text, -1) {
			label := match[1]
			checked++

			if !pinnedRunner.MatchString(label) {
				problems = append(problems, name+" runs on "+label+", not a pinned Ubuntu release")

				continue
			}

			labels[label] = true
		}
	}

	if len(labels) > 1 {
		problems = append(problems, "jobs disagree on the Ubuntu release — a runner bump stopped halfway")
	}

	return problems, checked
}

func TestRunnerProblems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		workflows map[string]string
		problems  int
		checked   int
	}{
		{"pinned", map[string]string{"a": "    runs-on: ubuntu-24.04\n"}, 0, 1},
		{"the next release", map[string]string{"a": "    runs-on: ubuntu-26.04\n", "b": "    runs-on: ubuntu-26.04\n"}, 0, 2},
		{"floating", map[string]string{"a": "    runs-on: " + FloatingRunner + "\n"}, 1, 1},
		{"half a bump", map[string]string{"a": "    runs-on: ubuntu-24.04\n", "b": "    runs-on: ubuntu-26.04\n"}, 1, 2},
		{"another OS", map[string]string{"a": "    runs-on: macos-15\n"}, 1, 1},
		{"no job", map[string]string{"a": "on: push\n"}, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			problems, checked := runnerProblems(tt.workflows)
			assert.Len(t, problems, tt.problems, problems)
			assert.Equal(t, tt.checked, checked)
		})
	}
}

// TestWorkflows_PinTheRunner keeps the runner from drifting back to a floating
// label.
//
// Every job used ubuntu-latest and every job warned that it becomes Ubuntu 26
// on 19 October 2026. Pinned, that migration is a pull request Renovate opens
// and somebody reads.
//
// A floating label reads as harmless in a diff, which is why this is a test
// rather than a comment.
func TestWorkflows_PinTheRunner(t *testing.T) {
	t.Parallel()

	paths, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, paths)

	workflows := map[string]string{}

	for _, path := range paths {
		raw, err := os.ReadFile(path)
		require.NoError(t, err, path)

		workflows[filepath.Base(path)] = string(raw)
	}

	problems, checked := runnerProblems(workflows)
	assert.Empty(t, problems)
	assert.Positive(t, checked, "no job names a runner — this test is checking nothing")
}

// setupGoAction is the composite action every Go job sets up through.
const setupGoAction = ".github/actions/setup-go/action.yml"

// goTmpdirExport is the line that moves Go's work directory for the rest of
// the job, and goTmpdirValue the assignment that must put it under
// RUNNER_TEMP, on the root disk.
var (
	goTmpdirExport = regexp.MustCompile(`GOTMPDIR=%s\\n' "\$\{(\w+)\}"\s*>>\s*"\$\{GITHUB_ENV\}"`)
	goTmpdirValue  = regexp.MustCompile(`(?m)^\s*(\w+)="\$\{RUNNER_TEMP\}/[^"]+"\s*$`)
)

// TestSetupGo_KeepsTheWorkDirectoryOffTmp pins GOTMPDIR under RUNNER_TEMP.
//
// Ubuntu 26.04 runners mount /tmp as a RAM-backed tmpfs, and Go writes its
// work directory there by default, so a cold build spends memory twice: once
// compiling and once holding the compiler's output.
func TestSetupGo_KeepsTheWorkDirectoryOffTmp(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", setupGoAction))
	require.NoError(t, err)

	var action compositeAction
	require.NoError(t, yaml.Unmarshal(raw, &action), setupGoAction)

	var exported []string

	for _, step := range action.Runs.Steps {
		export := goTmpdirExport.FindStringSubmatch(step.Run)
		if export == nil {
			continue
		}

		for _, value := range goTmpdirValue.FindAllStringSubmatch(step.Run, -1) {
			if value[1] == export[1] {
				exported = append(exported, value[1])
			}
		}
	}

	assert.Len(t, exported, 1,
		"%s must export GOTMPDIR exactly once, from a variable set under ${RUNNER_TEMP}", setupGoAction)
}
