package fakes_test

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const bucket = "draft-deploy-packages-dev"

func putS3(t *testing.T, s *fakes.S3, key, body string, noneMatch *string) (*s3.PutObjectOutput, error) {
	t.Helper()
	return s.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader(body), IfNoneMatch: noneMatch})
}

func apiCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

func readBody(t *testing.T, out *s3.GetObjectOutput) string {
	t.Helper()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestS3PutGetHead(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, false)
	put, err := s.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("a/b.zip"), Body: strings.NewReader("hello"), Metadata: map[string]string{"sha": "x"}})
	if err != nil || aws.ToString(put.ETag) == "" || put.VersionId != nil {
		t.Fatalf("put = %+v, %v (unversioned bucket must not return a VersionId)", put, err)
	}
	got, err := s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("a/b.zip")})
	if err != nil || readBody(t, got) != "hello" || aws.ToString(got.ETag) != aws.ToString(put.ETag) || got.Metadata["sha"] != "x" || aws.ToInt64(got.ContentLength) != 5 {
		t.Fatalf("get = %+v, %v", got, err)
	}
	head, err := s.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("a/b.zip")})
	if err != nil || aws.ToInt64(head.ContentLength) != 5 || aws.ToString(head.ETag) != aws.ToString(put.ETag) {
		t.Fatalf("head = %+v, %v", head, err)
	}
}

func TestS3Missing(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, false)
	_, err := s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("nope")})
	var nsk *types.NoSuchKey
	if !errors.As(err, &nsk) {
		t.Fatalf("get missing err = %v, want NoSuchKey", err)
	}
	_, err = s.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("nope")})
	var nf *types.NotFound
	if !errors.As(err, &nf) {
		t.Fatalf("head missing err = %v, want NotFound", err)
	}
	_, err = s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String("other"), Key: aws.String("k")})
	var nb *types.NoSuchBucket
	if !errors.As(err, &nb) {
		t.Fatalf("missing bucket err = %v, want NoSuchBucket", err)
	}
}

func TestS3IfNoneMatchStar(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, true)
	if _, err := putS3(t, s, "k", "first", aws.String("*")); err != nil {
		t.Fatalf("first conditional put: %v", err)
	}
	_, err := putS3(t, s, "k", "second", aws.String("*"))
	if apiCode(err) != "PreconditionFailed" {
		t.Fatalf("second conditional put err = %v, want PreconditionFailed", err)
	}
	got, _ := s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("k")})
	if readBody(t, got) != "first" {
		t.Fatal("a rejected conditional put overwrote the object")
	}
	if n := len(s.Versions(bucket, "k")); n != 1 {
		t.Fatalf("versions = %d, want 1", n)
	}
}

func TestS3IfMatch(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, false)
	put, _ := putS3(t, s, "k", "v1", nil)
	_, err := s.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("k"), Body: strings.NewReader("v2"), IfMatch: aws.String(`"wrong"`)})
	if apiCode(err) != "PreconditionFailed" {
		t.Fatalf("wrong IfMatch err = %v", err)
	}
	if _, err := s.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String("k"), Body: strings.NewReader("v2"), IfMatch: put.ETag}); err != nil {
		t.Fatalf("right IfMatch: %v", err)
	}
}

func TestS3Versioning(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, true)
	p1, _ := putS3(t, s, "k", "v1", nil)
	p2, _ := putS3(t, s, "k", "v2", nil)
	if aws.ToString(p1.VersionId) == "" || aws.ToString(p1.VersionId) == aws.ToString(p2.VersionId) {
		t.Fatalf("version ids: %q %q", aws.ToString(p1.VersionId), aws.ToString(p2.VersionId))
	}
	cur, _ := s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("k")})
	if readBody(t, cur) != "v2" || aws.ToString(cur.VersionId) != aws.ToString(p2.VersionId) {
		t.Fatalf("current = %+v", cur)
	}
	old, err := s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("k"), VersionId: p1.VersionId})
	if err != nil || readBody(t, old) != "v1" {
		t.Fatalf("old version: %+v, %v", old, err)
	}
	head, err := s.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("k"), VersionId: p1.VersionId})
	if err != nil || aws.ToInt64(head.ContentLength) != 2 {
		t.Fatalf("head old: %+v, %v", head, err)
	}
	_, err = s.GetObject(t.Context(), &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String("k"), VersionId: aws.String("nope")})
	if apiCode(err) != "NoSuchVersion" {
		t.Fatalf("unknown version err = %v", err)
	}
}

func TestS3UsesInjectedClock(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	s := fakes.NewS3(func() time.Time { return now })
	s.CreateBucket(bucket, false)
	if _, err := putS3(t, s, "k", "x", nil); err != nil {
		t.Fatal(err)
	}
	head, _ := s.HeadObject(t.Context(), &s3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("k")})
	if !head.LastModified.Equal(now) {
		t.Fatalf("LastModified = %v", head.LastModified)
	}
}

func TestS3ListObjectsV2ByPrefix(t *testing.T) {
	t.Parallel()
	s := fakes.NewS3(nil)
	s.CreateBucket(bucket, true)
	for _, k := range []string{"baselines/svc/dev/5-aa.json", "baselines/svc/dev/50-bb.json", "baselines/svc/prod/5-cc.json"} {
		if _, err := putS3(t, s, k, "x", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := putS3(t, s, "baselines/svc/dev/5-aa.json", "y", nil); err != nil { // a second version of a key is still one key
		t.Fatal(err)
	}
	out, err := s.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String("baselines/svc/dev/5-")})
	if err != nil || len(out.Contents) != 1 || aws.ToString(out.Contents[0].Key) != "baselines/svc/dev/5-aa.json" {
		t.Fatalf("list = %+v, %v, want only the 5- key of dev", out, err)
	}
	if _, err := s.ListObjectsV2(t.Context(), &s3.ListObjectsV2Input{Bucket: aws.String("nope")}); err == nil {
		t.Fatal("a bucket that does not exist must fail")
	}
}
