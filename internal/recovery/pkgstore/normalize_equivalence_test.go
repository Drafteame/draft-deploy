package pkgstore_test

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// Normalize no longer inflates and deflates an entry: it copies the deflate stream and rewrites the header. The
// package hash covers the bytes of every ZIP, so the output has to be the one the old implementation gave. These tests
// pin that with the old code itself and with a golden produced by it at c7570a6.

var oldMTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// oldNormalize is pkgstore.Normalize as it was at c7570a6, verbatim: every entry is inflated and deflated again.
func oldNormalize(src []byte) ([]byte, error) {
	r, err := zip.NewReader(bytes.NewReader(src), int64(len(src)))
	if err != nil {
		return nil, fmt.Errorf("reading zip: %w", err)
	}
	files := slices.Clone(r.File)
	slices.SortFunc(files, func(a, b *zip.File) int {
		switch {
		case a.Name < b.Name:
			return -1
		case a.Name > b.Name:
			return 1
		}
		return 0
	})

	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, f := range files {
		if !f.Mode().IsRegular() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, fmt.Errorf("opening %s: %w", f.Name, err)
		}
		h := &zip.FileHeader{Name: f.Name, Method: zip.Deflate, Modified: oldMTime}
		h.SetMode(0o755)
		fw, err := w.CreateHeader(h)
		if err == nil {
			_, err = io.Copy(fw, rc)
		}
		_ = rc.Close()
		if err != nil {
			return nil, fmt.Errorf("writing %s: %w", f.Name, err)
		}
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("finalizing zip: %w", err)
	}
	return buf.Bytes(), nil
}

// buildZip is what build.createZip writes: the binary as "bootstrap", deflate with the default level, mode 0755 and the
// mtime of the file.
func buildZip(t *testing.T, bin []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	h := &zip.FileHeader{Name: "bootstrap", Method: zip.Deflate, Modified: time.Now()}
	h.SetMode(0o755)
	fw, err := zw.CreateHeader(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(bin); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// packageHash is the hash of a one-function package whose ZIP is zipBytes.
func packageHash(t *testing.T, zipBytes []byte) string {
	t.Helper()
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
		Functions: map[string]model.ManifestFunction{"f": {Name: "svc-dev-f", ZipSHA256: pkgstore.SHA256Hex(zipBytes)}}}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Real Go binaries: the one of this test and the go command, if there is one.
func TestNormalizeMatchesTheOldImplementationOnRealBinaries(t *testing.T) {
	t.Parallel()
	paths := []string{}
	if exe, err := os.Executable(); err == nil {
		paths = append(paths, exe)
	}
	if goBin, err := exec.LookPath("go"); err == nil {
		paths = append(paths, goBin)
	}
	if len(paths) == 0 {
		t.Skip("no binary to zip")
	}
	for _, p := range paths {
		bin, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		src := buildZip(t, bin)
		got, err := pkgstore.Normalize(src)
		if err != nil {
			t.Fatal(err)
		}
		want, err := oldNormalize(src)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%s: Normalize gives %d bytes, the old implementation %d: the package hash would change", p, len(got), len(want))
		}
		if packageHash(t, got) != packageHash(t, want) {
			t.Fatalf("%s: the package hash differs", p)
		}
		t.Logf("%s: %d bytes of binary, %d of ZIP, identical to the old implementation", p, len(bin), len(got))
	}
}

// goldenPayload is a deterministic stand-in for a Go binary: runs of repeated text and runs of noise.
func goldenPayload() []byte {
	r := rand.New(rand.NewPCG(1, 2))
	var b bytes.Buffer
	for b.Len() < 3_000_000 {
		if r.IntN(3) == 0 {
			for range r.IntN(4000) {
				b.WriteByte(byte(r.IntN(256)))
			}
		} else {
			b.Write(bytes.Repeat([]byte("runtime.main.func1 \x00\x01 github.com/x/y "), r.IntN(200)+1))
		}
	}
	return b.Bytes()
}

// goldenGoMinor is the Go release line that generated the golden below. compress/flate does not promise the same bytes across
// releases: Go 1.26.4 (the one of devenv) gives 642627 bytes instead of 645489, while 1.27.0 and 1.27.3 (the one of the CI
// devshell, backend-ci `ci-deploy`) give the golden. Under another line the test skips instead of failing, so the suite does
// not go red for whoever works with a different toolchain; the CI runs it.
const goldenGoMinor = "go1.27"

// The golden was produced by pkgstore.Normalize at c7570a6 (inflate and deflate) with Go 1.27.0, over the ZIP that
// buildZip writes for goldenPayload. The ZIPs that `prepare` writes, and so every package hash, come from the Go version that
// built the draft-deploy binary.
//
// If it fails under Go 1.27.x, compress/flate changed its output inside the line and every package hash changes with it:
// check that it is on purpose, then regenerate wantLen and wantSHA with that Go version. When the CI moves to another Go line
// (check `go version` in the ci-deploy devshell of backend-ci), regenerate the golden with it and change goldenGoMinor. To run
// the test under devenv: GOTOOLCHAIN=go1.27.3 go test ./internal/recovery/pkgstore -run TestNormalizeGolden.
func TestNormalizeGolden(t *testing.T) {
	t.Parallel()
	if v := runtime.Version(); !strings.HasPrefix(v, goldenGoMinor+".") && v != goldenGoMinor {
		t.Skipf("the golden was generated with %s and compress/flate writes other bytes under %s: run with GOTOOLCHAIN=go1.27.3 to check it", goldenGoMinor, v)
	}
	const (
		wantLen = 645489
		wantSHA = "2d8c91c81fff44308988d186d035ba7117cc16aef2adb9f506ac37eadfa7a6bf"
	)
	got, err := pkgstore.Normalize(buildZip(t, goldenPayload()))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != wantLen || pkgstore.SHA256Hex(got) != wantSHA {
		t.Fatalf("Normalize gives %d bytes, sha256 %s; the golden of c7570a6 is %d bytes, %s", len(got), pkgstore.SHA256Hex(got), wantLen, wantSHA)
	}
}
