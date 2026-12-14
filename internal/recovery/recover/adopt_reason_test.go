package recover

import (
	"errors"
	"strings"
	"testing"
)

// Rule: the adopt reason is one plain line. Line breaks, control characters and
// format characters (bidi, zero-width, BOM) are rejected ANYWHERE in it; accents,
// emoji, CJK and normal spaces are accepted; the 512-byte cap is on the trimmed text.
func TestValidateAdoptReason(t *testing.T) {
	t.Parallel()
	bad := map[string]string{
		"newline inside":        "x\nINJECT",
		"newline at the end":    "x\n",
		"newline at the start":  "\nx",
		"carriage return":       "a\rb",
		"crlf":                  "a\r\nb",
		"line separator":        "line1 line2",
		"paragraph separator":   "line1 line2",
		"next line U+0085":      "a\u0085b",
		"bidi override":         "a‮b",
		"bidi embedding":        "a‪b",
		"bidi isolate":          "a⁦b",
		"bidi isolate pop":      "a⁩b",
		"zero width space":      "a​b",
		"zero width joiner":     "a‍b",
		"word joiner":           "a⁠b",
		"BOM inside":            "a\ufeffb",
		"BOM at the end":        "ab\ufeff",
		"NUL":                   "a\x00b",
		"tab inside":            "a\tb",
		"tab at the end":        "ab\t",
		"escape":                "a\x1b[31mb",
		"DEL":                   "a\x7fb",
		"invalid UTF-8 inside":  "a\xffb",
		"invalid UTF-8 at end":  "reason \xc3",
		"lone continuation":     "ok\x80",
		"hostile after trimmed": "ok " + strings.Repeat("a", 100) + "‮",
		"empty":                 "",
		"spaces only":           "   ",
		"too long":              strings.Repeat("a", MaxAdoptReasonBytes+1),
	}
	for name, in := range bad {
		if err := ValidateAdoptReason(in); !errors.Is(err, ErrAdoptInput) {
			t.Errorf("%s: %q accepted or wrong error: %v", name, in, err)
		}
	}
	good := map[string]string{
		"plain":            "alias moved by hand, adopting v42",
		"accents":          "versión base borrada",
		"emoji":            "🚑 hotfix",
		"cjk":              "本番緊急",
		"padded":           "  padded reason  ",
		"exactly 512":      strings.Repeat("a", MaxAdoptReasonBytes),
		"512 plus padding": "  " + strings.Repeat("a", MaxAdoptReasonBytes) + "  ",
	}
	for name, in := range good {
		if err := ValidateAdoptReason(in); err != nil {
			t.Errorf("%s: %q rejected: %v", name, in, err)
		}
	}
}

// Rule: Adopt and AdoptDrift (validateAdopt) use the same validation, so a
// hostile reason never reaches the audit trail through the library entry points.
func TestValidateAdoptUsesReasonValidation(t *testing.T) {
	t.Parallel()
	for _, reason := range []string{"x\nINJECT", "x\n", "a\u202eb"} {
		in := AdoptInput{Reason: reason, Actor: "octocat", PK: "pk", Service: "s", Stage: "d", Alias: "live"}
		if err := validateAdopt(AdoptDeps{}, in, false); !errors.Is(err, ErrAdoptInput) || strings.Contains(err.Error(), "store, baseline") {
			t.Fatalf("%q: got %v", reason, err)
		}
	}
}
