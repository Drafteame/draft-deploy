package baseline

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

const testBucket = "draft-deploy-packages-dev"

func ptr(v int32) *int32 { return &v }

func fullSnapshot() model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{
		"api": {
			Name: "svc-dev-api", Exists: true, RevisionID: "rev-1",
			AliasName: "live", AliasRevID: "alias-rev-1",
			AliasRouting: map[string]float64{"42": 1},
			Versions:     []string{"41", "42"},
			Published: model.PublishedConfig{
				Runtime: "provided.al2023", Handler: "bootstrap", MemoryMB: 512, TimeoutSec: 30,
				Layers: []string{"arn:aws:lambda:us-east-1:1:layer:x:3"}, Env: map[string]string{"A": "1", "SECRET": "ssm:/svc/secret:7"},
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
			AliasRouting: map[string]float64{"7": 0.9, "8": 0.1},
			Versions:     []string{"7", "8"},
			Published:    model.PublishedConfig{Runtime: "provided.al2023", MemoryMB: 128, TimeoutSec: 5},
			// Reserved concurrency 0 is a real value (throttled) and must survive.
			ReservedConcurrency: ptr(0),
		},
		"gone": {Name: "svc-dev-gone", Exists: false},
	}}
}

func TestBaselineRoundTrip(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)
	snap := fullSnapshot()

	ref, err := b.Put(t.Context(), "svc", "dev", 12, snap)
	require.NoError(t, err)
	assert.Equal(t, "s3://"+testBucket+"/baselines/svc/dev/12.json", ref.URI)

	got, err := b.Get(t.Context(), "svc", "dev", 12, ref.SHA256)
	require.NoError(t, err)

	assert.Equal(t, FormatVersion, got.Version)
	assert.Equal(t, "svc", got.Service)
	assert.Equal(t, "dev", got.Stage)
	assert.EqualValues(t, 12, got.Generation)
	require.Len(t, got.Snapshot.Functions, len(snap.Functions))
	for name, want := range snap.Functions {
		assert.Equal(t, want, got.Snapshot.Functions[name], "function %s", name)
	}
	// Spot-check the fields a rollback needs, including the pointer ones.
	api := got.Snapshot.Functions["api"]
	assert.Equal(t, int32(10), *api.ReservedConcurrency)
	assert.Equal(t, int32(2), *api.ProvisionedConcurrency)
	assert.Equal(t, int32(0), *got.Snapshot.Functions["worker"].ReservedConcurrency)
	assert.Nil(t, got.Snapshot.Functions["worker"].ProvisionedConcurrency)
	assert.Equal(t, map[string]float64{"42": 1}, api.AliasRouting)
	assert.Equal(t, "ssm:/svc/secret:7", api.Published.Env["SECRET"])
}

func TestBaselineSecondWriteOfSameGenerationFails(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	b := NewS3(fake, testBucket)

	_, err := b.Put(t.Context(), "svc", "dev", 3, fullSnapshot())
	require.NoError(t, err)
	first := fake.stored(testBucket, Key("svc", "dev", 3))[0]

	other := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"x": {Name: "x", Exists: true}}}
	_, err = b.Put(t.Context(), "svc", "dev", 3, other)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrAlreadyExists)
	assert.NotErrorIs(t, err, ErrNotFound)

	versions := fake.stored(testBucket, Key("svc", "dev", 3))
	require.Len(t, versions, 1, "no second version may be created")
	assert.True(t, bytes.Equal(first, versions[0]), "stored bytes must be unchanged")

	// A different generation is a different key and works.
	_, err = b.Put(t.Context(), "svc", "dev", 4, other)
	require.NoError(t, err)
}

func TestBaselinePutSendsIfNoneMatch(t *testing.T) {
	t.Parallel()
	rec := &recordingS3{fakeS3: newFakeS3()}
	_, err := NewS3(rec, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	require.NoError(t, err)
	require.NotNil(t, rec.last.IfNoneMatch)
	assert.Equal(t, "*", *rec.last.IfNoneMatch)
	assert.Equal(t, "baselines/svc/dev/1.json", aws.ToString(rec.last.Key))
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
	b := NewS3(newFakeS3(), testBucket)
	_, err := b.Get(t.Context(), "svc", "dev", 99, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrNotFound)
	assert.NotErrorIs(t, err, ErrAlreadyExists)
}

func TestBaselineEncodingIsDeterministic(t *testing.T) {
	t.Parallel()
	d := Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 5, Snapshot: fullSnapshot()}
	first, sum1, err := Encode(d)
	require.NoError(t, err)
	for range 20 {
		again, sum2, err := Encode(d)
		require.NoError(t, err)
		require.True(t, bytes.Equal(first, again))
		require.Equal(t, sum1, sum2)
	}
	// Whole numbers have no decimals and keys are sorted.
	assert.Contains(t, string(first), `"aliasRouting":{"42":1}`)
	assert.Contains(t, string(first), `"env":"dev","team":"platform"`)
	assert.NotContains(t, string(first), "1.0")
}

func TestBaselineRefCarriesHashAndETag(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	ref, err := NewS3(fake, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	require.NoError(t, err)
	_, want, err := Encode(Doc{Version: FormatVersion, Service: "svc", Stage: "dev", Generation: 1, Snapshot: fullSnapshot()})
	require.NoError(t, err)
	assert.Equal(t, want, ref.SHA256)
	assert.Len(t, ref.SHA256, 64)
	assert.NotEmpty(t, ref.ETag)
	assert.NotContains(t, ref.ETag, `"`)
}

func TestBaselineGetRejectsHashMismatch(t *testing.T) {
	t.Parallel()
	b := NewS3(newFakeS3(), testBucket)
	_, err := b.Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	require.NoError(t, err)
	_, err = b.Get(t.Context(), "svc", "dev", 1, "deadbeef")
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrIntegrity)
}

func TestBaselineGetRejectsUnknownFormat(t *testing.T) {
	t.Parallel()
	fake := newFakeS3()
	_, err := fake.PutObject(t.Context(), &s3.PutObjectInput{
		Bucket: aws.String(testBucket), Key: aws.String(Key("svc", "dev", 1)),
		Body: bytes.NewReader([]byte(`{"version":99}`)),
	})
	require.NoError(t, err)
	_, err = NewS3(fake, testBucket).Get(t.Context(), "svc", "dev", 1, "")
	assert.ErrorIs(t, err, ErrIncompatible)
}

func TestBaselinePutOtherErrorIsNotAlreadyExists(t *testing.T) {
	t.Parallel()
	boom := errors.New("boom")
	_, err := NewS3(failingS3{fakeS3: newFakeS3(), err: boom}, testBucket).Put(t.Context(), "svc", "dev", 1, fullSnapshot())
	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, ErrAlreadyExists)
}

type failingS3 struct {
	*fakeS3
	err error
}

func (f failingS3) PutObject(context.Context, *s3.PutObjectInput, ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	return nil, f.err
}
