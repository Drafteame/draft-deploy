package pkgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// ManifestFile is the manifest object name inside a package prefix.
const ManifestFile = "manifest.json"

// Store reads and writes packages in one bucket.
type Store struct {
	s3     awsapi.S3
	bucket string
}

// New returns a Store over bucket.
func New(c awsapi.S3, bucket string) *Store { return &Store{s3: c, bucket: bucket} }

// Prefix returns packages/<service>/<stage>/<hash>.
func Prefix(service, stage, hash string) string {
	return path.Join("packages", service, stage, hash)
}

// ZipKey returns the object key of one function's ZIP.
func ZipKey(service, stage, hash, fn string) string {
	return path.Join(Prefix(service, stage, hash), fn+".zip")
}

// ManifestKey returns the object key of the manifest.
func ManifestKey(service, stage, hash string) string {
	return path.Join(Prefix(service, stage, hash), ManifestFile)
}

// URI returns s3://bucket/key.
func (s *Store) URI(key string) string { return "s3://" + s.bucket + "/" + key }

// Upload writes the ZIPs (keyed by function key) and then the manifest.
// The manifest goes last: its presence means the package is complete. Every
// object uses If-None-Match: *, and an already existing object (precondition
// failed) counts as success, so re-uploading a package is idempotent. The
// manifest must already carry its Hash and ZipKeys. It returns the manifest key.
func (s *Store) Upload(ctx context.Context, m model.Manifest, zips map[string][]byte) (string, error) {
	for _, fn := range slices.Sorted(maps.Keys(m.Functions)) {
		data, ok := zips[fn]
		if !ok {
			return "", fmt.Errorf("no zip for function %q", fn)
		}
		if err := s.putOnce(ctx, m.Functions[fn].ZipKey, "application/zip", data); err != nil {
			return "", fmt.Errorf("uploading zip of %s: %w", fn, err)
		}
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encoding manifest: %w", err)
	}
	key := ManifestKey(m.Service, m.Stage, m.Hash)
	if err := s.putOnce(ctx, key, "application/json", body); err != nil {
		return "", fmt.Errorf("uploading manifest: %w", err)
	}
	return key, nil
}

func (s *Store) putOnce(ctx context.Context, key, contentType string, data []byte) error {
	_, err := s.s3.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(s.bucket),
		Key:         aws.String(key),
		Body:        bytes.NewReader(data),
		ContentType: aws.String(contentType),
		IfNoneMatch: aws.String("*"),
	})
	if err != nil && !isPreconditionFailed(err) {
		return err
	}
	return nil
}

func isPreconditionFailed(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && ae.ErrorCode() == "PreconditionFailed"
}
