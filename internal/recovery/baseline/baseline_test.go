package baseline

import (
	"bytes"
	"context"
	"errors"
	"io"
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

// keyOf returns the S3 key of a Ref.
func keyOf(t *testing.T, ref Ref) string {
	t.Helper()
	loc, err := ParseURI(ref.URI)
	noErr(t, err)
	return loc.Key
}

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
	if want := "s3://" + testBucket + "/baselines/svc/dev/12-" + ref.SHA256 + ".json"; ref.URI != want {
		t.Fatalf("uri %q, want %q", ref.URI, want)
	}
	got, err := b.Get(t.Context(), "svc", "dev", ref)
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

	written := fake.stored(testBucket, keyOf(t, ref))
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
	// A change in the keys is a real difference: another hash, so another key.
	f.Published.EnvKeys = []string{"A"}
	changed.Functions["api"] = f
	other, err := b.Put(t.Context(), "svc", "dev", 1, changed)
	noErr(t, err)
	if other.SHA256 == first.SHA256 || other.URI == first.URI {
		t.Fatalf("different keys must give a different key: %+v %+v", other, first)
	}
}

// contract-13: other content for the same generation is another key. It does not
// fail and it does not touch the first object.
func TestBaselineOtherContentSameGenerationNeverCollides(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	first, err := b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	noErr(t, err)
	before := fake.stored(testBucket, keyOf(t, first))[0]

	second, err := b.Put(t.Context(), "svc", "dev", 3, otherSnapshot())
	noErr(t, err)
	if second.URI == first.URI || second.SHA256 == first.SHA256 {
		t.Fatalf("same key for different content: %+v %+v", first, second)
	}
	if n := fake.objects(); n != 2 {
		t.Fatalf("%d objects, want 2 (the first one stays as an orphan)", n)
	}
	versions := fake.stored(testBucket, keyOf(t, first))
	if len(versions) != 1 || !bytes.Equal(before, versions[0]) {
		t.Fatalf("the first object must be unchanged, %d versions", len(versions))
	}
	// Each Ref reads its own document, even though the generation is the same.
	for _, c := range []struct {
		ref  Ref
		want model.Snapshot
	}{{first, withoutEnv(fullSnapshot())}, {second, otherSnapshot()}} {
		got, err := b.Get(t.Context(), "svc", "dev", c.ref)
		noErr(t, err)
		if !reflect.DeepEqual(c.want, got.Snapshot) {
			t.Errorf("ref %s read another document: %+v", c.ref.URI, got.Snapshot)
		}
	}
}

// An object whose bytes do not hash to its own name was altered; Put must not
// treat it as "already there" and must not overwrite it.
func TestBaselinePutRefusesAlteredObjectAtItsKey(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	_, sum, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 3, Snapshot: fullSnapshot()})
	noErr(t, err)
	key := Key("svc", "dev", 3, sum)
	putRaw(t, fake, key, []byte(`{"altered":true}`))

	_, err = b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	isErr(t, err, ErrIntegrity)
	if v := fake.stored(testBucket, key); len(v) != 1 || string(v[0]) != `{"altered":true}` {
		t.Fatalf("altered object must stay as it is: %d versions", len(v))
	}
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
	if n := len(fake.stored(testBucket, keyOf(t, first))); n != 1 || fake.objects() != 1 {
		t.Fatalf("%d versions, %d objects, want 1 and 1", n, fake.objects())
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
	fake.loseResponse = false

	ref, err := b.Put(t.Context(), "svc", "dev", 5, fullSnapshot())
	noErr(t, err)
	_, want, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 5, Snapshot: fullSnapshot()})
	noErr(t, err)
	if ref.SHA256 != want {
		t.Fatalf("hash %s, want %s", ref.SHA256, want)
	}
	if n := len(fake.stored(testBucket, keyOf(t, ref))); n != 1 {
		t.Fatalf("%d versions after the retry, want 1 (If-None-Match)", n)
	}
	// Different content on retry is another key, not a conflict.
	other, err := b.Put(t.Context(), "svc", "dev", 5, otherSnapshot())
	noErr(t, err)
	if other.URI == ref.URI {
		t.Fatal("different content reused the key")
	}
}

func TestBaselineConflictIsRetryable(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	fake.conflict = true
	_, err := NewS3(fake, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	isErr(t, err, ErrConcurrentWrite)
	if n := fake.objects(); n != 0 {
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
	if aws.ToString(rec.last.Key) != "baselines/svc/dev/1-"+sha256Hex(rec.body)+".json" {
		t.Fatalf("key %q", aws.ToString(rec.last.Key))
	}
}

type recordingS3 struct {
	*fakeS3
	last *s3.PutObjectInput
	body []byte
}

func (r *recordingS3) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	cp := *in
	r.last = &cp
	r.body, _ = io.ReadAll(in.Body)
	in.Body = bytes.NewReader(r.body)
	return r.fakeS3.PutObject(ctx, in, o...)
}

func TestBaselineGetMissingObject(t *testing.T) {
	t.Parallel()
	sum := strings.Repeat("a", 64)
	ref := Ref{URI: "s3://" + testBucket + "/" + Key("svc", "dev", 99, sum), SHA256: sum}
	_, err := NewS3(newFakeS3(), testBucket).Get(t.Context(), "svc", "dev", ref)
	isErr(t, err, ErrNotFound)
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

// putNamed stores body at the key its own hash gives, like Put would, and
// returns the Ref a close would have saved in STATE.
func putNamed(t *testing.T, f *fakeS3, svc, stage string, gen int64, body []byte) Ref {
	t.Helper()
	sum := sha256Hex(body)
	key := Key(svc, stage, gen, sum)
	putRaw(t, f, key, body)
	return Ref{URI: "s3://" + testBucket + "/" + key, SHA256: sum}
}

func TestBaselineGetRejectsHashMismatch(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	// STATE hash that does not match the key: rejected before reading S3.
	bad := ref
	bad.SHA256 = strings.Repeat("0", 64)
	_, err = b.Get(t.Context(), "svc", "dev", bad)
	isErr(t, err, ErrIntegrity)
	if len(fake.readKeys()) != 0 {
		t.Fatalf("S3 read despite a hash that disagrees with the key: %v", fake.readKeys())
	}
	// Object altered in place (new version under the same key): bytes no longer hash to the Ref.
	putRaw(t, fake, keyOf(t, ref), []byte(`{"version":1,"service":"svc","stage":"dev","generation":1,"snapshot":{"functions":{}}}`))
	_, err = b.Get(t.Context(), "svc", "dev", ref)
	isErr(t, err, ErrIntegrity)
}

func TestBaselineGetRequiresTheHash(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	noErr(t, err)
	for name, sha := range map[string]string{"empty": "", "short": "deadbeef", "upper": strings.ToUpper(ref.SHA256), "garbage": strings.Repeat("z", 64)} {
		_, err := b.Get(t.Context(), "svc", "dev", Ref{URI: ref.URI, SHA256: sha})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s hash: error %v is not ErrInvalidInput", name, err)
		}
	}
	if len(fake.readKeys()) != 0 {
		t.Fatalf("S3 read without a valid hash: %v", fake.readKeys())
	}
}

func TestBaselineGetCorruptJSON(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	ref := putNamed(t, fake, "svc", "dev", 1, []byte(`{"version":1,"snap`))
	_, err := NewS3(fake, testBucket).Get(t.Context(), "svc", "dev", ref)
	isErr(t, err, ErrIntegrity)
}

func TestBaselineGetUnknownFormat(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	ref := putNamed(t, fake, "svc", "dev", 1, []byte(`{"version":99}`))
	_, err := NewS3(fake, testBucket).Get(t.Context(), "svc", "dev", ref)
	isErr(t, err, ErrIncompatible)
}

func TestBaselineGetRejectsMismatchedIdentity(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	// A valid document for svc/dev/1 copied under the keys of other generation, stage and service.
	body, _, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 1, Snapshot: fullSnapshot()})
	noErr(t, err)
	for _, c := range []struct {
		svc, stage string
		gen        int64
	}{{"svc", "dev", 2}, {"svc", "prod", 1}, {"other", "dev", 1}} {
		ref := putNamed(t, fake, c.svc, c.stage, c.gen, body)
		_, err := b.Get(t.Context(), c.svc, c.stage, ref)
		isErr(t, err, ErrIntegrity)
	}
	// A reader of svc/dev never follows the Ref of another service or stage.
	good, err := b.Put(t.Context(), "svc", "prod", 1, fullSnapshot())
	noErr(t, err)
	_, err = b.Get(t.Context(), "svc", "dev", good)
	isErr(t, err, ErrIntegrity)
}

// contract-13: the reader goes where STATE says, never to what a generation would name.
func TestBaselineGetFollowsTheRefNotTheGeneration(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	orphan, err := b.Put(t.Context(), "svc", "dev", 7, otherSnapshot()) // left by a close that failed
	noErr(t, err)
	state, err := b.Put(t.Context(), "svc", "dev", 7, fullSnapshot()) // the one a close referenced in STATE
	noErr(t, err)

	got, err := b.Get(t.Context(), "svc", "dev", state)
	noErr(t, err)
	if got.Snapshot.Functions["x"].Name != "" || len(got.Snapshot.Functions) != 3 {
		t.Fatalf("read the orphan: %+v", got.Snapshot)
	}
	if keys := fake.readKeys(); len(keys) != 1 || keys[0] != keyOf(t, state) {
		t.Fatalf("keys read %v, want only %s (the orphan %s is never read)", keys, keyOf(t, state), keyOf(t, orphan))
	}
}

func TestBaselineGetRejectsLegacyAndForeignRefs(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	ref, err := b.Put(t.Context(), "svc", "dev", 12, fullSnapshot())
	noErr(t, err)
	for name, uri := range map[string]string{
		"legacy key":    "s3://" + testBucket + "/baselines/svc/dev/12.json",
		"other bucket":  "s3://elsewhere/" + keyOf(t, ref),
		"not s3":        "https://" + testBucket + "/" + keyOf(t, ref),
		"empty":         "",
		"no key":        "s3://" + testBucket,
		"generation 0":  "s3://" + testBucket + "/baselines/svc/dev/0-" + ref.SHA256 + ".json",
		"short hash":    "s3://" + testBucket + "/baselines/svc/dev/12-abc.json",
		"nested prefix": "s3://" + testBucket + "/x/" + keyOf(t, ref),
	} {
		_, err := b.Get(t.Context(), "svc", "dev", Ref{URI: uri, SHA256: ref.SHA256})
		if !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: error %v is not ErrInvalidInput", name, err)
		}
	}
	if len(fake.readKeys()) != 0 {
		t.Fatalf("S3 read for an invalid ref: %v", fake.readKeys())
	}
}

func TestParseURIRoundTripsKey(t *testing.T) {
	t.Parallel()
	sum := strings.Repeat("ab", 32)
	loc, err := ParseURI("s3://" + testBucket + "/" + Key("my-svc", "prod", 42, sum))
	noErr(t, err)
	want := Locator{Bucket: testBucket, Key: Key("my-svc", "prod", 42, sum), Service: "my-svc", Stage: "prod", Generation: 42, SHA256: sum}
	if loc != want {
		t.Fatalf("got %+v, want %+v", loc, want)
	}
}

func TestBaselinePutOtherError(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	_, err := NewS3(failingS3{fakeS3: newFakeS3(), err: boom}, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	isErr(t, err, boom)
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
	if n := fake.objects(); n != 0 {
		t.Fatalf("stored %d", n)
	}
	sum := strings.Repeat("a", 64)
	_, err = b.Get(ctx, "svc", "dev", Ref{URI: "s3://" + testBucket + "/" + Key("svc", "dev", 1, sum), SHA256: sum})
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
			_, err = b.Get(t.Context(), c.svc, c.stage, Ref{})
			isErr(t, err, ErrInvalidInput)
			if fake.puts != 0 {
				t.Fatalf("S3 touched: %d puts", fake.puts)
			}
		})
	}
}

// ParseURI itself refuses what validate refuses (service/stage), an uppercase
// hash and a bucket name S3 cannot have, so no caller depends on a later check.
func TestParseURIRejectsWhatValidateRejects(t *testing.T) {
	t.Parallel()
	sum := strings.Repeat("ab", 32)
	for name, uri := range map[string]string{
		"dotdot in service":  "s3://" + testBucket + "/baselines/a..b/dev/1-" + sum + ".json",
		"dotdot as service":  "s3://" + testBucket + "/baselines/../dev/1-" + sum + ".json",
		"hash in stage":      "s3://" + testBucket + "/baselines/svc/de#v/1-" + sum + ".json",
		"control in service": "s3://" + testBucket + "/baselines/sv\nc/dev/1-" + sum + ".json",
		"uppercase hash":     "s3://" + testBucket + "/baselines/svc/dev/1-" + strings.ToUpper(sum) + ".json",
		"uppercase bucket":   "s3://Draft-Bucket/baselines/svc/dev/1-" + sum + ".json",
	} {
		if _, err := ParseURI(uri); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: error %v is not ErrInvalidInput", name, err)
		}
	}
}

// A ref of another service or stage is refused before S3 is read.
func TestBaselineGetDoesNotTouchS3WhenIdentityDiffers(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	other, err := b.Put(t.Context(), "other", "dev", 1, fullSnapshot())
	noErr(t, err)
	otherStage, err := b.Put(t.Context(), "svc", "prod", 1, fullSnapshot())
	noErr(t, err)
	fake.gets = nil
	for _, ref := range []Ref{other, otherStage} {
		_, err := b.Get(t.Context(), "svc", "dev", ref)
		isErr(t, err, ErrIntegrity)
	}
	if len(fake.readKeys()) != 0 {
		t.Fatalf("S3 read before the identity check: %v", fake.readKeys())
	}
}
