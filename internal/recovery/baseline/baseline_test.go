package baseline

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

const (
	testBucket     = "draft-deploy-packages-dev"
	secretSentinel = "S3NTINEL-do-not-persist-9f2c"
)

// withoutEnv returns a deep-enough copy of snap with the env values dropped,
// which is exactly what survives a serialization round trip.
func withoutEnv(snap model.Snapshot) model.Snapshot {
	out := model.Snapshot{Functions: map[string]model.FunctionSnapshot{}}
	for k, f := range snap.Functions {
		f.Published.Env = nil
		out.Functions[k] = f
	}
	return out
}

func ptr(v int32) *int32 { return &v }

func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func isErr(t *testing.T, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Fatalf("error %v is not %v", err, target)
	}
}

func notErr(t *testing.T, err, target error) {
	t.Helper()
	if errors.Is(err, target) {
		t.Fatalf("error %v must not be %v", err, target)
	}
}

func fullSnapshot() model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"api": {
			Name: "svc-dev-api", Exists: true, RevisionID: "rev-1",
			AliasName: "live", AliasRevID: "alias-rev-1",
			AliasRouting: map[string]float64{"42": 1},
			Versions:     []string{"41", "42"},
			Published: model.PublishedConfig{
				Runtime: "provided.al2023", Handler: "bootstrap", MemoryMB: 512, TimeoutSec: 30,
				Layers: []string{"arn:aws:lambda:us-east-1:1:layer:x:3"}, Env: map[string]string{"A": "1", "SECRET": secretSentinel},
				EnvKeys: []string{"A", "SECRET"}, RevisionID: "pub-rev-1",
				SnapStart: "None", Role: "arn:aws:iam::1:role/r",
			},
			CodeSHA256:             "abc=",
			ReservedConcurrency:    ptr(10),
			ProvisionedConcurrency: ptr(2),
			AsyncInvoke:            map[string]string{"maxRetryAttempts": "1", "maxEventAgeSeconds": "3600"},
			Tags:                   map[string]string{"team": "platform", "env": "dev"},
		},
		"worker": {
			Name: "svc-dev-worker", Exists: true, AliasName: "live",
			AliasRouting:        map[string]float64{"7": 0.9, "8": 0.1},
			Versions:            []string{"7", "8"},
			Published:           model.PublishedConfig{Runtime: "provided.al2023", MemoryMB: 128, TimeoutSec: 5},
			ReservedConcurrency: ptr(0), // 0 is a real value (throttled) and must survive
		},
		"gone": {Name: "svc-dev-gone", Exists: false},
	}}
}

func otherSnapshot() model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{"x": {Name: "x", Exists: true}}}
}

func TestBaselineRoundTrip(t *testing.T) {
	t.Parallel()
	b := NewS3(newFakeS3(), testBucket)
	snap := fullSnapshot()

	ref, err := b.Put(t.Context(), "svc", "dev", 12, snap)
	noErr(t, err)
	if want := "s3://" + testBucket + "/baselines/svc/dev/12.json"; ref.URI != want {
		t.Fatalf("uri %q, want %q", ref.URI, want)
	}
	got, err := b.Get(t.Context(), "svc", "dev", 12, ref.SHA256)
	noErr(t, err)

	if got.Version != FormatVersion || got.Service != "svc" || got.Stage != "dev" || got.Generation != 12 {
		t.Fatalf("bad header: %+v", got)
	}
	if len(got.Snapshot.Functions) != len(snap.Functions) {
		t.Fatalf("got %d functions, want %d", len(got.Snapshot.Functions), len(snap.Functions))
	}
	for name, want := range withoutEnv(snap).Functions {
		if !reflect.DeepEqual(want, got.Snapshot.Functions[name]) {
			t.Errorf("function %s differs\nwant: %+v\ngot:  %+v", name, want, got.Snapshot.Functions[name])
		}
	}
	api, worker := got.Snapshot.Functions["api"], got.Snapshot.Functions["worker"]
	if *api.ReservedConcurrency != 10 || *api.ProvisionedConcurrency != 2 || *worker.ReservedConcurrency != 0 || worker.ProvisionedConcurrency != nil {
		t.Errorf("concurrency not preserved: %+v %+v", api, worker)
	}
	if !reflect.DeepEqual(api.Published.EnvKeys, []string{"A", "SECRET"}) || api.Published.RevisionID != "pub-rev-1" {
		t.Errorf("env keys / revision id lost: %+v", api.Published)
	}
	if api.Published.Env != nil {
		t.Errorf("env values must not survive a round trip: %v", api.Published.Env)
	}
}

func TestBaselineNeverPersistsEnvValues(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)

	written := fake.stored(testBucket, Key("svc", "dev", 1))
	if len(written) != 1 {
		t.Fatalf("want 1 object, got %d", len(written))
	}
	if bytes.Contains(written[0], []byte(secretSentinel)) {
		t.Fatalf("env value reached S3: %s", written[0])
	}
	for _, want := range []string{`"envKeys":["A","SECRET"]`, `"revisionId":"pub-rev-1"`} {
		if !bytes.Contains(written[0], []byte(want)) {
			t.Errorf("missing %s", want)
		}
	}
	if bytes.Contains(written[0], []byte(`"env":{"A"`)) {
		t.Errorf("no env object may be written")
	}
	// The hash is computed over the bytes that were written.
	if got := sha256Hex(written[0]); got != ref.SHA256 {
		t.Fatalf("ref hash %s, sha256 of written bytes %s", ref.SHA256, got)
	}
}

func TestBaselineRetryIgnoresEnvValues(t *testing.T) {
	t.Parallel()
	b := NewS3(newFakeS3(), testBucket)
	first, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	// Same keys and revision, other values (and none at all): same bytes, so idempotent.
	changed := fullSnapshot()
	f := changed.Functions["api"]
	f.Published.Env = map[string]string{"A": "other", "SECRET": "other"}
	changed.Functions["api"] = f
	again, err := b.Put(t.Context(), "svc", "dev", 1, changed)
	noErr(t, err)
	if again.SHA256 != first.SHA256 {
		t.Fatalf("env values changed the hash")
	}
	// A change in the keys is a real difference.
	f.Published.EnvKeys = []string{"A"}
	changed.Functions["api"] = f
	_, err = b.Put(t.Context(), "svc", "dev", 1, changed)
	isErr(t, err, ErrAlreadyExists)
}

func TestBaselineSecondWriteWithDifferentContentFails(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	first, err := b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	noErr(t, err)
	before := fake.stored(testBucket, Key("svc", "dev", 3))[0]

	_, err = b.Put(t.Context(), "svc", "dev", 3, otherSnapshot())
	isErr(t, err, ErrAlreadyExists)
	notErr(t, err, ErrNotFound)
	notErr(t, err, ErrConcurrentWrite)
	var ae *AlreadyExistsError
	if !errors.As(err, &ae) || ae.FoundSHA256 != first.SHA256 {
		t.Fatalf("want AlreadyExistsError with found hash %s, got %v", first.SHA256, err)
	}
	versions := fake.stored(testBucket, Key("svc", "dev", 3))
	if len(versions) != 1 || !bytes.Equal(before, versions[0]) {
		t.Fatalf("stored object must be unchanged, %d versions", len(versions))
	}
	_, err = b.Put(t.Context(), "svc", "dev", 4, otherSnapshot())
	noErr(t, err)
}

func TestBaselineRetryWithSameContentIsIdempotent(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	first, err := b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	noErr(t, err)
	again, err := b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	noErr(t, err)
	if again.SHA256 != first.SHA256 || again.URI != first.URI || again.ETag == "" {
		t.Fatalf("retry ref %+v, first %+v", again, first)
	}
	if n := len(fake.stored(testBucket, Key("svc", "dev", 3))); n != 1 {
		t.Fatalf("%d versions, want 1", n)
	}
}

func TestBaselineLostResponseRetry(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	fake.loseResponse = true
	b := NewS3(fake, testBucket)
	_, err := b.Put(t.Context(), "svc", "dev", 5, fullSnapshot())
	if err == nil {
		t.Fatal("first put must report the lost response")
	}
	notErr(t, err, ErrAlreadyExists)
	fake.loseResponse = false

	ref, err := b.Put(t.Context(), "svc", "dev", 5, fullSnapshot())
	noErr(t, err)
	_, want, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 5, Snapshot: fullSnapshot()})
	noErr(t, err)
	if ref.SHA256 != want {
		t.Fatalf("hash %s, want %s", ref.SHA256, want)
	}
	// Different content on retry is a real conflict.
	_, err = b.Put(t.Context(), "svc", "dev", 5, otherSnapshot())
	isErr(t, err, ErrAlreadyExists)
}

func TestBaselineConflictIsNotAlreadyExists(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	fake.conflict = true
	_, err := NewS3(fake, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	isErr(t, err, ErrConcurrentWrite)
	notErr(t, err, ErrAlreadyExists)
	if n := len(fake.stored(testBucket, Key("svc", "dev", 1))); n != 0 {
		t.Fatalf("nothing may be stored, got %d", n)
	}
}

func TestBaselinePutSendsIfNoneMatch(t *testing.T) {
	t.Parallel()
	rec := &recordingS3{fakeS3: newFakeS3()}
	_, err := NewS3(rec, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	if rec.last == nil || aws.ToString(rec.last.IfNoneMatch) != "*" {
		t.Fatalf("IfNoneMatch not * : %+v", rec.last)
	}
	if aws.ToString(rec.last.Key) != "baselines/svc/dev/1.json" {
		t.Fatalf("key %q", aws.ToString(rec.last.Key))
	}
}

type recordingS3 struct {
	*fakeS3
	last *s3.PutObjectInput
}

func (r *recordingS3) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	cp := *in
	r.last = &cp
	return r.fakeS3.PutObject(ctx, in, o...)
}

func TestBaselineGetMissingGeneration(t *testing.T) {
	t.Parallel()
	_, err := NewS3(newFakeS3(), testBucket).Get(t.Context(), "svc", "dev", 99, "")
	isErr(t, err, ErrNotFound)
	notErr(t, err, ErrAlreadyExists)
}

func TestBaselineEncodingIsDeterministic(t *testing.T) {
	t.Parallel()
	d := Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 5, Snapshot: fullSnapshot()}
	first, sum1, err := Encode(d)
	noErr(t, err)
	for range 20 {
		again, sum2, err := Encode(d)
		noErr(t, err)
		if !bytes.Equal(first, again) || sum1 != sum2 {
			t.Fatal("encoding is not stable")
		}
	}
	// A structurally equal copy built in another order gives the same bytes.
	copyDoc := d
	copyDoc.Snapshot = model.Snapshot{Functions: map[string]model.FunctionSnapshot{}}
	for _, k := range []string{"gone", "worker", "api"} {
		copyDoc.Snapshot.Functions[k] = d.Snapshot.Functions[k]
	}
	other, _, err := Encode(copyDoc)
	noErr(t, err)
	if !bytes.Equal(first, other) {
		t.Fatal("insertion order changed the bytes")
	}
	s := string(first)
	for _, want := range []string{`"aliasRouting":{"42":1}`, `"env":"dev","team":"platform"`, `"maxEventAgeSeconds":"3600","maxRetryAttempts":"1"`} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s", want)
		}
	}
	if strings.Contains(s, "1.0") {
		t.Error("whole numbers must have no decimals")
	}
}

func TestBaselineRefCarriesHashAndETag(t *testing.T) {
	t.Parallel()
	ref, err := NewS3(newFakeS3(), testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	_, want, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 1, Snapshot: fullSnapshot()})
	noErr(t, err)
	if ref.SHA256 != want || len(ref.SHA256) != 64 || ref.ETag == "" || strings.Contains(ref.ETag, `"`) {
		t.Fatalf("bad ref %+v", ref)
	}
}

func putRaw(t *testing.T, f *fakeS3, key string, body []byte) {
	t.Helper()
	_, err := f.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(testBucket), Key: aws.String(key), Body: bytes.NewReader(body)})
	noErr(t, err)
}

func TestBaselineGetRejectsHashMismatch(t *testing.T) {
	t.Parallel()
	b := NewS3(newFakeS3(), testBucket)
	_, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	_, err = b.Get(t.Context(), "svc", "dev", 1, "deadbeef")
	isErr(t, err, ErrIntegrity)
}

func TestBaselineGetCorruptJSON(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	putRaw(t, fake, Key("svc", "dev", 1), []byte(`{"version":1,"snap`))
	_, err := NewS3(fake, testBucket).Get(t.Context(), "svc", "dev", 1, "")
	isErr(t, err, ErrIntegrity)
}

func TestBaselineGetUnknownFormatChecksHashFirst(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	body := []byte(`{"version":99}`)
	putRaw(t, fake, Key("svc", "dev", 1), body)
	b := NewS3(fake, testBucket)
	_, err := b.Get(t.Context(), "svc", "dev", 1, "")
	isErr(t, err, ErrIncompatible)
	// With a wrong hash the integrity error wins; with the real hash it is the version.
	_, err = b.Get(t.Context(), "svc", "dev", 1, strings.Repeat("0", 64))
	isErr(t, err, ErrIntegrity)
	_, err = b.Get(t.Context(), "svc", "dev", 1, sha256Hex(body))
	isErr(t, err, ErrIncompatible)
}

func TestBaselineGetRejectsMismatchedIdentity(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	// A valid document for svc/dev/1 copied under another key.
	body, _, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 1, Snapshot: fullSnapshot()})
	noErr(t, err)
	for _, k := range []string{Key("svc", "dev", 2), Key("svc", "prod", 1), Key("other", "dev", 1)} {
		putRaw(t, fake, k, body)
	}
	for _, c := range []struct {
		svc, stage string
		gen        int64
	}{{"svc", "dev", 2}, {"svc", "prod", 1}, {"other", "dev", 1}} {
		_, err := b.Get(t.Context(), c.svc, c.stage, c.gen, "")
		isErr(t, err, ErrIntegrity)
	}
}

func TestBaselinePutOtherErrorIsNotAlreadyExists(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	_, err := NewS3(failingS3{fakeS3: newFakeS3(), err: boom}, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	isErr(t, err, boom)
	notErr(t, err, ErrAlreadyExists)
	notErr(t, err, ErrConcurrentWrite)
}

type failingS3 struct {
	*fakeS3
	err error
}

func (f failingS3) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, f.err
}

func TestBaselineCancelledContext(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := b.Put(ctx, "svc", "dev", 1, fullSnapshot())
	isErr(t, err, context.Canceled)
	if n := len(fake.stored(testBucket, Key("svc", "dev", 1))); n != 0 {
		t.Fatalf("stored %d", n)
	}
	_, err = b.Get(ctx, "svc", "dev", 1, "")
	isErr(t, err, context.Canceled)
	notErr(t, err, ErrNotFound)
}

func TestBaselineInvalidInput(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, svc, stage string
		gen              int64
	}{
		{"empty service", "", "dev", 1},
		{"empty stage", "svc", "", 1},
		{"slash in service", "a/b", "dev", 1},
		{"slash in stage", "svc", "d/ev", 1},
		{"dotdot service", "..", "dev", 1},
		{"dotdot inside", "a..b", "dev", 1},
		{"hash in stage", "svc", "de#v", 1},
		{"newline", "sv\nc", "dev", 1},
		{"nul", "svc", "de\x00v", 1},
		{"del", "svc", "de\x7fv", 1},
		{"zero generation", "svc", "dev", 0},
		{"negative generation", "svc", "dev", -3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			fake := newFakeS3()
			b := NewS3(fake, testBucket)
			_, err := b.Put(t.Context(), c.svc, c.stage, c.gen, fullSnapshot())
			isErr(t, err, ErrInvalidInput)
			_, err = b.Get(t.Context(), c.svc, c.stage, c.gen, "")
			isErr(t, err, ErrInvalidInput)
			if fake.puts != 0 {
				t.Fatalf("S3 touched: %d puts", fake.puts)
			}
		})
	}
}
