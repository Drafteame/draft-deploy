package run

import (
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestDeployActor(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"triggering actor wins", map[string]string{"GITHUB_TRIGGERING_ACTOR": "rerunner", "GITHUB_ACTOR": "octocat"}, "rerunner"},
		{"falls back to GITHUB_ACTOR", map[string]string{"GITHUB_ACTOR": "octocat"}, "octocat"},
		{"blank triggering actor falls back", map[string]string{"GITHUB_TRIGGERING_ACTOR": "  ", "GITHUB_ACTOR": "octocat"}, "octocat"},
		{"trimmed", map[string]string{"GITHUB_ACTOR": " octocat \n"}, "octocat"},
		{"control characters are refused", map[string]string{"GITHUB_TRIGGERING_ACTOR": "a\tb", "GITHUB_ACTOR": "octocat"}, "octocat"},
		{"nothing set", nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DeployActor(envOf(tt.env)); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// The branch is only DEPLOY_BRANCH: a manual redeploy runs its workflow from main, so GITHUB_REF_NAME and GITHUB_HEAD_REF name
// the wrong branch.
func TestDeployBranchIsOnlyDeployBranch(t *testing.T) {
	other := map[string]string{"GITHUB_REF_NAME": "main", "GITHUB_HEAD_REF": "pr-head"}
	if got := DeployBranch(envOf(other)); got != "" {
		t.Fatalf("branch from another variable: %q", got)
	}
	other["DEPLOY_BRANCH"] = "  feat/live-owner \n"
	if got := DeployBranch(envOf(other)); got != "feat/live-owner" {
		t.Fatalf("got %q", got)
	}
}

func TestDeployTrigger(t *testing.T) {
	for in, want := range map[string]string{
		"manual": "manual", "merge": "merge", "tag": "tag", "recover": "recover",
		" Merge \n": "merge", "": "", "cron": "", "deploy": "",
	} {
		if got := DeployTrigger(envOf(map[string]string{"DEPLOY_TRIGGER": in})); got != want {
			t.Errorf("DEPLOY_TRIGGER=%q: got %q, want %q", in, got, want)
		}
	}
}

func TestCleanLabelBoundsTheLength(t *testing.T) {
	long := strings.Repeat("é", 300) // 2 bytes each
	got := DeployBranch(envOf(map[string]string{"DEPLOY_BRANCH": long}))
	if len(got) > maxBranchBytes || len(got) < maxBranchBytes-1 {
		t.Fatalf("len = %d, want about %d", len(got), maxBranchBytes)
	}
	if strings.ContainsRune(got, '�') {
		t.Fatal("cut in the middle of a rune")
	}
}
