package recover

import (
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// statusReason is what `status` says for one model.BlockReason: the reason in
// words and the command that moves the service forward. R1 refines the texts;
// the table is the only place that knows them.
type statusReason struct {
	// Message is the reason in plain words.
	Message string
	// Verb is the draft-deploy command that unblocks the service.
	Verb string
}

var statusReasons = map[model.BlockReason]statusReason{
	model.BlockDrift: {
		Message: "AWS no longer matches what was recorded (drift): someone changed the functions outside draft-deploy",
		Verb:    "adopt",
	},
	model.BlockUnsupportedChange: {
		Message: "the package asks for a change that draft-deploy cannot apply safely",
		Verb:    "rollback",
	},
	model.BlockAWSResultUnknown: {
		Message: "an AWS call was sent but its result is unknown; what was applied has to be checked",
		Verb:    "resume",
	},
	model.BlockAWSError: {
		Message: "AWS rejected a call or failed; nothing is known to be half applied but the deploy stopped",
		Verb:    "resume",
	},
	model.BlockCheckFailed: {
		Message: "a validation of the new version failed (health check or stage validation)",
		Verb:    "rollback",
	},
	model.BlockLeaseLost: {
		Message: "the process lost its reservation of the service (another process took over or it expired)",
		Verb:    "takeover",
	},
	model.BlockArtifactUnavailable: {
		Message: "the package of the deploy cannot be read from S3 any more",
		Verb:    "resume",
	},
	model.BlockIncompatibleExecutor: {
		Message: "the deploy was started by a draft-deploy version that this one cannot continue",
		Verb:    "resume",
	},
	model.BlockCodeStorageQuota: {
		Message: "the Lambda code storage quota of the account is full",
		Verb:    "resume",
	},
	model.BlockManualIntervention: {
		Message: "an operator has to look at this deploy before it can continue",
		Verb:    "adopt",
	},
}

// statusReasonText returns the message of a block reason. An unknown or empty
// reason (a newer enum value, or an op that vanished) gets a generic text.
func statusReasonText(r model.BlockReason) string {
	if info, ok := statusReasons[r]; ok {
		return info.Message
	}
	if r == "" {
		return "the service is blocked but no reason is recorded"
	}
	return fmt.Sprintf("the service is blocked for a reason this version does not know (%s)", string(r))
}

// statusSuggestedCommand returns the command to run for a block reason. An
// unknown reason points at `status` itself, which never changes anything.
func statusSuggestedCommand(r model.BlockReason, service, stage string) string {
	verb := "status"
	if info, ok := statusReasons[r]; ok {
		verb = info.Verb
	}
	cmd := fmt.Sprintf("draft-deploy %s --service-name %s --stage %s", verb, service, stage)
	if verb == "adopt" {
		cmd += ` --reason "<why>"`
	}
	return cmd
}
