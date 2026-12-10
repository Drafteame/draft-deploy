package pkgstore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// slowS3 changes how the objects of vfake are served.
type slowS3 struct {
	*vfake
	mu    sync.Mutex
	calls map[string]int
	// hang reports whether call n (from 1) of key never answers.
	hang func(key string, n int) bool
	// drip serves the body of the key one byte every tick.
	drip map[string]time.Duration
}

func (s *slowS3) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.mu.Lock()
	s.calls[key]++
	n := s.calls[key]
	s.mu.Unlock()
	if s.hang != nil && s.hang(key, n) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	out, err := s.vfake.GetObject(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	if d, ok := s.drip[key]; ok {
		data, _ := io.ReadAll(out.Body)
		out.Body = &dripReader{r: bytes.NewReader(data), d: d, closed: make(chan struct{})}
	}
	return out, nil
}

// dripReader serves one byte per d and, like a real body, stops waiting once it is closed.
type dripReader struct {
	r      *bytes.Reader
	d      time.Duration
	closed chan struct{}
	once   sync.Once
}

func (r *dripReader) Read(p []byte) (int, error) {
	select {
	case <-time.After(r.d):
	case <-r.closed:
		return 0, io.ErrClosedPipe
	}
	return r.r.Read(p[:min(len(p), 1)])
}

func (r *dripReader) Close() error { r.once.Do(func() { close(r.closed) }); return nil }

func fastTuning(st *pkgstore.Store, idle, logEvery time.Duration, logf func(string, ...any)) *pkgstore.Store {
	return st.WithReadTuning(idle, logEvery, ratelimit.ReadPolicy{Attempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond}, logf)
}

func slowPkg(t *testing.T) (*pkg, *slowS3) {
	t.Helper()
	p := newPkg(t)
	return p, &slowS3{vfake: p.f, calls: map[string]int{}, drip: map[string]time.Duration{}}
}

func verifyWith(p *pkg, st *pkgstore.Store) error {
	_, err := st.Verify(context.Background(), p.m.Service, p.m.Stage, p.m.Account, p.m.Region, p.m.Hash)
	return err
}

func TestReadThatNeverAnswersFailsAfterTheAttemptsAndNamesTheObject(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"zip", "manifest"} {
		p, s := slowPkg(t)
		key := p.m.Functions["a"].ZipKey
		if what == "manifest" {
			key = pkgstore.ManifestKey(p.m.Service, p.m.Stage, p.m.Hash)
		}
		s.hang = func(k string, _ int) bool { return k == key }
		start := time.Now()
		err := verifyWith(p, fastTuning(pkgstore.New(s, "bucket"), 40*time.Millisecond, time.Hour, func(string, ...any) {}))
		if !errors.Is(err, pkgstore.ErrReadStalled) || !strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "after 3 attempts") {
			t.Fatalf("%s: %v", what, err)
		}
		if s.calls[key] != 3 || time.Since(start) > 3*time.Second {
			t.Fatalf("%s: %d attempts in %s", what, s.calls[key], time.Since(start))
		}
	}
}

func TestReadWhoseBodyStopsHalfWayFailsAfterTheAttempts(t *testing.T) {
	t.Parallel()
	p, s := slowPkg(t)
	key := p.m.Functions["a"].ZipKey
	s.drip[key] = time.Hour // the first byte never comes in time
	err := verifyWith(p, fastTuning(pkgstore.New(s, "bucket"), 40*time.Millisecond, time.Hour, func(string, ...any) {}))
	if !errors.Is(err, pkgstore.ErrReadStalled) || !strings.Contains(err.Error(), key) || s.calls[key] != 3 {
		t.Fatalf("%v (%d attempts)", err, s.calls[key])
	}
}

func TestSlowBodyThatKeepsAdvancingFinishesPastTheIdleTimeoutAndLogsProgress(t *testing.T) {
	t.Parallel()
	p, s := slowPkg(t)
	key := p.m.Functions["a"].ZipKey
	s.drip[key] = 10 * time.Millisecond // 5 bytes: ~50 ms in total, each gap far under the idle timeout
	var mu sync.Mutex
	var lines []string
	logf := func(f string, a ...any) { mu.Lock(); lines = append(lines, fmt.Sprintf(f, a...)); mu.Unlock() }
	st := fastTuning(pkgstore.New(s, "bucket"), 30*time.Millisecond, 15*time.Millisecond, logf)
	start := time.Now()
	if err := verifyWith(p, st); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 40*time.Millisecond || s.calls[key] != 1 {
		t.Fatalf("took %s with %d attempts: the slow body must finish in one attempt", time.Since(start), s.calls[key])
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 || !strings.Contains(lines[0], key) || !strings.Contains(lines[0], "bytes") || !strings.Contains(lines[0], "attempt 1 of 3") {
		t.Fatalf("progress log = %q", lines)
	}
}

func TestFirstReadHangsAndTheRetryAnswers(t *testing.T) {
	t.Parallel()
	p, s := slowPkg(t)
	key := p.m.Functions["b"].ZipKey
	s.hang = func(k string, n int) bool { return k == key && n == 1 }
	if err := verifyWith(p, fastTuning(pkgstore.New(s, "bucket"), 40*time.Millisecond, time.Hour, func(string, ...any) {})); err != nil {
		t.Fatal(err)
	}
	if s.calls[key] != 2 {
		t.Fatalf("%d reads, want the hung one and the retry", s.calls[key])
	}
}

func TestCancelledRunStopsTheReadWithoutRetrying(t *testing.T) {
	t.Parallel()
	p, s := slowPkg(t)
	key := p.m.Functions["a"].ZipKey
	s.hang = func(k string, _ int) bool { return k == key }
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	st := fastTuning(pkgstore.New(s, "bucket"), time.Hour, time.Hour, func(string, ...any) {})
	_, err := st.Verify(ctx, p.m.Service, p.m.Stage, p.m.Account, p.m.Region, p.m.Hash)
	if !errors.Is(err, context.Canceled) || errors.Is(err, pkgstore.ErrReadStalled) || s.calls[key] != 1 {
		t.Fatalf("%v (%d attempts)", err, s.calls[key])
	}
}
