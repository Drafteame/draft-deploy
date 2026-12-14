// Package s3fake is an in-memory awsapi.S3 for tests. It honours
// If-None-Match: * on PutObject like the real service.
package s3fake

import (
	"bytes"
	"context"
	"io"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
)

// S3 is an in-memory bucket (bucket name is ignored).
type S3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	puts int
	// FailPut, if set, is consulted before each PutObject (call number from 1)
	// and may return an error to inject.
	FailPut func(call int, key string) error
}

// Puts returns the number of PutObject calls, including rejected ones.
func (f *S3) Puts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.puts
}

// New returns an empty fake.
func New() *S3 { return &S3{objs: map[string][]byte{}} }

// Len returns the number of stored objects.
func (f *S3) Len() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objs)
}

// Object returns a stored object.
func (f *S3) Object(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	b, ok := f.objs[key]
	return b, ok
}

// PutObject stores the body; with IfNoneMatch "*" it fails if the key exists.
func (f *S3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	key := *in.Key
	if f.FailPut != nil {
		if err := f.FailPut(f.puts, key); err != nil {
			return nil, err
		}
	}
	if in.IfNoneMatch != nil && *in.IfNoneMatch == "*" {
		if _, ok := f.objs[key]; ok {
			return nil, &smithy.GenericAPIError{Code: "PreconditionFailed", Message: "exists"}
		}
	}
	data, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.objs[key] = data
	return &s3.PutObjectOutput{}, nil
}

// GetObject returns a stored object or NoSuchKey.
func (f *S3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	b, ok := f.Object(*in.Key)
	if !ok {
		return nil, &smithy.GenericAPIError{Code: "NoSuchKey", Message: "missing"}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b))}, nil
}

// HeadObject reports existence or NotFound.
func (f *S3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if _, ok := f.Object(*in.Key); !ok {
		return nil, &smithy.GenericAPIError{Code: "NotFound", Message: "missing"}
	}
	return &s3.HeadObjectOutput{}, nil
}

// Keys returns the stored keys.
func (f *S3) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.objs))
	for k := range f.objs {
		keys = append(keys, k)
	}
	return keys
}
