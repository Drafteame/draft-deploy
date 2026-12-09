// Package outcometest is the golden-file helper of the tests that run a command and compare the outcome.json it wrote.
package outcometest

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
)

var update = flag.Bool("update-outcome", false, "rewrite the golden outcome.json files")

// Golden compares got with testdata/<name>.golden.json of the package under test; with -update-outcome it rewrites the file.
func Golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name+".golden.json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run the test with -update-outcome to create it)", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("outcome.json differs from %s (-update-outcome rewrites it)\n--- got\n%s\n--- want\n%s", path, got, want)
	}
}

// CIEnv is the environment of a run in GitHub Actions, for the links of the outcome.
var CIEnv = map[string]string{
	"GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "Drafteame/api", "GITHUB_RUN_ID": "4822", "GITHUB_RUN_ATTEMPT": "1",
	"GITHUB_ACTIONS": "true", "DD_SITE": "",
}

// Setenv sets the environment of a run (ci true: in GitHub Actions; false: a laptop, where GITHUB_RUN_ID is some other run) and the
// outcome file in a temporary directory, and returns the path of that file.
func Setenv(t *testing.T, ci bool) string {
	t.Helper()
	for k, v := range CIEnv {
		t.Setenv(k, v)
	}
	if !ci {
		t.Setenv("GITHUB_ACTIONS", "")
	}
	t.Setenv("DRAFT_DEPLOY_RESULT_FILE", "")
	path := filepath.Join(t.TempDir(), "outcome.json")
	t.Setenv("DRAFT_DEPLOY_OUTCOME_FILE", path)
	return path
}

// Read returns the outcome file with each of the given volatile values (operation ids made of random bytes) replaced by its name.
func Read(t *testing.T, path string, volatile map[string]string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the command wrote no outcome file: %v", err)
	}
	for v, name := range volatile {
		b = bytes.ReplaceAll(b, []byte(v), []byte(name))
	}
	return b
}
