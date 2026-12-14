package run

// The package reads (manifest and ZIPs) are bounded by progress: an S3 that does not answer, or a
// body that stops half way, is cut after the idle timeout and read again; when every attempt stalls the
// deploy never starts (ARTIFACT_UNAVAILABLE naming the object), when a retry answers it succeeds.

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// stallS3 wraps the faulty S3 of the chaos tests: the first hang[key] GetObject calls of a key never
// answer (-1: all of them), and with half set the body of the key stops after its first half and
// blocks until the reader closes it.
type stallS3 struct {
	*cs3S3
	mu    sync.Mutex
	hang  map[string]int
	half  map[string]bool
	calls map[string]int
}

func (s *stallS3) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	key := aws.ToString(in.Key)
	s.mu.Lock()
	s.calls[key]++
	hang := s.hang[key] != 0
	if s.hang[key] > 0 {
		s.hang[key]--
	}
	half := s.half[key]
	s.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	out, err := s.cs3S3.GetObject(ctx, in, o...)
	if err != nil || !half {
		return out, err
	}
	data, rerr := io.ReadAll(out.Body)
	if rerr != nil {
		return nil, rerr
	}
	out.Body = &halfBody{data: data[:len(data)/2], closed: make(chan struct{})}
	return out, nil
}

type halfBody struct {
	data   []byte
	closed chan struct{}
	once   sync.Once
}

func (b *halfBody) Read(p []byte) (int, error) {
	if len(b.data) > 0 {
		n := copy(p, b.data)
		b.data = b.data[n:]
		return n, nil
	}
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *halfBody) Close() error { b.once.Do(func() { close(b.closed) }); return nil }

func (s *stallS3) callsOf(key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[key]
}

// stallEnv is a service of two functions whose package store reads with a 50 ms idle timeout.
func stallEnv(t *testing.T) (*env, *stallS3, string) {
	t.Helper()
	e, w, h := cs3TwoFunctionService(t)
	sw := &stallS3{cs3S3: w, hang: map[string]int{}, half: map[string]bool{}, calls: map[string]int{}}
	e.pkgs = pkgstore.New(sw, rBucket).WithReadTuning(50*time.Millisecond, time.Hour,
		ratelimit.ReadPolicy{Attempts: 3, Base: time.Millisecond, Max: 2 * time.Millisecond}, func(string, ...any) {})
	return e, sw, h
}

func TestStalledPackageReadFailsWithoutAnOperationAndChangesNothing(t *testing.T) {
	for name, arm := range map[string]func(*stallS3, string){
		"S3 does not answer":  func(s *stallS3, k string) { s.hang[k] = -1 },
		"body stops half way": func(s *stallS3, k string) { s.half[k] = true },
	} {
		t.Run(name, func(t *testing.T) {
			e, sw, h := stallEnv(t)
			key := pkgstore.ZipKey(rService, rStage, h, "b")
			arm(sw, key)
			before := e.cs3Snapshot(t)
			start := time.Now()
			rep, err := Deploy(t.Context(), e.cs3DepsOK(), withRequest(e.execInput(h, "x1"), "req-1"))
			var pe *PackageError
			if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable || !errors.Is(err, pkgstore.ErrReadStalled) ||
				!strings.Contains(err.Error(), key) || !strings.Contains(err.Error(), "after 3 attempts") {
				t.Fatalf("err = %v, want a PackageError (ARTIFACT_UNAVAILABLE) that names %s and says it stalled after 3 attempts", err, key)
			}
			if rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed || rep.OperationID != "" {
				t.Fatalf("report = %+v, want FAILED, exit code %d, no operation", rep, ExitFailed)
			}
			if took := time.Since(start); took > 5*time.Second {
				t.Fatalf("took %s, the idle timeout must cut each attempt", took)
			}
			if n := sw.callsOf(key); n != 3 {
				t.Fatalf("%d reads of the ZIP, want 3 attempts", n)
			}
			before.requireSame(t, e, "a deploy whose package read stalled")
		})
	}
}

func TestPackageReadThatHangsOnceIsReadAgainAndTheDeploySucceeds(t *testing.T) {
	e, sw, h := stallEnv(t)
	key := pkgstore.ZipKey(rService, rStage, h, "a")
	sw.hang[key] = 1
	rep, err := Deploy(t.Context(), e.cs3DepsOK(), withRequest(e.execInput(h, "x1"), "req-1"))
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK {
		t.Fatalf("err = %v, report = %+v, want SUCCEEDED", err, rep)
	}
	if n := sw.callsOf(key); n != 2 {
		t.Fatalf("%d reads of the ZIP, want the hung one and the retry", n)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "2", "b": "2"})
}
