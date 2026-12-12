package fakes

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // ETags are MD5 in S3; this is not a security use.
	"fmt"
	"hash/fnv"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// S3Object is one stored version of an object, as returned by S3.Versions.
type S3Object struct {
	VersionID    string
	ETag         string
	Body         []byte
	Metadata     map[string]string
	ContentType  string
	LastModified time.Time
}

type bucketState struct {
	versioned bool
	objects   map[string][]S3Object // oldest first; the last one is current
}

// S3 is an in-memory fake of awsapi.S3 with optional bucket versioning and the
// conditional writes the package store relies on (If-None-Match: *, If-Match).
type S3 struct {
	mu      sync.Mutex
	clock   func() time.Time
	buckets map[string]*bucketState
}

// NewS3 returns a fake with no buckets. A nil clock uses time.Now.
func NewS3(clock func() time.Time) *S3 {
	if clock == nil {
		clock = time.Now
	}
	return &S3{clock: clock, buckets: map[string]*bucketState{}}
}

// CreateBucket creates a bucket, with versioning enabled or not.
func (s *S3) CreateBucket(name string, versioned bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buckets[name] = &bucketState{versioned: versioned, objects: map[string][]S3Object{}}
}

// Versions returns every stored version of a key, oldest first (a single
// element in an unversioned bucket).
func (s *S3) Versions(bucket, key string) []S3Object {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[bucket]
	if !ok {
		return nil
	}
	return append([]S3Object(nil), b.objects[key]...)
}

// ObjectCount returns the number of keys that hold at least one version in a
// bucket (0 for an unknown bucket). Tests that cannot compute a content-addressed
// key in advance use it to assert "nothing was written".
func (s *S3) ObjectCount(bucket string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.buckets[bucket]
	if !ok {
		return 0
	}
	n := 0
	for _, v := range b.objects {
		if len(v) > 0 {
			n++
		}
	}
	return n
}

func apiError(code, msg string) error {
	return &smithy.GenericAPIError{Code: code, Message: msg, Fault: smithy.FaultClient}
}

func (s *S3) bucket(name *string) (*bucketState, error) {
	b, ok := s.buckets[aws.ToString(name)]
	if !ok {
		return nil, &types.NoSuchBucket{Message: aws.String("The specified bucket does not exist")}
	}
	return b, nil
}

func (b *bucketState) find(key string, versionID *string) (S3Object, bool, error) {
	vs := b.objects[key]
	if versionID == nil {
		if len(vs) == 0 {
			return S3Object{}, false, nil
		}
		return vs[len(vs)-1], true, nil
	}
	for _, v := range vs {
		if v.VersionID == *versionID {
			return v, true, nil
		}
	}
	if len(vs) == 0 {
		return S3Object{}, false, nil
	}
	return S3Object{}, false, apiError("NoSuchVersion", "The specified version does not exist.")
}

// PutObject implements awsapi.S3. IfNoneMatch "*" fails with PreconditionFailed
// when the key exists; IfMatch fails when the current ETag differs.
func (s *S3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	var body []byte
	if in.Body != nil {
		var err error
		if body, err = io.ReadAll(in.Body); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	key := aws.ToString(in.Key)
	cur, exists, _ := b.find(key, nil)
	if in.IfNoneMatch != nil && *in.IfNoneMatch == "*" && exists {
		return nil, apiError("PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	}
	if in.IfMatch != nil {
		if !exists {
			return nil, &types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
		}
		if *in.IfMatch != cur.ETag {
			return nil, apiError("PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
		}
	}
	obj := S3Object{
		ETag:         fmt.Sprintf(`"%x"`, md5.Sum(body)), //nolint:gosec // see import
		Body:         body,
		Metadata:     copyTags(in.Metadata),
		ContentType:  aws.ToString(in.ContentType),
		LastModified: s.clock(),
	}
	out := &s3.PutObjectOutput{ETag: aws.String(obj.ETag)}
	if b.versioned {
		// Derived from the key and its version count, not from a counter shared by every key: writers that put in
		// parallel (pkgstore.Upload) must leave the same version ids whatever the order of their calls.
		h := fnv.New32a()
		_, _ = h.Write([]byte(key))
		obj.VersionID = fmt.Sprintf("v%08x.%03d", h.Sum32(), len(b.objects[key])+1)
		out.VersionId = aws.String(obj.VersionID)
		b.objects[key] = append(b.objects[key], obj)
	} else {
		b.objects[key] = []S3Object{obj}
	}
	return out, nil
}

func (s *S3) lookup(bucket, key *string, versionID *string, missing error) (S3Object, error) {
	b, err := s.bucket(bucket)
	if err != nil {
		return S3Object{}, err
	}
	obj, ok, err := b.find(aws.ToString(key), versionID)
	if err != nil {
		return S3Object{}, err
	}
	if !ok {
		return S3Object{}, missing
	}
	return obj, nil
}

func checkReadConditions(obj S3Object, ifMatch, ifNoneMatch *string) error {
	if ifMatch != nil && *ifMatch != obj.ETag {
		return apiError("PreconditionFailed", "At least one of the pre-conditions you specified did not hold")
	}
	if ifNoneMatch != nil && *ifNoneMatch == obj.ETag {
		return apiError("NotModified", "Not Modified")
	}
	return nil
}

// GetObject implements awsapi.S3.
func (s *S3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, err := s.lookup(in.Bucket, in.Key, in.VersionId, &types.NoSuchKey{Message: aws.String("The specified key does not exist.")})
	if err != nil {
		return nil, err
	}
	if err := checkReadConditions(obj, in.IfMatch, in.IfNoneMatch); err != nil {
		return nil, err
	}
	out := &s3.GetObjectOutput{
		Body:          io.NopCloser(bytes.NewReader(obj.Body)),
		ContentLength: aws.Int64(int64(len(obj.Body))),
		ContentType:   aws.String(obj.ContentType),
		ETag:          aws.String(obj.ETag),
		LastModified:  aws.Time(obj.LastModified),
		Metadata:      copyTags(obj.Metadata),
	}
	if obj.VersionID != "" {
		out.VersionId = aws.String(obj.VersionID)
	}
	return out, nil
}

// HeadObject implements awsapi.S3.
func (s *S3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	obj, err := s.lookup(in.Bucket, in.Key, in.VersionId, &types.NotFound{Message: aws.String("Not Found")})
	if err != nil {
		return nil, err
	}
	if err := checkReadConditions(obj, in.IfMatch, in.IfNoneMatch); err != nil {
		return nil, err
	}
	out := &s3.HeadObjectOutput{
		ContentLength: aws.Int64(int64(len(obj.Body))),
		ContentType:   aws.String(obj.ContentType),
		ETag:          aws.String(obj.ETag),
		LastModified:  aws.Time(obj.LastModified),
		Metadata:      copyTags(obj.Metadata),
	}
	if obj.VersionID != "" {
		out.VersionId = aws.String(obj.VersionID)
	}
	return out, nil
}

// ListObjectsV2 implements awsapi.S3Lister: the keys with the prefix, sorted, in one page.
func (s *S3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.bucket(in.Bucket)
	if err != nil {
		return nil, err
	}
	var keys []string
	for k, v := range b.objects {
		if len(v) > 0 && strings.HasPrefix(k, aws.ToString(in.Prefix)) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{KeyCount: aws.Int32(int32(len(keys)))}
	for _, k := range keys {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}
