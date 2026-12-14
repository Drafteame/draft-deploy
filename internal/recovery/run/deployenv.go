package run

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Environment that says who deploys, from which branch and why. It is recorded in the OP row (Actor, Branch, Trigger) so
// `status` can tell who has a service live in a stage.
const (
	// EnvDeployBranch is the branch being deployed, exported by the CI. It is explicit on purpose: a manual redeploy runs its
	// workflow from main and the branch it deploys is an input, so GITHUB_REF_NAME would name the wrong one.
	EnvDeployBranch = "DEPLOY_BRANCH"
	// EnvDeployTrigger is what started the deploy: one of the Trigger* values. Optional.
	EnvDeployTrigger = "DEPLOY_TRIGGER"

	TriggerManual  = "manual"
	TriggerMerge   = "merge"
	TriggerTag     = "tag"
	TriggerRecover = "recover"

	maxActorBytes  = 128
	maxBranchBytes = 255
)

// DeployActor is who started the deploy: GITHUB_TRIGGERING_ACTOR (who pressed the button, also on a re-run) and, without it,
// GITHUB_ACTOR.
func DeployActor(getenv func(string) string) string {
	if a := cleanLabel(getenv("GITHUB_TRIGGERING_ACTOR"), maxActorBytes); a != "" {
		return a
	}
	return cleanLabel(getenv("GITHUB_ACTOR"), maxActorBytes)
}

// DeployBranch is the branch being deployed (DEPLOY_BRANCH), "" when the CI did not export it.
func DeployBranch(getenv func(string) string) string {
	return cleanLabel(getenv(EnvDeployBranch), maxBranchBytes)
}

// DeployTrigger is DEPLOY_TRIGGER when it is manual, merge, tag or recover, else "": a value the ledger does not know is not
// recorded, and a deploy never fails for it.
func DeployTrigger(getenv func(string) string) string {
	switch t := strings.ToLower(strings.TrimSpace(getenv(EnvDeployTrigger))); t {
	case TriggerManual, TriggerMerge, TriggerTag, TriggerRecover:
		return t
	}
	return ""
}

// cleanLabel trims v, refuses it (returns "") when it has a control character or is not UTF-8, and cuts it to max bytes on a
// rune boundary. The ledger keeps one plain line.
func cleanLabel(v string, max int) string {
	v = strings.TrimSpace(v)
	if v == "" || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return ""
	}
	for len(v) > max {
		_, size := utf8.DecodeLastRuneInString(v)
		v = v[:len(v)-size]
	}
	return v
}
