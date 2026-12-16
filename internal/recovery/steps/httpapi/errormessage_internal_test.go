package httpapi

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/aws/smithy-go"
)

func TestErrorMessageIsOneBoundedValidLine(t *testing.T) {
	t.Parallel()
	long := errorMessage(&smithy.GenericAPIError{Code: "X", Message: strings.Repeat("é", 400)})
	if len(long) > maxErrorMessage+len("...") || !utf8.ValidString(long) || !strings.HasSuffix(long, "...") {
		t.Fatalf("message not bounded or not valid UTF-8: %d bytes", len(long))
	}
	if got := errorMessage(&smithy.GenericAPIError{Code: "X", Message: "a\n  b\tc"}); got != "a b c" {
		t.Fatalf("message = %q", got)
	}
	if got := errorMessage(&smithy.GenericAPIError{Code: "X", Message: "domain api.example.com has arn:aws:iam::1:role/x (see /a/b) mail a@b"}); got != "domain <redacted> has <redacted> (see <redacted> mail <redacted>" {
		t.Fatalf("message = %q", got)
	}
	if got := errorMessage(errors.New("plain")); got != "" {
		t.Fatalf("a non-AWS error has no message, got %q", got)
	}
}
