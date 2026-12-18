package triggers

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
)

func apiErr(msg string) error {
	return &smithy.GenericAPIError{Code: "ValidationException", Message: msg}
}

func TestAWSDetailEventBridgeOps(t *testing.T) {
	err := fmt.Errorf("engine: step 23 FAILED: %w", safe("PutTargets", apiErr("Parameter Arn is not valid")))
	if got, want := AWSDetail(err), " [aws ValidationException: Parameter Arn is not valid]"; got != want {
		t.Fatalf("AWSDetail = %q, want %q", got, want)
	}
}

func TestAWSDetailRedactsQuotedValue(t *testing.T) {
	err := safe("PutRule", apiErr("1 validation error detected: Value 'sk-secret-123' at 'name' failed to satisfy constraint"))
	got := AWSDetail(err)
	if strings.Contains(got, "sk-secret-123") || !strings.Contains(got, "Value '<redacted>' at 'name'") {
		t.Fatalf("AWSDetail = %q", got)
	}
}

func TestAWSDetailOutsideAllowlistIsEmpty(t *testing.T) {
	for _, op := range []string{"UpdateEventSourceMapping", "AddPermission", "GetPolicy", "ListTags", "CreateEventSourceMapping"} {
		err := safe(op, apiErr("Value 'DD_API_KEY=abc123' at 'environment.variables' failed"))
		if got := AWSDetail(err); got != "" {
			t.Errorf("%s: AWSDetail = %q, want empty", op, got)
		}
	}
}

func TestAWSDetailNotAnAWSError(t *testing.T) {
	if got := AWSDetail(safe("PutTargets", fmt.Errorf("boom"))); got != "" {
		t.Fatalf("AWSDetail = %q", got)
	}
	if got := AWSDetail(fmt.Errorf("plain")); got != "" {
		t.Fatalf("AWSDetail = %q", got)
	}
}

func TestAWSDetailCutsByRunes(t *testing.T) {
	err := safe("PutTargets", apiErr(strings.Repeat("é", 400)))
	got := AWSDetail(err)
	if !strings.Contains(got, strings.Repeat("é", maxDetail)+"...") || strings.Contains(got, strings.Repeat("é", maxDetail+1)) {
		t.Fatalf("not cut at %d runes: len %d", maxDetail, len([]rune(got)))
	}
}
