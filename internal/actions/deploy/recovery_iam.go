package deploy

import (
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// iamRemovalReason validates the flags of `deploy --allow-iam-removal --reason "..."`
// (SPEC L5) and returns the trimmed reason. The flag needs a reason, and the reason is
// the one --adopt-drift uses, so the two cannot be combined: one reason would answer two
// different questions. The reason is held to the same rule as an adopt reason (one plain
// line, bounded) because it is written to the CI log.
func iamRemovalReason(opts Options) (string, error) {
	if opts.AdoptDrift {
		return "", fmt.Errorf("--allow-iam-removal cannot be combined with --adopt-drift: they share --reason and each is a deploy of its own")
	}
	reason := strings.TrimSpace(opts.AdoptReason)
	if reason == "" {
		return "", fmt.Errorf("--allow-iam-removal needs --reason: permissions are not removed without saying why")
	}
	if err := recover.ValidateAdoptReason(opts.AdoptReason); err != nil {
		return "", fmt.Errorf("--allow-iam-removal: %w", err)
	}
	return reason, nil
}

// iamRemovalLogLine is the CI log line of a deploy with --allow-iam-removal. The actor is the one that is stored in the OP
// (a hash or a role), so the log and the OP name the same one and the login is never written.
func iamRemovalLogLine(actor telemetry.Actor, reason string) string {
	return fmt.Sprintf("--allow-iam-removal: this deploy may only remove IAM permissions; actor=%s reason=%q", actor, reason)
}
