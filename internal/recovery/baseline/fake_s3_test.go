package baseline

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // S3 ETags are MD5; this is a test fake.
	"encoding/hex"
	"errors"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// fakeS3 is a minimal in-memory S3 that honors If-None-Match: * and keeps
// every written version of a key.
type fakeS3 struct {
	mu       sync.Mutex
	versions map[string][][]byte
	etags    map[string][]string
	puts     int
	gets     []string // keys read, in order
	// conflict makes a conditional PutObject answer 409 ConditionalRequestConflict.
	conflict bool
	// loseResponse applies the write but returns an error, like a lost response.
	loseResponse bool
}

func newFakeS3() *fakeS3 {
	return &fakeS3{versions: map[string][][]byte{}, etags: map[string][]string{}}
}

func (f *fakeS3) PutObject(ctx context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	key := aws.ToString(in.Bucket) + "/" + aws.ToString(in.Key)
	if f.conflict {
		return nil, &smithy.GenericAPIError{Code: "ConditionalRequestConflict", Message: "A conflicting operation is in progress"}
	}
	if aws.ToString(in.IfNoneMatch) == "*" && len(f.versions[key]) > 0 {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: "At least one of the pre-conditions you specified did not hold"}
	}
	sum := md5.Sum(body) //nolint:gosec // test fake
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	f.versions[key] = append(f.versions[key], body)
	f.etags[key] = append(f.etags[key], etag)
	if f.loseResponse {
		return nil, errors.New("connection reset by peer")
	}
	return &s3.PutObjectOutput{ETag: aws.String(etag)}, nil
}

func (f *fakeS3) GetObject(ctx context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := aws.ToString(in.Bucket) + "/" + aws.ToString(in.Key)
	f.gets = append(f.gets, aws.ToString(in.Key))
	vs := f.versions[key]
	if len(vs) == 0 {
		return nil, &s3types.NoSuchKey{}
	}
	et := f.etags[key]
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(vs[len(vs)-1])), ETag: aws.String(et[len(et)-1])}, nil
}

func (f *fakeS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, &s3types.NotFound{}
}

// stored returns every version written under bucket/key, oldest first.
func (f *fakeS3) stored(bucket, key string) [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.versions[bucket+"/"+key]
}

// objects returns the number of distinct keys that hold at least one version.
func (f *fakeS3) objects() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, v := range f.versions {
		if len(v) > 0 {
			n++
		}
	}
	return n
}

// readKeys returns the keys GetObject was called with.
func (f *fakeS3) readKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gets...)
}

// ListObjectsV2 lists the keys of the bucket under the prefix, sorted, in one page.
func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var keys []string
	for k, v := range f.versions {
		if bucket, key, _ := strings.Cut(k, "/"); bucket == aws.ToString(in.Bucket) && len(v) > 0 && strings.HasPrefix(key, aws.ToString(in.Prefix)) {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	out := &s3.ListObjectsV2Output{}
	for _, k := range keys {
		out.Contents = append(out.Contents, s3types.Object{Key: aws.String(k)})
	}
	return out, nil
}
