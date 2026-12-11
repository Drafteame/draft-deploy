package pkgstore_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// gated counts how many calls are in flight at once and keeps the order of the writes.
type gated struct {
	*vfake
	cur, max atomic.Int32
	mu       sync.Mutex
	puts     []string
	failKey  string
}

func (g *gated) enter() {
	n := g.cur.Add(1)
	for m := g.max.Load(); n > m && !g.max.CompareAndSwap(m, n); m = g.max.Load() {
	}
	time.Sleep(10 * time.Millisecond) // long enough for the other workers to get in
}

func (g *gated) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	g.enter()
	defer g.cur.Add(-1)
	if g.failKey != "" && strings.HasSuffix(*in.Key, g.failKey) {
		return nil, &smithy.GenericAPIError{Code: "AccessDenied"}
	}
	g.mu.Lock()
	g.puts = append(g.puts, *in.Key)
	g.mu.Unlock()
	return g.vfake.PutObject(ctx, in, o...)
}

func (g *gated) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	g.enter()
	defer g.cur.Add(-1)
	return g.vfake.GetObject(ctx, in, o...)
}

func manyFunctions(n int) (model.Manifest, map[string][]byte) {
	m := model.Manifest{Version: model.ManifestVersion, Service: "svc", Stage: "dev", Account: "1", Region: "r",
		Functions: map[string]model.ManifestFunction{}}
	zips := map[string][]byte{}
	for i := range n {
		k := fmt.Sprintf("f%02d", i)
		zips[k] = []byte("zip-" + k)
		m.Functions[k] = model.ManifestFunction{Name: "svc-dev-" + k, ZipSHA256: pkgstore.SHA256Hex(zips[k])}
	}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		panic(err)
	}
	m.Hash = h
	for k, fn := range m.Functions {
		fn.ZipKey = pkgstore.ZipKey(m.Service, m.Stage, h, k)
		m.Functions[k] = fn
	}
	return m, zips
}

// Upload and Verify move several ZIPs at once, never more than the workers, and the manifest still goes last.
func TestUploadAndVerifyUseTheWorkersAndNoMore(t *testing.T) {
	t.Parallel()
	g := &gated{vfake: newVFake()}
	st := pkgstore.New(g, "b").WithWorkers(4)
	m, zips := manyFunctions(24)
	if _, err := st.Upload(t.Context(), m, zips); err != nil {
		t.Fatal(err)
	}
	if got := g.max.Load(); got < 2 || got > 4 {
		t.Fatalf("Upload had %d calls in flight, want 2 to 4", got)
	}
	if n := len(g.puts); n != 25 || !strings.HasSuffix(g.puts[n-1], pkgstore.ManifestFile) {
		t.Fatalf("%d writes, last %q: the manifest must be the last of 25", n, g.puts[n-1])
	}
	g.max.Store(0)
	v, err := st.Verify(t.Context(), m.Service, m.Stage, m.Account, m.Region, m.Hash)
	if err != nil {
		t.Fatal(err)
	}
	if got := g.max.Load(); got < 2 || got > 4 {
		t.Fatalf("Verify had %d calls in flight, want 2 to 4", got)
	}
	if len(v.Zips) != 24 {
		t.Fatalf("%d zips verified, want 24", len(v.Zips))
	}
}

// One worker is the old loop: one call at a time.
func TestOneWorkerMovesOneZipAtATime(t *testing.T) {
	t.Parallel()
	g := &gated{vfake: newVFake()}
	st := pkgstore.New(g, "b").WithWorkers(1)
	m, zips := manyFunctions(6)
	if _, err := st.Upload(t.Context(), m, zips); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Verify(t.Context(), m.Service, m.Stage, m.Account, m.Region, m.Hash); err != nil {
		t.Fatal(err)
	}
	if got := g.max.Load(); got != 1 {
		t.Fatalf("%d calls in flight with one worker", got)
	}
}

// A failed write stops the upload and the manifest is not written: a package without manifest is not complete.
func TestUploadParallelStopsOnAnError(t *testing.T) {
	t.Parallel()
	g := &gated{vfake: newVFake(), failKey: "f03.zip"}
	m, zips := manyFunctions(24)
	_, err := pkgstore.New(g, "b").WithWorkers(4).Upload(t.Context(), m, zips)
	if err == nil || !strings.Contains(err.Error(), "uploading zip of f03") {
		t.Fatalf("err = %v", err)
	}
	if _, ok := g.vfake.objs[pkgstore.ManifestKey(m.Service, m.Stage, m.Hash)]; ok {
		t.Fatal("the manifest was written after a failed zip")
	}
	if len(g.puts) >= 24 {
		t.Fatalf("%d writes went out after the failure, the rest must be skipped", len(g.puts))
	}
}

// Verify in parallel still rejects a ZIP that is not what the manifest says.
func TestVerifyParallelCatchesATamperedZip(t *testing.T) {
	t.Parallel()
	g := &gated{vfake: newVFake()}
	st := pkgstore.New(g, "b").WithWorkers(4)
	m, zips := manyFunctions(24)
	if _, err := st.Upload(t.Context(), m, zips); err != nil {
		t.Fatal(err)
	}
	g.vfake.put(m.Functions["f17"].ZipKey, []byte("tampered"))
	_, err := st.Verify(t.Context(), m.Service, m.Stage, m.Account, m.Region, m.Hash)
	if !errors.Is(err, pkgstore.ErrZipTampered) {
		t.Fatalf("err = %v, want ErrZipTampered", err)
	}
}
