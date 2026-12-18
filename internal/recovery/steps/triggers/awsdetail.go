package triggers

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/smithy-go"
)

// maxDetail is the longest AWS message AWSDetail returns, in characters.
const maxDetail = 300

// detailOps are the EventBridge calls whose AWS message AWSDetail may return. Their inputs
// are rule names, target ids and ARNs: nothing secret. Every other call keeps the rule of
// docs/recovery/CONTRACTS.md: an AWS error carries its operation and code, not its text.
var detailOps = map[string]bool{
	"PutRule": true, "PutTargets": true, "RemoveTargets": true,
	"DescribeRule": true, "ListTargetsByRule": true, "DeleteRule": true,
}

// quotedValue matches the input echo of an AWS validation message: Value '<input>' at ...
var quotedValue = regexp.MustCompile(`(?i)value '[^']*'`)

// AWSDetail is " [aws <code>: <message>]" for an EventBridge step that failed, and "" for
// anything else. It is for the log line of a failed deploy ONLY: the message never goes to the
// step error, the ledger or telemetry (TestStepSpanTelemetry). The input AWS echoes in
// Value '...' is replaced, and the message is cut to maxDetail characters.
func AWSDetail(err error) string {
	var se *safeError
	if !errors.As(err, &se) || !detailOps[se.op] {
		return ""
	}
	var api smithy.APIError
	if !errors.As(se.err, &api) {
		return ""
	}
	msg := strings.TrimSpace(quotedValue.ReplaceAllString(api.ErrorMessage(), "Value '<redacted>'"))
	if msg == "" {
		return ""
	}
	if r := []rune(msg); len(r) > maxDetail {
		msg = string(r[:maxDetail]) + "..."
	}
	return fmt.Sprintf(" [aws %s: %s]", api.ErrorCode(), msg)
}
