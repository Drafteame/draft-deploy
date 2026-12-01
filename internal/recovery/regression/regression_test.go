//go:build regression

package regression

import "testing"

// TestNoFlagsDeployMatchesMain: a deploy that does not use --state-table,
// --package-bucket or --request-id makes exactly the same ordered sequence of AWS
// calls, and returns the same result, as origin/main (golden in testdata/golden).
//
// This file must stay free of imports from internal/recovery: regen-golden.sh
// copies it, with the harness, into a worktree of origin/main where that tree
// does not exist.
func TestNoFlagsDeployMatchesMain(t *testing.T) {
	checkScenarios(t)
}
