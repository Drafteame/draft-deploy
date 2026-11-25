package prepare_test

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore/s3fake"
)

func intp(v int) *int { return &v }

func testService() *config.ServiceConfig {
	return &config.ServiceConfig{
		Name: "svc", Stage: "dev", Region: "us-east-1", Alias: "live",
		Runtime: "provided.al2023", Architecture: "arm64", Timeout: 10, MemorySize: 128,
		Role:        "arn:aws:iam::123456789012:role/r",
		Environment: map[string]string{"STAGE": "dev", "KEY": "ssm:/svc/key"},
		Functions: map[string]config.FunctionConfig{
			"worker": {Timeout: intp(30)},
			"api":    {},
		},
	}
}

// builder fakes the compiler. Each call returns a zip with the same content
// but a different mtime, extra entry order and compression, like two real
// builds on different machines.
func builder(content map[string]string) (prepare.BuildFunc, *atomic.Int64) {
	calls := new(atomic.Int64)
	return func(_ context.Context, _, _, _ string) ([]byte, error) {
		c := calls.Add(1)
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		// Entry order and mtime differ per call; permissions too.
		names := []string{"bootstrap", "extra.txt"}
		if c%2 == 0 {
			names = []string{"extra.txt", "bootstrap"}
		}
		for _, n := range names {
			h := &zip.FileHeader{Name: n, Method: zip.Deflate, Modified: time.Unix(1_700_000_000+c*977, 0)}
			h.SetMode(os.FileMode(0o600 + c%2*0o100))
			fw, err := w.CreateHeader(h)
			if err != nil {
				return nil, err
			}
			if _, err := fw.Write([]byte(content["bootstrap"] + n)); err != nil {
				return nil, err
			}
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}, calls
}

func run(t *testing.T, s3c *s3fake.S3, build prepare.BuildFunc) *prepare.Result {
	t.Helper()
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "bkt", Stage: "dev", ReleaseID: "r1"}, prepare.Deps{
		Service:  testService(),
		Account:  "123456789012",
		Region:   "us-east-1",
		S3:       s3c,
		Build:    build,
		SourceOf: func(_, key string) (string, error) { return "/src/" + key, nil },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

func TestPrepareIsDeterministic(t *testing.T) {
	t.Parallel()
	build, _ := builder(map[string]string{"bootstrap": "binary-v1"})

	a := run(t, s3fake.New(), build)
	b := run(t, s3fake.New(), build)

	if a.Manifest.Hash == "" || a.Manifest.Hash != b.Manifest.Hash {
		t.Fatalf("hashes differ: %q vs %q", a.Manifest.Hash, b.Manifest.Hash)
	}
	for k, fa := range a.Manifest.Functions {
		if fb := b.Manifest.Functions[k]; fa.ZipSHA256 != fb.ZipSHA256 {
			t.Fatalf("%s zip sha differs: %s vs %s", k, fa.ZipSHA256, fb.ZipSHA256)
		}
	}
}

func TestPrepareHashChangesWithCode(t *testing.T) {
	t.Parallel()
	b1, _ := builder(map[string]string{"bootstrap": "binary-v1"})
	b2, _ := builder(map[string]string{"bootstrap": "binary-v2"})
	if run(t, s3fake.New(), b1).Manifest.Hash == run(t, s3fake.New(), b2).Manifest.Hash {
		t.Fatal("different code must give a different hash")
	}
}

func TestPrepareUploadsZipsAndManifestIdempotently(t *testing.T) {
	t.Parallel()
	build, _ := builder(map[string]string{"bootstrap": "binary-v1"})
	s3c := s3fake.New()

	first := run(t, s3c, build)
	n := s3c.Len()
	if n != 3 { // 2 zips + manifest
		t.Fatalf("objects = %d, want 3", n)
	}
	second := run(t, s3c, build)
	if s3c.Len() != n || first.ManifestKey != second.ManifestKey {
		t.Fatalf("second run must be a no-op: objects %d, keys %q %q", s3c.Len(), first.ManifestKey, second.ManifestKey)
	}
	want := "packages/svc/dev/" + first.Manifest.Hash + "/manifest.json"
	if first.ManifestKey != want {
		t.Fatalf("manifest key = %q, want %q", first.ManifestKey, want)
	}
}
