//go:build regression

package regression

import (
	"os"
	"strings"
	"testing"
)

// TestGoldenIsFromMain keeps the provenance honest: the golden directory names
// the origin/main SHA it was captured from and covers every scenario.
func TestGoldenIsFromMain(t *testing.T) {
	sha, err := os.ReadFile("testdata/golden/MAIN_SHA")
	if err != nil {
		t.Fatalf("testdata/golden/MAIN_SHA: %v", err)
	}
	if s := strings.TrimSpace(string(sha)); len(s) != 40 {
		t.Fatalf("MAIN_SHA must be a full 40-char SHA, got %q", s)
	}
	for _, sc := range scenarios {
		if _, err := os.Stat(goldenPath(sc.name)); err != nil {
			t.Errorf("scenario %q has no golden: %v", sc.name, err)
		}
	}
	entries, _ := os.ReadDir("testdata/golden")
	for _, e := range entries {
		if e.Name() == "MAIN_SHA" {
			continue
		}
		found := false
		for _, sc := range scenarios {
			if e.Name() == sc.name+".json" {
				found = true
			}
		}
		if !found {
			t.Errorf("stray golden file %s with no scenario", e.Name())
		}
	}
}
