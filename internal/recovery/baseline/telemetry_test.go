package baseline

import (
	"go.opentelemetry.io/otel/codes"

	"context"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// sentinelEnv must never reach a span: the document holds env refs and the
// spans may carry only its hash and size.
const sentinelEnv = "SENTINEL-ENV-VALUE-0f3a9c71"

func sentinelSnapshot() model.Snapshot {
	s := fullSnapshot()
	fn := s.Functions["api"]
	fn.Published.Env = map[string]string{"TOKEN": sentinelEnv}
	s.Functions["api"] = fn
	return s
}

func TestPutSpanHangsFromContextWithHashAndBytes(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	b := NewS3(newFakeS3(), testBucket)

	ref, err := b.Put(ctx, "svc", "dev", 3, sentinelSnapshot())
	noErr(t, err)

	body, sum, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 3, Snapshot: sentinelSnapshot()})
	noErr(t, err)
	sp := rec.One(t, telemetry.SpanBaselinePut)
	sp.RequireAttr(t, "baseline.sha256", sum)
	sp.RequireAttr(t, "baseline.sha256", ref.SHA256)
	sp.RequireAttr(t, "baseline.bytes", int64(len(body)))
	if got, want := rec.Tree(), "recovery.baseline.put\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	telemetrytest.AssertNoValue(t, rec, sentinelEnv, ref.URI, keyOf(t, ref))
}

func TestPutSpanOnIdempotentRetry(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	b := NewS3(newFakeS3(), testBucket)
	_, err := b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	_, err = b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	if got := len(rec.Named(telemetry.SpanBaselinePut)); got != 2 {
		t.Fatalf("got %d put spans, want 2", got)
	}
}

// contract-13: other content for the same generation is another key and succeeds;
// an object whose bytes do not hash to its own name is an integrity (validation) error.
func TestPutSpanAlteredObjectAtItsKeyIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	_, sum, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 1, Snapshot: fullSnapshot()})
	noErr(t, err)
	putRaw(t, fake, Key("svc", "dev", 1, sum), []byte(`{"altered":true}`))
	_, err = b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	isErr(t, err, ErrIntegrity)
	rec.One(t, telemetry.SpanBaselinePut).RequireError(t, telemetry.ClassValidation)
}

func TestPutSpanConcurrentWriteIsConflict(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	fake := newFakeS3()
	fake.conflict = true
	_, err := NewS3(fake, testBucket).Put(ctx, "svc", "dev", 1, fullSnapshot())
	isErr(t, err, ErrConcurrentWrite)
	rec.One(t, telemetry.SpanBaselinePut).RequireError(t, telemetry.ClassConflict)
}

func TestPutSpanInvalidInputIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	_, err := NewS3(newFakeS3(), testBucket).Put(ctx, "a/b", "dev", 1, fullSnapshot())
	isErr(t, err, ErrInvalidInput)
	sp := rec.One(t, telemetry.SpanBaselinePut)
	sp.RequireError(t, telemetry.ClassValidation)
	sp.RequireNoAttr(t, "baseline.sha256")
}

func TestPutSpanCanceledContext(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	_, err := NewS3(newFakeS3(), testBucket).Put(ctx, "svc", "dev", 1, fullSnapshot())
	isErr(t, err, context.Canceled)
	// A cancellation alone does not mark a span below the deploy span: the deploy span decides.
	if rec.One(t, telemetry.SpanBaselinePut).StatusCode == codes.Error {
		t.Fatal("a canceled span must not be marked")
	}
}

func TestGetSpanHangsFromContextWithHashAndBytes(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(ctx, "svc", "dev", 5, sentinelSnapshot())
	noErr(t, err)
	_, err = b.Get(ctx, "svc", "dev", ref)
	noErr(t, err)

	stored := fake.stored(testBucket, keyOf(t, ref))[0]
	sp := rec.One(t, telemetry.SpanBaselineGet)
	sp.RequireAttr(t, "baseline.sha256", ref.SHA256)
	sp.RequireAttr(t, "baseline.bytes", int64(len(stored)))
	if got, want := rec.Tree(), "recovery.baseline.get\nrecovery.baseline.put\n"; got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
	telemetrytest.AssertNoValue(t, rec, sentinelEnv)
}

func TestGetSpanMissingIsNotFound(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	sum := strings.Repeat("a", 64)
	_, err := NewS3(newFakeS3(), testBucket).Get(ctx, "svc", "dev", Ref{URI: "s3://" + testBucket + "/" + Key("svc", "dev", 9, sum), SHA256: sum})
	isErr(t, err, ErrNotFound)
	rec.One(t, telemetry.SpanBaselineGet).RequireError(t, telemetry.ClassNotFound)
}

func TestGetSpanHashMismatchIsValidationAndKeepsStoredHash(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	// The object was altered in place: the span keeps the hash of the bytes that were read.
	altered := []byte(`{"altered":true}`)
	putRaw(t, fake, keyOf(t, ref), altered)
	_, err = b.Get(ctx, "svc", "dev", ref)
	isErr(t, err, ErrIntegrity)
	sp := rec.One(t, telemetry.SpanBaselineGet)
	sp.RequireError(t, telemetry.ClassValidation)
	sp.RequireAttr(t, "baseline.sha256", sha256Hex(altered))
}

func TestBaselineWithoutProviderIsUnchanged(t *testing.T) {
	t.Parallel()
	b := NewS3(newFakeS3(), testBucket)
	ref, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	if _, err := b.Get(t.Context(), "svc", "dev", ref); err != nil {
		t.Fatal(err)
	}
}

func TestBaselineSpansNestUnderTheRun(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	ctx, endRun := telemetry.StartRun(ctx, telemetry.RunInfo{Command: telemetry.CommandDeploy}, "")
	b := NewS3(newFakeS3(), testBucket)
	_, err := b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	endRun(nil)
	want := "deploy\n  recovery.baseline.put\n"
	if got := rec.Tree(); got != want {
		t.Fatalf("tree:\n%s\nwant:\n%s", got, want)
	}
}

func TestGetSpanUnknownFormatIsValidation(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	fake := newFakeS3()
	ref := putNamed(t, fake, "svc", "dev", 1, []byte(`{"version":99}`))
	_, err := NewS3(fake, testBucket).Get(ctx, "svc", "dev", ref)
	isErr(t, err, ErrIncompatible)
	rec.One(t, telemetry.SpanBaselineGet).RequireError(t, telemetry.ClassValidation)
}
