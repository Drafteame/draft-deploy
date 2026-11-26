package recover

import "github.com/Drafteame/draft-deploy/internal/recovery/model"

// Description is what `status`, Slack and the job summary show for a block
// reason (SPEC #campos: "Slack and status turn it into a plain-words reason and
// the suggested command").
type Description struct {
	Reason model.BlockReason
	// Words says what happened, in a sentence.
	Words string
	// Command is the command to run first.
	Command string
	// Alternatives are the other ways out, in order; `adopt` always needs a reason.
	Alternatives []string
}

// The SPEC fixes only: ARTIFACT_UNAVAILABLE -> rollback, DRIFT -> adopt,
// AWS_ERROR and AWS_RESULT_UNKNOWN -> resume or rollback, UNSUPPORTED_CHANGE ->
// cancel. Every other command, and every alternative list, is the author's
// decision, not fixed by the SPEC (CHECK_FAILED -> rollback, CODE_STORAGE_QUOTA ->
// resume, LEASE_LOST, INCOMPATIBLE_EXECUTOR, MANUAL_INTERVENTION, and the
// alternatives of all of them). TestDescribeCommandsTable pins them.
var descriptions = []Description{
	{model.BlockDrift, "Someone changed the Lambda outside this flow, and nothing explains the difference. Nothing of this deploy was applied.",
		"draft-deploy adopt", []string{"draft-deploy cancel"}},
	{model.BlockUnsupportedChange, "The package asks for a change this version cannot make. It was refused before touching AWS.",
		"draft-deploy cancel", nil},
	{model.BlockAWSResultUnknown, "An AWS call may or may not have been applied, and it could not be checked.",
		"draft-deploy resume", []string{"draft-deploy rollback"}},
	{model.BlockAWSError, "AWS rejected a call, or the retries ran out.",
		"draft-deploy resume", []string{"draft-deploy rollback"}},
	{model.BlockCheckFailed, "The test of the new version or the error check failed.",
		"draft-deploy rollback", []string{"draft-deploy resume"}},
	{model.BlockLeaseLost, "The process lost the reservation of the service while it was working.",
		"draft-deploy resume", []string{"draft-deploy rollback"}},
	{model.BlockArtifactUnavailable, "A ZIP, a version or a reference is missing, or its hash does not match.",
		"draft-deploy rollback", []string{"draft-deploy adopt"}},
	{model.BlockIncompatibleExecutor, "This draft-deploy version cannot read the stored format. Use a newer version.",
		"draft-deploy resume", []string{"draft-deploy rollback"}},
	{model.BlockCodeStorageQuota, "Lambda code storage in the region is over 90%. Free space first.",
		"draft-deploy resume", []string{"draft-deploy rollback"}},
	{model.BlockManualIntervention, "An operator stopped the deploy.",
		"draft-deploy resume", []string{"draft-deploy rollback", "draft-deploy adopt"}},
}

// Describe returns the words and the suggested command for a block reason, and
// false for a reason it does not know (an empty one included).
func Describe(r model.BlockReason) (Description, bool) {
	for _, d := range descriptions {
		if d.Reason == r {
			d.Alternatives = append([]string(nil), d.Alternatives...)
			return d, true
		}
	}
	return Description{}, false
}

// DescribedReasons lists every reason Describe knows, in SPEC order.
func DescribedReasons() []model.BlockReason {
	out := make([]model.BlockReason, len(descriptions))
	for i, d := range descriptions {
		out[i] = d.Reason
	}
	return out
}

func validReason(r model.BlockReason) bool {
	_, ok := Describe(r)
	return ok
}
