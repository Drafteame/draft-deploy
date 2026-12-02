package model_test

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// lambdaSHA is the base64 CodeSha256 Lambda reports for a ZIP whose hex digest is hexSHA.
const (
	lambdaSHA = "VlPoljA0bGPELQKC365lLIWxvZzA5gAUqiKnDpFPqxs="
	otherSHA  = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
)

func hexOf(t *testing.T, b64 string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || len(raw) != sha256.Size {
		t.Fatalf("bad fixture %q", b64)
	}
	return hex.EncodeToString(raw)
}

func TestSameCodeSHA256(t *testing.T) {
	t.Parallel()
	h := hexOf(t, lambdaSHA)
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"hex vs base64 of the same bytes", h, lambdaSHA, true},
		{"base64 vs hex of the same bytes", lambdaSHA, h, true},
		{"hex vs hex", h, h, true},
		{"base64 vs base64", lambdaSHA, lambdaSHA, true},
		{"upper-case hex of the same bytes", "5653E8963034" + h[12:], lambdaSHA, true},
		{"different bytes, hex vs base64", hexOf(t, otherSHA), lambdaSHA, false},
		{"different bytes, base64 vs base64", otherSHA, lambdaSHA, false},
		{"empty vs empty", "", "", false},
		{"empty vs value", "", lambdaSHA, false},
		{"malformed vs the same malformed", "not-a-sha", "not-a-sha", true},
		{"malformed vs base64", "not-a-sha", lambdaSHA, false},
		{"two different malformed values", "not-a-sha", "also-not-a-sha", false},
		{"hex longer than a digest, other case", "AB" + h, "ab" + h, false},
		{"truncated hex vs base64", h[:62], lambdaSHA, false},
		{"base64 of 31 bytes vs hex", base64.StdEncoding.EncodeToString(make([]byte, 31)), h, false},
		{"fake toy hash vs hex", "s3:b/k@v", h, false},
	} {
		if got := model.SameCodeSHA256(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: SameCodeSHA256(%q, %q) = %v, want %v", tc.name, tc.a, tc.b, got, tc.want)
		}
	}
}
