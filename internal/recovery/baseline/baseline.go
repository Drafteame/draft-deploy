package baseline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// FormatVersion is the baseline document format this build understands.
const FormatVersion = 1

// Typed errors callers distinguish with errors.Is.
var (
	// ErrAlreadyExists means a baseline for that generation is already stored.
	// It is never overwritten; the stored one stays as it was.
	ErrAlreadyExists = errors.New("baseline already exists")
	// ErrNotFound means no baseline is stored for that generation.
	ErrNotFound = errors.New("baseline not found")
	// ErrIntegrity means the stored bytes do not match the expected hash.
	ErrIntegrity = errors.New("baseline hash mismatch")
	// ErrIncompatible means the document has a format version this build does not know.
	ErrIncompatible = errors.New("baseline format version not supported")
)

// Doc is the baseline document: enough to rebuild the state of every function.
type Doc struct {
	Version    int            `json:"version"`
	Service    string         `json:"service"`
	Stage      string         `json:"stage"`
	Generation int64          `json:"generation"`
	Snapshot   model.Snapshot `json:"snapshot"`
}

// Ref points at a stored baseline.
type Ref struct {
	URI    string // s3://<bucket>/baselines/<service>/<stage>/<generation>.json
	SHA256 string // hex SHA-256 of the stored bytes
	ETag   string // S3 ETag of the stored object, when S3 returned one
}

// Baseline stores and reads baselines.
type Baseline interface {
	// Put stores the baseline of one generation. A second Put of the same
	// generation fails with ErrAlreadyExists and changes nothing.
	Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (Ref, error)
	// Get reads one generation. A missing one fails with ErrNotFound. When
	// wantSHA256 is not empty the bytes must match it (ErrIntegrity).
	Get(ctx context.Context, service, stage string, generation int64, wantSHA256 string) (Doc, error)
}

// Key returns baselines/<service>/<stage>/<generation>.json.
func Key(service, stage string, generation int64) string {
	return fmt.Sprintf("baselines/%s/%s/%d.json", service, stage, generation)
}

// Encode returns the canonical bytes of a document and their hex SHA-256.
// encoding/json sorts map keys and prints whole numbers without decimals.
func Encode(d Doc) ([]byte, string, error) {
	b, err := json.Marshal(d)
	if err != nil {
		return nil, "", fmt.Errorf("encode baseline: %w", err)
	}
	sum := sha256.Sum256(b)
	return b, hex.EncodeToString(sum[:]), nil
}

// S3Baseline is the S3 implementation of Baseline.
type S3Baseline struct {
	client awsapi.S3
	bucket string
}

var _ Baseline = (*S3Baseline)(nil)

// NewS3 returns a Baseline that stores documents in bucket.
func NewS3(client awsapi.S3, bucket string) *S3Baseline {
	return &S3Baseline{client: client, bucket: bucket}
}

// Put implements Baseline.
func (s *S3Baseline) Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (Ref, error) {
	key := Key(service, stage, generation)
	body, sum, err := Encode(Doc{Version: FormatVersion, Service: service, Stage: stage, Generation: generation, Snapshot: snap})
	if err != nil {
		return Ref{}, err
	}
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(s.bucket),
		Key:               aws.String(key),
		Body:              bytes.NewReader(body),
		ContentType:       aws.String("application/json"),
		IfNoneMatch:       aws.String("*"),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		if isPreconditionFailed(err) {
			return Ref{}, fmt.Errorf("%w: s3://%s/%s", ErrAlreadyExists, s.bucket, key)
		}
		return Ref{}, fmt.Errorf("put baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	return Ref{URI: "s3://" + s.bucket + "/" + key, SHA256: sum, ETag: strings.Trim(aws.ToString(out.ETag), `"`)}, nil
}

// Get implements Baseline.
func (s *S3Baseline) Get(ctx context.Context, service, stage string, generation int64, wantSHA256 string) (Doc, error) {
	key := Key(service, stage, generation)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return Doc{}, fmt.Errorf("%w: s3://%s/%s", ErrNotFound, s.bucket, key)
		}
		return Doc{}, fmt.Errorf("get baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return Doc{}, fmt.Errorf("read baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	sum := sha256.Sum256(b)
	if wantSHA256 != "" && hex.EncodeToString(sum[:]) != wantSHA256 {
		return Doc{}, fmt.Errorf("%w: s3://%s/%s", ErrIntegrity, s.bucket, key)
	}
	var d Doc
	if err := json.Unmarshal(b, &d); err != nil {
		return Doc{}, fmt.Errorf("decode baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	if d.Version != FormatVersion {
		return Doc{}, fmt.Errorf("%w: got %d", ErrIncompatible, d.Version)
	}
	return d, nil
}

func isPreconditionFailed(err error) bool {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return false
	}
	// 412 when the object exists; 409 when a concurrent write to the same key is in flight.
	return ae.ErrorCode() == "PreconditionFailed" || ae.ErrorCode() == "ConditionalRequestConflict"
}

func isNotFound(err error) bool {
	var nsk *s3types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NotFound")
}
