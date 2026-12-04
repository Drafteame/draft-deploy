package prepare_test

// DEV-1015: a function that no commit touched must give the same package zip from any checkout, because the deploy keeps
// the version of a function whose code has the same CodeSha256 as the one that is live.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// zipSHA builds the function in dir the way prepare does (the build flags of prepare, the same builder, the same
// normalization) and returns the sha256 of the package zip.
func zipSHA(t *testing.T, dir string, flags bool) string {
	t.Helper()
	var sum string
	run := func() error {
		zipPath, err := build.New(dir, "", "arm64").BuildAndPackage(t.Context())
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()
		raw, err := os.ReadFile(zipPath)
		if err != nil {
			return err
		}
		norm, err := pkgstore.Normalize(raw)
		if err != nil {
			return err
		}
		h := sha256.Sum256(norm)
		sum = hex.EncodeToString(h[:])
		return nil
	}
	var err error
	if flags {
		err = prepare.WithBuildFlags(run)
	} else {
		err = run()
	}
	if err != nil {
		t.Fatalf("build %s: %v", dir, err)
	}
	return sum
}

func writeFunction(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod":  "module example.com/fn\n\ngo 1.21\n",
		"main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println(\"hello\") }\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func gitCommit(t *testing.T, dir, msg string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", msg},
	} {
		if out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Skipf("git is not usable here: %v: %s", err, out)
		}
	}
}

// The same source built in two checkouts (other path, other commit, and one of them not a git checkout at all) gives
// the same zip: -trimpath and -buildvcs=false keep the path and vcs.revision out of the binary, and Normalize fixes the
// zip entries.
func TestSameSourceGivesTheSamePackageZipInAnyCheckout(t *testing.T) {
	if testing.Short() {
		t.Skip("builds Go programs")
	}
	root := t.TempDir()
	a, b, c := filepath.Join(root, "checkout-a", "svc", "fn"), filepath.Join(root, "elsewhere", "b", "fn"), filepath.Join(root, "c")
	for _, d := range []string{a, b, c} {
		writeFunction(t, d)
	}
	gitCommit(t, a, "first commit")
	gitCommit(t, c, "another commit")
	if err := os.WriteFile(filepath.Join(c, "NOTES.md"), []byte("a commit that does not touch the function\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitCommit(t, c, "second commit")

	want := zipSHA(t, a, true)
	for name, dir := range map[string]string{"another path, not a git checkout": b, "another commit": c} {
		if got := zipSHA(t, dir, true); got != want {
			t.Fatalf("%s: zip sha256 %s, want %s", name, got, want)
		}
	}
	if got := zipSHA(t, a, true); got != want {
		t.Fatalf("the same checkout twice: %s, want %s", got, want)
	}
	// Control, informational: without the flags the checkout path ends up in the binary.
	if zipSHA(t, a, false) == zipSHA(t, b, false) {
		t.Log("without -trimpath the zips are equal on this toolchain: the flags are not what keeps them equal here")
	}
}
