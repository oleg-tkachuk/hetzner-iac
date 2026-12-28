// Package ci holds the gates that belong to the repository rather than to any
// one tool: the cross-file contracts nothing else compares, where the two
// halves are in different languages or different files and a drift between
// them is silent rather than an error.
//
// Test files only — there is no command here, and `internal/` keeps it that
// way by making the package unimportable from outside the module. It lives
// under a plain directory name and not a dotted one because the go tool
// ignores any path element beginning with "." or "_": in a `.ci/` directory
// `go test ./...` would skip every gate here, `./.ci/...` would match no
// packages at all, and the suite would stay green while checking nothing.
//
// This was tools/repo, and the first of these tests was written inside
// tools/topology, which parses cluster topologies and has nothing to do with
// .gitignore — a test in the wrong package is a test nobody looks for.
package docs

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGitignore_CoversEveryBinaryName guards a list that went stale three
// times.
//
// `go build -o bin/ ./...` is what `task build` runs, and bin/ is ignored as
// one line. But a bare `go build ./...` still drops a binary named after each
// main package into the working directory, and those names are the tools/,
// layers/ and infra/ directory names. Two tools were added without their
// names, and the cluster tier — whose binary was called `cluster` — was never
// there at all; that one was found by building into a scratch directory and
// reading what came out, not by review.
//
// The pre-commit hook is the real guarantee, because it asks git what is
// binary rather than matching a name. This keeps `git status` honest.
func TestGitignore_CoversEveryBinaryName(t *testing.T) {
	t.Parallel()

	root := repoRoot

	raw, err := os.ReadFile(filepath.Join(root, ".gitignore"))
	require.NoError(t, err)

	ignored := map[string]bool{}

	for _, line := range strings.Split(string(raw), "\n") {
		ignored[strings.TrimSpace(line)] = true
	}

	// These three hold every main package that can leave a binary here.
	// `policy` is the fourth in the module and needs no entry: its binary
	// would be named after the directory it is built from, and `go build`
	// refuses — "build output \"policy\" already exists and is a directory".
	for _, parent := range []string{"tools", "layers", "infra"} {
		entries, readErr := os.ReadDir(filepath.Join(root, parent))
		require.NoError(t, readErr, parent)

		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}

			name := entry.Name()

			// Only a main package produces a binary. internal/ci is test files
			// only and leaves nothing for git to see; requiring an ignore for
			// a directory like that was this test's own first bug.
			if !hasMainPackage(t, filepath.Join(root, parent, name)) {
				continue
			}

			// Layers are numbered, and one pattern covers all of them.
			if parent == "layers" {
				assert.True(t, ignored["/[0-9][0-9]-*"],
					".gitignore must keep the /[0-9][0-9]-* pattern for layer binaries")

				continue
			}

			assert.True(t, ignored["/"+name],
				".gitignore has no /%s, so a bare `go build ./...` leaves %s/%s's binary "+
					"untracked in the repository root", name, parent, name)
		}
	}
}

// hasMainPackage reports whether a directory holds a Go main package, which is
// the only thing `go build` turns into a binary.
func hasMainPackage(t *testing.T, dir string) bool {
	t.Helper()

	entries, err := os.ReadDir(dir)
	require.NoError(t, err, dir)

	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}

		raw, readErr := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, readErr)

		for _, line := range strings.Split(string(raw), "\n") {
			if strings.TrimSpace(line) == "package main" {
				return true
			}
		}
	}

	return false
}

// TestGitignore_KeepsClaudeCodesWorkingStateOut holds the .claude/ rule to
// what it is for: agent worktrees are whole checkouts of this repository, and
// one staged by `git add -A` would commit a second copy of the tree.
//
// Asked of git rather than read out of the file, so a pattern that is present
// and does not match — a typo, a negation after it — fails here.
func TestGitignore_KeepsClaudeCodesWorkingStateOut(t *testing.T) {
	t.Parallel()

	for _, path := range []string{
		".claude/worktrees/agent-0/go.mod",
		".claude/.cc-writes/state",
	} {
		err := exec.CommandContext(t.Context(), "git", "-C", repoRoot,
			"check-ignore", "--quiet", "--no-index", path).Run()
		assert.NoError(t, err, "%s is not ignored", path)
	}
}

// TestGitignore_KeepsThePolicyPackBinaryOut: Pulumi's Go policy runtime
// builds the pack in policy/ on every preview that loads it, and the binary
// sat untracked after every task policy:check.
func TestGitignore_KeepsThePolicyPackBinaryOut(t *testing.T) {
	t.Parallel()

	err := exec.CommandContext(t.Context(), "git", "-C", repoRoot,
		"check-ignore", "--quiet", "--no-index", "policy/policy").Run()
	assert.NoError(t, err, "policy/policy is not ignored")
}

// TestGitignore_KeepsEveryTiersTopologyOut: a stack's topology carries the
// operator's own address, and the rule named one tier's directory while a
// second tier read the same kind of file.
func TestGitignore_KeepsEveryTiersTopologyOut(t *testing.T) {
	t.Parallel()

	examples, err := filepath.Glob(filepath.Join(repoRoot, "infra", "*", "cluster.example.yaml"))
	require.NoError(t, err)
	require.NotEmpty(t, examples, "no example topology found, so this test proved nothing")

	for _, example := range examples {
		tier := filepath.Base(filepath.Dir(example))

		ignored := func(name string) error {
			return exec.CommandContext(t.Context(), "git", "-C", repoRoot,
				"check-ignore", "--quiet", "--no-index", "infra/"+tier+"/"+name).Run()
		}

		assert.NoError(t, ignored("cluster.dev.yaml"), "infra/%s/cluster.dev.yaml is not ignored", tier)
		assert.Error(t, ignored("cluster.example.yaml"), "infra/%s/cluster.example.yaml is ignored", tier)
	}
}
