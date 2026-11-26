package pkgstore_test

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/aws/smithy-go"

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

func TestComputeHashNewlineInNameDoesNotCollide(t *testing.T) {
	t.Parallel()
	a := model.Manifest{Version: 1, Service: "s", Functions: map[string]model.ManifestFunction{
		"f": {Name: "x\ny", ZipSHA256: "z"}}}
	b := model.Manifest{Version: 1, Service: "s", Functions: map[string]model.ManifestFunction{
		"f": {Name: "x", ZipSHA256: "y\nz"}}}
	ha, _ := pkgstore.ComputeHash(a)
	hb, _ := pkgstore.ComputeHash(b)
	if ha == hb {
		t.Fatal("hash collision across field boundary")
	}
}

func TestNormalizeDropsDirsSymlinksAndComment(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	_, _ = w.Create("dir/")
	lh := &zip.FileHeader{Name: "link", Method: zip.Store}
	lh.SetMode(os.ModeSymlink | 0o777)
	lw, _ := w.CreateHeader(lh)
	_, _ = lw.Write([]byte("target"))
	fw, _ := w.Create("bootstrap")
	_, _ = fw.Write([]byte("bin"))
	_ = w.SetComment("machine-specific")
	_ = w.Close()

	out, err := pkgstore.Normalize(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	r, _ := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	if len(r.File) != 1 || r.File[0].Name != "bootstrap" || r.Comment != "" {
		t.Fatalf("files=%d comment=%q", len(r.File), r.Comment)
	}
	if !r.File[0].Modified.Equal(time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("mtime = %v", r.File[0].Modified)
	}
}

func TestNormalizeRejectsGarbage(t *testing.T) {
	t.Parallel()
	if _, err := pkgstore.Normalize([]byte("nope")); err == nil {
		t.Fatal("expected error")
	}
}

func uploadable() (model.Manifest, map[string][]byte) {
	m := manifest()
	m.Hash = "h"
	for k, f := range m.Functions {
		f.ZipKey = pkgstore.ZipKey("s", "dev", "h", k)
		m.Functions[k] = f
	}
	return m, map[string][]byte{"a": []byte("A"), "b": []byte("B")}
}

func TestUploadRetriesConflictThenTreats412AsExisting(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	f.FailPut = func(call int, _ string) error {
		switch call {
		case 1:
			return &smithy.GenericAPIError{Code: "ConditionalRequestConflict"}
		case 2:
			return &smithy.GenericAPIError{Code: "PreconditionFailed"}
		}
		return nil
	}
	var waits []time.Duration
	st := pkgstore.New(f, "b").WithSleep(func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	})
	m, zips := uploadable()
	if _, err := st.Upload(t.Context(), m, zips); err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 {
		t.Fatalf("waits = %v", waits)
	}
}

func TestUploadGivesUpAfterThreeConflicts(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	f.FailPut = func(int, string) error { return &smithy.GenericAPIError{Code: "ConditionalRequestConflict"} }
	var waits []time.Duration
	st := pkgstore.New(f, "b").WithSleep(func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	})
	m, zips := uploadable()
	if _, err := st.Upload(t.Context(), m, zips); err == nil {
		t.Fatal("expected error")
	}
	if f.Puts() != 3 || len(waits) != 2 || waits[1] != 2*waits[0] {
		t.Fatalf("puts=%d waits=%v", f.Puts(), waits)
	}
}

func TestUploadOtherS3ErrorIsNotRetried(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	f.FailPut = func(int, string) error { return &smithy.GenericAPIError{Code: "AccessDenied"} }
	m, zips := uploadable()
	if _, err := pkgstore.New(f, "b").Upload(t.Context(), m, zips); err == nil || f.Puts() != 1 {
		t.Fatalf("err=%v puts=%d", err, f.Puts())
	}
}

func TestUploadStopsOnCancelledContextDuringRetry(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	f.FailPut = func(int, string) error { return &smithy.GenericAPIError{Code: "ConditionalRequestConflict"} }
	ctx, cancel := context.WithCancel(t.Context())
	st := pkgstore.New(f, "b").WithSleep(func(ctx context.Context, _ time.Duration) error {
		cancel()
		return ctx.Err()
	})
	m, zips := uploadable()
	if _, err := st.Upload(ctx, m, zips); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestUploadManifestMissingIfLastPutFails(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	f.FailPut = func(_ int, key string) error {
		if key == pkgstore.ManifestKey("s", "dev", "h") {
			return &smithy.GenericAPIError{Code: "InternalError"}
		}
		return nil
	}
	m, zips := uploadable()
	if _, err := pkgstore.New(f, "b").Upload(t.Context(), m, zips); err == nil {
		t.Fatal("expected error")
	}
	if _, ok := f.Object(pkgstore.ManifestKey("s", "dev", "h")); ok || f.Len() != 2 {
		t.Fatalf("objects=%d", f.Len())
	}
}
