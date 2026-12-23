package ci

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRenovate_NonMajorUpdatesShareOnePullRequest holds the rule that groups
// every minor and patch update. Renovate applies rules in order and the last
// groupName wins, so a rule added after this one silently splits its updates
// back out; so does a branch prefix, because updates share a pull request only
// when they share a branch name.
func TestRenovate_NonMajorUpdatesShareOnePullRequest(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "renovate.json"))
	require.NoError(t, err)

	var config struct {
		PackageRules []map[string]any `json:"packageRules"`
	}
	require.NoError(t, json.Unmarshal(raw, &config))
	require.NotEmpty(t, config.PackageRules)

	last := config.PackageRules[len(config.PackageRules)-1]

	assert.Equal(t, "all non-major dependencies", last["groupName"],
		"the non-major group must be the last rule, or a later one overrides it")
	assert.ElementsMatch(t, []any{"minor", "patch"}, last["matchUpdateTypes"])
	assert.Equal(t, []any{"*"}, last["matchPackageNames"])

	prefix, set := last["additionalBranchPrefix"]
	assert.True(t, set, "additionalBranchPrefix is not cleared, so the charts get a branch of their own")
	assert.Empty(t, prefix)

	for key := range last {
		if key != "matchUpdateTypes" && key != "matchPackageNames" {
			assert.NotRegexp(t, "^match", key, "another matcher narrows the group")
		}
	}
}
