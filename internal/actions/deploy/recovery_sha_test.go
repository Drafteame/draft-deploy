package deploy

import (
	"context"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// testGitSHA is a valid GITHUB_SHA (40 lowercase hex characters).
const testGitSHA = "0123456789abcdef0123456789abcdef01234567"

// contract-14: GITHUB_SHA is REQUIRED in the recoverable mode. Missing or not a
// commit SHA (40 lowercase hex, or 64 for a SHA-256 repository), the deploy is
// refused BEFORE anything is reserved, adopted, prepared, or any client built.
func TestRecoveryRefusesAMissingOrInvalidGithubSHA(t *testing.T) {
	for name, sha := range map[string]string{
		"missing":          "",
		"blank":            "   ",
		"short":            testGitSHA[:39],
		"too long":         testGitSHA + "0",
		"uppercase":        strings.ToUpper(testGitSHA),
		"non hex":          "g123456789abcdef0123456789abcdef01234567",
		"branch name":      "refs/heads/main",
		"between 40 to 64": testGitSHA + strings.Repeat("a", 10),
	} {
		t.Run(name, func(t *testing.T) {
			for _, adopt := range []bool{false, true} {
				c := &adoptCalls{}
				env := map[string]string{"GITHUB_SHA": sha}
				opts := Options{}
				if adopt {
					opts = Options{AdoptDrift: true, AdoptReason: "x"}
				}
				err := execAdopt(adoptHook(c, adoptEnv(env), nil), opts)
				if err == nil || !strings.Contains(err.Error(), "GITHUB_SHA") {
					t.Fatalf("adopt=%v err=%v, want a GITHUB_SHA refusal", adopt, err)
				}
				if len(c.order) != 0 || c.factory != 0 {
					t.Fatalf("adopt=%v: calls %v, factories %d: something ran before the refusal", adopt, c.order, c.factory)
				}
			}
		})
	}
}

// A valid 40 or 64 character SHA reaches run.Input.ReleaseSHA untouched.
func TestRecoveryPassesTheGithubSHAToTheRun(t *testing.T) {
	sha256Hex := strings.Repeat("ab", 32)
	for _, sha := range []string{testGitSHA, sha256Hex} {
		c := &adoptCalls{}
		h := adoptHook(c, adoptEnv(map[string]string{"GITHUB_SHA": sha}), nil)
		var got run.Input
		deploy := h.Deploy
		h.Deploy = func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error) {
			got = in
			return deploy(ctx, d, in)
		}
		if err := execAdopt(h, Options{}); err != nil {
			t.Fatal(err)
		}
		if got.ReleaseSHA != sha {
			t.Fatalf("ReleaseSHA = %q, want %q", got.ReleaseSHA, sha)
		}
	}
}

// The operation records the commit CHECKED OUT for the deploy (DEPLOY_COMMIT), not the one the workflow was launched from
// (GITHUB_SHA, the head of the branch when a run deploys an explicit version). The ordering rule compares against it.
func TestRecoveryRecordsTheCheckedOutCommitNotTheLaunchedOne(t *testing.T) {
	deployed := strings.Repeat("ab", 20)
	for _, tc := range []struct {
		name, deployCommit, want string
		refused                  bool
	}{
		{"the checkout wins over GITHUB_SHA", deployed, deployed, false},
		{"no checkout commit exported: GITHUB_SHA", "", testGitSHA, false},
		{"a malformed one is refused, not replaced by GITHUB_SHA", "main", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &adoptCalls{}
			h := adoptHook(c, adoptEnv(map[string]string{"GITHUB_SHA": testGitSHA, "DEPLOY_COMMIT": tc.deployCommit}), nil)
			var got run.Input
			deploy := h.Deploy
			h.Deploy = func(ctx context.Context, d run.Deps, in run.Input) (run.Report, error) {
				got = in
				return deploy(ctx, d, in)
			}
			err := execAdopt(h, Options{})
			if tc.refused {
				if err == nil {
					t.Fatal("a malformed DEPLOY_COMMIT was accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.ReleaseSHA != tc.want || got.ReleaseID != tc.want {
				t.Fatalf("ReleaseSHA %q ReleaseID %q, want %q", got.ReleaseSHA, got.ReleaseID, tc.want)
			}
		})
	}
}
