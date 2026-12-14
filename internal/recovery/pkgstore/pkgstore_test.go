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

// The explicit ruleName of an event is part of the function config, so naming a
// different rule is a different package.
func TestComputeHashChangesWithAnEventRuleName(t *testing.T) {
	t.Parallel()
	hash := func(rule string) string {
		ev := map[string]any{"name": "1", "rate": "rate(1 hour)"}
		if rule != "" {
			ev["ruleName"] = rule
		}
		m := manifest()
		m.Functions["a"] = model.ManifestFunction{Name: "s-dev-a", ZipSHA256: "aa", Config: map[string]model.ManifestField{
			"events": {Action: model.FieldSet, Value: []any{map[string]any{"schedule": ev}}}}}
		h, err := pkgstore.ComputeHash(m)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	built, a, b := hash(""), hash("s-dev-a-rule-1"), hash("s-dev-a-rule-2")
	if built == a || a == b || built == b || hash("s-dev-a-rule-1") != a {
		t.Fatalf("the hash does not follow ruleName: %s %s %s", built, a, b)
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
	// One worker: the retry policy of a write is what this pins, not how many writes are in flight.
	st := pkgstore.New(f, "b").WithWorkers(1).WithSleep(func(_ context.Context, d time.Duration) error {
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
	if _, err := pkgstore.New(f, "b").WithWorkers(1).Upload(t.Context(), m, zips); err == nil || f.Puts() != 1 {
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

func TestComputeHashGoldenWithoutNewFields(t *testing.T) {
	t.Parallel()
	// Pinned value: a manifest without architectures/vpc fields must keep
	// hashing exactly as before they existed.
	h, err := pkgstore.ComputeHash(manifest())
	if err != nil {
		t.Fatal(err)
	}
	const want = "990ccb55b8d2879ee28ec17caa86b7869cf3a61f0e2f56babf7626922e375912"
	if h != want {
		t.Fatalf("hash = %s", h)
	}
}

func TestComputeHashChangesWithArchitectureAndVPC(t *testing.T) {
	t.Parallel()
	base, _ := pkgstore.ComputeHash(manifest())
	with := func(field string, v any) string {
		m := manifest()
		fn := m.Functions["a"]
		fn.Config = map[string]model.ManifestField{field: {Action: model.FieldSet, Value: v}}
		m.Functions["a"] = fn
		h, _ := pkgstore.ComputeHash(m)
		return h
	}
	arm, x86 := with("architectures", []string{"arm64"}), with("architectures", []string{"x86_64"})
	vpc1, vpc2 := with("vpcSubnetIds", []string{"s1"}), with("vpcSubnetIds", []string{"s2"})
	seen := map[string]bool{base: true}
	for _, h := range []string{arm, x86, vpc1, vpc2} {
		if seen[h] {
			t.Fatal("hash must change with architecture or VPC")
		}
		seen[h] = true
	}
}

func TestCheckFunctionKey(t *testing.T) {
	t.Parallel()
	for _, k := range []string{"api", "my-fn_1.v2", "A9"} {
		if err := pkgstore.CheckFunctionKey(k); err != nil {
			t.Errorf("%q rejected: %v", k, err)
		}
	}
	for _, k := range []string{"", "a/b", "../x", ".hidden", "a b", "a\nb", "-x", "ñ"} {
		if err := pkgstore.CheckFunctionKey(k); !errors.Is(err, pkgstore.ErrBadFunctionKey) {
			t.Errorf("%q accepted: %v", k, err)
		}
	}
}

func TestUploadRejectsBadKeysBeforeAnyPut(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	m, zips := uploadable()
	m.Functions["a/b"] = model.ManifestFunction{Name: "x", ZipKey: pkgstore.Prefix("s", "dev", "h") + "/a/b.zip"}
	zips["a/b"] = []byte("x")
	if _, err := pkgstore.New(f, "b").Upload(t.Context(), m, zips); !errors.Is(err, pkgstore.ErrBadFunctionKey) {
		t.Fatalf("err = %v", err)
	}
	if f.Puts() != 0 {
		t.Fatalf("puts = %d", f.Puts())
	}
}

func TestUploadRejectsZipKeyOutsidePrefix(t *testing.T) {
	t.Parallel()
	f := s3fake.New()
	m, zips := uploadable()
	fn := m.Functions["a"]
	fn.ZipKey = "elsewhere/a.zip"
	m.Functions["a"] = fn
	if _, err := pkgstore.New(f, "b").Upload(t.Context(), m, zips); err == nil || f.Puts() != 0 {
		t.Fatalf("err=%v puts=%d", err, f.Puts())
	}
}

func TestComputeHashCoversSkippedOnlyWhenSet(t *testing.T) {
	t.Parallel()
	base, _ := pkgstore.ComputeHash(manifest())
	m := manifest()
	m.Skipped = []string{"x", "y"}
	withSkipped, _ := pkgstore.ComputeHash(m)
	m.Skipped = []string{"y", "x"}
	reordered, _ := pkgstore.ComputeHash(m)
	if withSkipped == base || withSkipped != reordered {
		t.Fatalf("base %q skipped %q reordered %q", base, withSkipped, reordered)
	}
	m.Skipped = nil
	if again, _ := pkgstore.ComputeHash(m); again != base {
		t.Fatal("an empty list must not move the hash")
	}
}
