package pkgstore_test

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore/s3fake"
)

func mkzip(t *testing.T, mtime time.Time, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, n := range names {
		fw, err := w.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Store, Modified: mtime})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte(n))
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestNormalizeIgnoresOrderAndMTime(t *testing.T) {
	t.Parallel()
	a, err := pkgstore.Normalize(mkzip(t, time.Unix(1_600_000_000, 0), "b", "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := pkgstore.Normalize(mkzip(t, time.Unix(1_700_000_000, 0), "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("normalized zips differ")
	}
	r, _ := zip.NewReader(bytes.NewReader(a), int64(len(a)))
	if r.File[0].Name != "a" || r.File[0].Mode().Perm() != 0o755 {
		t.Fatalf("entry %q mode %v", r.File[0].Name, r.File[0].Mode())
	}
	rc, _ := r.File[0].Open()
	if d, _ := io.ReadAll(rc); string(d) != "a" {
		t.Fatalf("content %q", d)
	}
}

func manifest() model.Manifest {
	return model.Manifest{Version: 1, Service: "s", Stage: "dev", Account: "1", Region: "r",
		Functions: map[string]model.ManifestFunction{
			"b": {Name: "s-dev-b", ZipSHA256: "bb", Config: map[string]model.ManifestField{"x": {Action: model.FieldSet, Value: 1}}},
			"a": {Name: "s-dev-a", ZipSHA256: "aa"},
		}}
}

func TestComputeHashIgnoresReleaseIDAndZipKey(t *testing.T) {
	t.Parallel()
	m1 := manifest()
	m2 := manifest()
	m2.ReleaseID = "other"
	fn := m2.Functions["a"]
	fn.ZipKey = "elsewhere"
	m2.Functions["a"] = fn
	h1, _ := pkgstore.ComputeHash(m1)
	h2, _ := pkgstore.ComputeHash(m2)
	if h1 != h2 || len(h1) != 64 {
		t.Fatalf("%q %q", h1, h2)
	}
	m2.Functions["b"] = model.ManifestFunction{Name: "s-dev-b", ZipSHA256: "changed"}
	if h3, _ := pkgstore.ComputeHash(m2); h3 == h1 {
		t.Fatal("zip sha must change the hash")
	}
}

func TestUploadRejectsMissingZip(t *testing.T) {
	t.Parallel()
	m := manifest()
	if _, err := pkgstore.New(s3fake.New(), "b").Upload(t.Context(), m, nil); err == nil {
		t.Fatal("expected error")
	}
}
