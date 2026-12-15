// Command stackstatus reports every tier's and every layer's Pulumi stack for
// one environment: the last operation and whether it succeeded, when and how
// long it ran, what it changed, how many resources the stack holds, which
// commit it was applied from — and the things a single `pulumi stack` never
// says, because they are about two stacks at once: whether every consumer
// references this environment's cluster, and whether the contract they were
// applied against is the one the cluster publishes.
//
//	stackstatus --stack dev infra/cluster-k8s infra/backup layers/10-node-platform …
//
// The projects are arguments, in the order to print them, so the layer order
// stays the one Taskfile.yaml's LAYERS holds rather than a second copy here.
//
// Everything is read through the Pulumi Automation API. The rendering and the
// judgements live in internal/pkg/stackstatus, which stays Pulumi-free.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pulumi/pulumi/sdk/v3/go/auto"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/opthistory"
	"github.com/pulumi/pulumi/sdk/v3/go/auto/optlist"
	"github.com/pulumi/pulumi/sdk/v3/go/common/apitype"
	"github.com/pulumi/pulumi/sdk/v3/go/common/resource"
	pulumiworkspace "github.com/pulumi/pulumi/sdk/v3/go/common/workspace"

	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterref"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/clusterspec"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/layer"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/pulumilogin"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/report"
	"github.com/oleg-tkachuk/hetzner-iac/internal/pkg/stackstatus"
)

// Keys Pulumi records in an update's environment.
const (
	envGitHead     = "git.head"
	envGitHeadName = "git.headName"
	envGitDirty    = "git.dirty"
)

// branchRefPrefix is what Pulumi's git.headName carries before a branch name.
const branchRefPrefix = "refs/heads/"

// History paging: the first page, one entry — the last operation only.
const (
	historyPageSize = 1
	firstPage       = 1
)

// statusTimeout bounds the whole report. Each project is five CLI calls
// against the backend, and they run concurrently.
const statusTimeout = 3 * time.Minute

var (
	errNoStack    = errors.New("--stack is required")
	errNoProjects = errors.New("name at least one project directory")
)

func main() {
	stack := flag.String("stack", "", "the environment whose stacks to report, e.g. dev")

	flag.Parse()

	if err := run(*stack, flag.Args(), liveDeps()); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// projectWorkspace is the part of a Pulumi workspace this report reads.
type projectWorkspace interface {
	ProjectSettings(ctx context.Context) (*pulumiworkspace.Project, error)
	WhoAmIDetails(ctx context.Context) (auto.WhoAmIResult, error)
	PulumiVersion() string
	ListStacks(ctx context.Context, opts ...optlist.Option) ([]auto.StackSummary, error)
	ExportStack(ctx context.Context, stack string) (apitype.UntypedDeployment, error)
	GetConfig(ctx context.Context, stack, key string) (auto.ConfigValue, error)
	SelectStack(ctx context.Context, stack string) error
	// Select is auto.SelectStack: the stack a history is read through.
	Select(ctx context.Context, stack string) (stackHistory, error)
}

// stackHistory is the part of a selected stack lastUpdate reads.
type stackHistory interface {
	History(ctx context.Context, pageSize, page int, opts ...opthistory.Option) ([]auto.UpdateSummary, error)
}

// workspaceOpener opens the Pulumi workspace of one project directory.
type workspaceOpener func(ctx context.Context, dir string) (projectWorkspace, error)

// liveWorkspace is a local workspace with the SDK's stack selection beside it.
type liveWorkspace struct{ auto.Workspace }

func (w liveWorkspace) Select(ctx context.Context, stack string) (stackHistory, error) {
	selected, err := auto.SelectStack(ctx, stack, w.Workspace)
	if err != nil {
		return nil, err
	}

	return &selected, nil
}

// openWorkspace is the workspaceOpener for the backend this machine is logged
// in to.
func openWorkspace(ctx context.Context, dir string) (projectWorkspace, error) {
	workspace, err := auto.NewLocalWorkspace(ctx, auto.WorkDir(dir))
	if err != nil {
		return nil, err
	}

	return liveWorkspace{workspace}, nil
}

// deps are what run reads from outside the process, so a test can stand in
// for each one.
type deps struct {
	requireLogin func(dirs []string) error
	open         workspaceOpener
	head         func(ctx context.Context) stackstatus.Commit
	now          func() time.Time
	out          io.Writer
	paint        report.Painter
}

// liveDeps are the real backend, git and terminal.
func liveDeps() deps {
	return deps{
		requireLogin: pulumilogin.Require,
		open:         openWorkspace,
		head:         gitHead,
		now:          time.Now,
		out:          os.Stdout,
		paint:        report.PainterFor(os.Stdout),
	}
}

func run(stack string, dirs []string, d deps) error {
	switch {
	case stack == "":
		return errNoStack
	case len(dirs) == 0:
		return errNoProjects
	}

	if err := d.requireLogin(dirs); err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), statusTimeout)
	defer cancel()

	header, err := readHeader(ctx, d, stack, dirs[0])
	if err != nil {
		return err
	}

	// Each project is read concurrently; the channels keep the argument order.
	pending := make([]chan reading, 0, len(dirs))

	for _, dir := range dirs {
		result := make(chan reading, 1)
		pending = append(pending, result)

		go func() { result <- readProject(ctx, d.open, dir, stack) }()
	}

	projects := make([]stackstatus.Project, 0, len(dirs))

	for _, result := range pending {
		read := <-result
		if read.project.IsCluster {
			header.Cluster = clusterOf(read, stack)
		}

		projects = append(projects, read.project)
	}

	return stackstatus.Render(d.out, header, projects, d.now(), d.paint)
}

func readHeader(ctx context.Context, d deps, stack, anyProject string) (stackstatus.Header, error) {
	header := stackstatus.Header{
		Stack:        stack,
		Head:         d.head(ctx),
		WantContract: clusterref.ContractVersion,
	}

	// Backend and CLI version are the same for every project, since each
	// declares the same backend; any workspace answers them.
	workspace, err := d.open(ctx, anyProject)
	if err != nil {
		return header, fmt.Errorf("open %s as a pulumi workspace: %w", anyProject, err)
	}

	who, err := workspace.WhoAmIDetails(ctx)
	if err != nil {
		return header, fmt.Errorf("ask the backend who this is: %w", err)
	}

	header.Backend, header.User = who.URL, who.User
	header.PulumiVersion = workspace.PulumiVersion()

	return header, nil
}

// gitHead is the working tree's commit. git has no Go library of its own, so
// this asks the CLI for single values, never for columns to parse.
func gitHead(ctx context.Context) stackstatus.Commit {
	git := func(args ...string) string {
		// #nosec G204 -- args are literals from this function, and
		// CommandContext takes an argument vector: there is no shell.
		out, err := exec.CommandContext(ctx, "git", args...).Output()
		if err != nil {
			return ""
		}

		return strings.TrimSpace(string(out))
	}

	return stackstatus.Commit{
		SHA:    git("rev-parse", "HEAD"),
		Branch: git("branch", "--show-current"),
		Dirty:  git("status", "--porcelain", "--untracked-files=no") != "",
	}
}

// reading is one project as read: the row, and what only the cluster tier's
// row is needed for — its outputs, its Pulumi project name and its console page.
type reading struct {
	project     stackstatus.Project
	outputs     map[string]any
	projectName string
	console     string
}

func readProject(ctx context.Context, open workspaceOpener, dir, stack string) reading {
	read := reading{project: stackstatus.Project{
		Name:      filepath.Base(dir),
		Dir:       dir,
		IsCluster: filepath.Clean(dir) == clusterspec.ClusterDir,
	}}

	workspace, err := open(ctx, dir)
	if err != nil {
		read.project.Err = err

		return read
	}

	if settings, settingsErr := workspace.ProjectSettings(ctx); settingsErr == nil {
		read.projectName = settings.Name.String()
	}

	summaries, err := workspace.ListStacks(ctx)
	if err != nil {
		read.project.Err = err

		return read
	}

	summary, current := findStack(summaries, stack)
	if summary == nil {
		return read
	}

	read.project.HasStack = true
	read.project.InProgress = summary.UpdateInProgress
	read.project.Resources = summary.ResourceCount
	read.console = summary.URL

	if stateErr := readState(ctx, workspace, summary.Name, &read); stateErr != nil {
		read.project.Err = stateErr

		return read
	}

	if !read.project.IsCluster {
		// A key that is declared with an empty default reads as empty; a
		// failure to read it says the same thing a row can act on — it is
		// not set to anything this report can check.
		if value, refErr := workspace.GetConfig(ctx, summary.Name, layer.ClusterStackRefKey); refErr == nil {
			read.project.ClusterRef = value.Value
		}
	}

	read.project.Last, err = lastUpdate(ctx, workspace, summary.Name, current)
	if err != nil {
		read.project.Err = err
	}

	return read
}

// findStack picks the environment's stack out of a listing, and names the
// stack the workspace currently has selected. A Pulumi Cloud listing names a
// stack outside the default organisation `<org>/<stack>`.
func findStack(summaries []auto.StackSummary, stack string) (*auto.StackSummary, string) {
	var found *auto.StackSummary

	current := ""

	for i := range summaries {
		name := summaries[i].Name
		if stackstatus.SameStack(name, stack) {
			found = &summaries[i]
		}

		if summaries[i].Current {
			current = name
		}
	}

	return found, current
}

// readState reads the checkpoint: what did not finish cleanly, and the
// outputs. ExportStack always passes --show-secrets, so secrets arrive
// decrypted, inside Pulumi's secret envelope; the readers below skip any
// value that is not a bare string, and this report prints none.
func readState(ctx context.Context, workspace projectWorkspace, stack string, read *reading) error {
	untyped, err := workspace.ExportStack(ctx, stack)
	if err != nil {
		return fmt.Errorf("export %s: %w", stack, err)
	}

	deployment, err := decodeDeployment(untyped)
	if err != nil {
		return err
	}

	read.project.State = stateOf(deployment)
	read.outputs = rootOutputs(deployment)
	read.project.Contract = intOutput(read.outputs, clusterref.OutputContractVersion)

	return nil
}

// decodeDeployment reads an exported checkpoint into the SDK's own type.
//
// The SDK's decoder, stack.DeserializeUntypedDeployment, lives in the engine
// module (github.com/pulumi/pulumi/pkg/v3) with the whole engine behind it;
// this reads the same apitype the decoder does, and refuses a schema version
// it was not written for rather than misreading one.
//
// Schema v4 is v3's document plus a list of the features the stack uses, and
// the engine writes it as soon as one is: infra/cluster-k8s went to v4 the first
// time it applied with ReplaceWith, and from then on this report could not
// read the cluster at all. So v4 is read like v3 once every feature it names
// is one readableFeatures has been checked against.
func decodeDeployment(untyped apitype.UntypedDeployment) (apitype.DeploymentV3, error) {
	var deployment apitype.DeploymentV3

	switch untyped.Version {
	case apitype.DeploymentSchemaVersionCurrent:
	case apitype.DeploymentSchemaVersionLatest:
		if unknown := unreadableFeatures(untyped.Features); len(unknown) > 0 {
			return deployment, fmt.Errorf("checkpoint uses %s, which this report has not been checked against",
				strings.Join(unknown, ", "))
		}
	default:
		return deployment, fmt.Errorf("checkpoint schema v%d, and this reads v%d and v%d",
			untyped.Version, apitype.DeploymentSchemaVersionCurrent, apitype.DeploymentSchemaVersionLatest)
	}

	if err := json.Unmarshal(untyped.Deployment, &deployment); err != nil {
		return deployment, fmt.Errorf("decode checkpoint: %w", err)
	}

	return deployment, nil
}

// readableFeatures are the v4 checkpoint features this report reads safely,
// in the engine's spelling (pkg/resource/stack/deployment.go). Each adds
// fields or resources beside the ones read here — pending operations, the
// per-resource flags, the root stack's outputs — without changing them.
//
// A feature missing from this list stops the report for that stack, which is
// the point: the engine adds one when the document changes, and a reader that
// guessed would print a wrong count with nothing saying so.
var readableFeatures = map[string]bool{
	"refreshBeforeUpdate": true,
	"views":               true,
	"hooks":               true,
	"taint":               true,
	"replaceWith":         true,
	"snippets-prototype":  true,
	// Outputs may hold byte strings; the readers skip every value that is not
	// a bare string already.
	"extensionParameterization": true,
	"byteString":                true,
}

// unreadableFeatures is every feature in a checkpoint readableFeatures does
// not name.
func unreadableFeatures(features []string) []string {
	var unknown []string

	for _, feature := range features {
		if !readableFeatures[feature] {
			unknown = append(unknown, feature)
		}
	}

	return unknown
}

// stateOf counts what the checkpoint says did not finish cleanly.
func stateOf(deployment apitype.DeploymentV3) stackstatus.State {
	state := stackstatus.State{PendingOperations: len(deployment.PendingOperations)}

	for _, operation := range deployment.PendingOperations {
		if operation.Type == apitype.OperationTypeCreating {
			state.PendingCreates = append(state.PendingCreates, string(operation.Resource.URN))
		}
	}

	for _, res := range deployment.Resources {
		if res.Delete {
			state.PendingDeletion++
		}

		if res.PendingReplacement {
			state.PendingReplacement++
		}

		if res.Taint {
			state.Tainted++
		}

		if len(res.InitErrors) > 0 {
			state.InitErrors++
		}
	}

	return state
}

// rootOutputs are the stack's exported outputs, as the root resource holds
// them. A secret is an envelope map, which the readers below treat as absent.
func rootOutputs(deployment apitype.DeploymentV3) map[string]any {
	for _, res := range deployment.Resources {
		if res.Type == resource.RootStackType && res.Parent == "" {
			return res.Outputs
		}
	}

	return nil
}

// intOutput reads a numeric output; JSON numbers arrive as float64.
func intOutput(outputs map[string]any, key string) *int {
	value, ok := outputs[key].(float64)
	if !ok {
		return nil
	}

	n := int(value)

	return &n
}

// stringOutput reads a plain string output, and nothing for a secret.
func stringOutput(outputs map[string]any, key string) string {
	value, _ := outputs[key].(string)

	return value
}

// clusterOf is the header's account of the cluster, from its tier's row.
func clusterOf(read reading, stack string) stackstatus.Cluster {
	cluster := stackstatus.Cluster{
		Name:     stringOutput(read.outputs, clusterref.OutputClusterName),
		Location: stringOutput(read.outputs, clusterref.OutputLocation),
		Endpoint: stringOutput(read.outputs, clusterref.OutputEndpoint),
		Contract: read.project.Contract,
		Console:  read.console,
	}

	if read.projectName != "" {
		cluster.Stack = read.projectName + "/" + stack
	}

	return cluster
}

// lastUpdate reads the stack's last operation.
//
// History is the one read that needs a Stack rather than a workspace, and the
// SDK builds one only by selecting it — `pulumi stack select`, which rewrites
// the operator's own selection for this directory. So the selection found
// before is put back after. With nothing selected before there is nothing to
// put back, and the CLI has no way to unselect.
func lastUpdate(ctx context.Context, workspace projectWorkspace, stack, previous string) (*stackstatus.Update, error) {
	selected, err := workspace.Select(ctx, stack)
	if err != nil {
		return nil, fmt.Errorf("select %s: %w", stack, err)
	}

	history, err := selected.History(ctx, historyPageSize, firstPage, opthistory.ShowSecrets(false))

	if previous != "" && previous != stack {
		if restoreErr := workspace.SelectStack(ctx, previous); restoreErr != nil && err == nil {
			err = fmt.Errorf("reselect %s: %w", previous, restoreErr)
		}
	}

	if err != nil {
		return nil, fmt.Errorf("history of %s: %w", stack, err)
	}

	if len(history) == 0 {
		return nil, nil //nolint:nilnil // a stack that was created and never run has no last update
	}

	return toUpdate(history[0]), nil
}

// toUpdate maps the Automation API's summary onto the report's type.
func toUpdate(summary auto.UpdateSummary) *stackstatus.Update {
	update := &stackstatus.Update{
		Number: summary.Version,
		Kind:   summary.Kind,
		Result: result(apitype.UpdateResult(summary.Result)),
		Start:  parseTime(summary.StartTime),
		Commit: stackstatus.Commit{
			SHA:    summary.Environment[envGitHead],
			Branch: strings.TrimPrefix(summary.Environment[envGitHeadName], branchRefPrefix),
			Dirty:  summary.Environment[envGitDirty] == strconv.FormatBool(true),
		},
	}

	if summary.EndTime != nil {
		update.End = parseTime(*summary.EndTime)
	}

	if summary.ResourceChanges != nil {
		update.Changes = *summary.ResourceChanges
	}

	return update
}

func result(pulumiResult apitype.UpdateResult) stackstatus.Result {
	switch pulumiResult {
	case apitype.SucceededResult:
		return stackstatus.ResultSucceeded
	case apitype.FailedResult:
		return stackstatus.ResultFailed
	case apitype.InProgressResult:
		return stackstatus.ResultInProgress
	case apitype.NotStartedResult:
		return stackstatus.ResultNotStarted
	default:
		return stackstatus.Result(pulumiResult)
	}
}

// parseTime reads Pulumi's RFC 3339 timestamps; an unreadable one is zero.
func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}

	return t
}
