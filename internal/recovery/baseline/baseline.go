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
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// FormatVersion is the baseline document format this build understands.
const FormatVersion = 1

// Typed errors callers distinguish with errors.Is.
var (
	// ErrAlreadyExists means a baseline with different content is already
	// stored for that generation. It is never overwritten. Use errors.As with
	// *AlreadyExistsError to read the hash found.
	ErrAlreadyExists = errors.New("baseline already exists")
	// ErrConcurrentWrite means S3 answered 409 ConditionalRequestConflict: a
	// concurrent write of the same key is in flight and the outcome is unknown.
	// It is retryable: wait and read again (or Put again).
	ErrConcurrentWrite = errors.New("baseline concurrent write in flight")
	// ErrNotFound means no baseline is stored for that generation.
	ErrNotFound = errors.New("baseline not found")
	// ErrIntegrity means the stored bytes are corrupt, do not match the
	// expected hash, or describe another service, stage or generation.
	ErrIntegrity = errors.New("baseline integrity check failed")
	// ErrIncompatible means the document has a format version this build does not know.
	ErrIncompatible = errors.New("baseline format version not supported")
	// ErrInvalidInput means service, stage or generation are not valid; S3 was not touched.
	ErrInvalidInput = errors.New("invalid baseline input")
)

// AlreadyExistsError is returned by Put when the stored baseline differs from
// the one being written. It matches ErrAlreadyExists with errors.Is.
type AlreadyExistsError struct {
	URI         string
	FoundSHA256 string // hash of the object already stored
}

func (e *AlreadyExistsError) Error() string {
	return fmt.Sprintf("%s: %s (stored sha256 %s)", ErrAlreadyExists, e.URI, e.FoundSHA256)
}

// Is makes errors.Is(err, ErrAlreadyExists) true.
func (e *AlreadyExistsError) Is(target error) bool { return target == ErrAlreadyExists }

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
	// Put stores the baseline of one generation. It is idempotent: when the
	// generation already holds the same content (same SHA-256), Put succeeds
	// and returns the existing object's Ref, so a retry after a lost response
	// works. Different content fails with ErrAlreadyExists and changes
	// nothing. A concurrent write in flight fails with ErrConcurrentWrite.
	Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (Ref, error)
	// Get reads one generation. A missing one fails with ErrNotFound. When
	// wantSHA256 is not empty the bytes must match it (ErrIntegrity), checked
	// before parsing. Corrupt JSON or a document whose service, stage or
	// generation differ from the request is ErrIntegrity.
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
	return b, sha256Hex(b), nil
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

// Put implements Baseline. The equality criterion on a retry is the SHA-256 of
// the content, not the ETag (which is not an MD5 with SSE-KMS).
func (s *S3Baseline) Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (ref Ref, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanBaselinePut)
	defer telemetry.EndWith(end, &err)()
	if err := validate(service, stage, generation); err != nil {
		return Ref{}, err
	}
	key := Key(service, stage, generation)
	uri := "s3://" + s.bucket + "/" + key
	body, sum, err := Encode(Doc{Version: FormatVersion, Service: service, Stage: stage, Generation: generation, Snapshot: snap})
	if err != nil {
		return Ref{}, err
	}
	telemetry.Annotate(ctx, telemetry.BaselineInfo{SHA256: sum, Bytes: int64(len(body))})
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:            aws.String(s.bucket),
		Key:               aws.String(key),
		Body:              bytes.NewReader(body),
		ContentType:       aws.String("application/json"),
		IfNoneMatch:       aws.String("*"),
		ChecksumAlgorithm: s3types.ChecksumAlgorithmSha256,
	})
	if err == nil {
		return Ref{URI: uri, SHA256: sum, ETag: cleanETag(out.ETag)}, nil
	}
	switch putFailure(err) {
	case failConflict:
		return Ref{}, fmt.Errorf("%w: %s: %w", ErrConcurrentWrite, uri, err)
	case failExists:
		found, etag, rerr := s.readRaw(ctx, key)
		if rerr != nil {
			return Ref{}, fmt.Errorf("baseline exists but cannot be read back: %w", rerr)
		}
		foundSum := sha256Hex(found)
		if foundSum != sum {
			return Ref{}, &AlreadyExistsError{URI: uri, FoundSHA256: foundSum}
		}
		return Ref{URI: uri, SHA256: sum, ETag: etag}, nil
	}
	return Ref{}, fmt.Errorf("put baseline %s: %w", uri, err)
}

// Get implements Baseline.
func (s *S3Baseline) Get(ctx context.Context, service, stage string, generation int64, wantSHA256 string) (doc Doc, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanBaselineGet)
	defer telemetry.EndWith(end, &err)()
	if err := validate(service, stage, generation); err != nil {
		return Doc{}, err
	}
	key := Key(service, stage, generation)
	uri := "s3://" + s.bucket + "/" + key
	b, _, err := s.readRaw(ctx, key)
	if err != nil {
		return Doc{}, err
	}
	telemetry.Annotate(ctx, telemetry.BaselineInfo{SHA256: sha256Hex(b), Bytes: int64(len(b))})
	if wantSHA256 != "" && sha256Hex(b) != wantSHA256 {
		return Doc{}, fmt.Errorf("%w: hash mismatch: %s", ErrIntegrity, uri)
	}
	var d Doc
	if err := json.Unmarshal(b, &d); err != nil {
		return Doc{}, fmt.Errorf("%w: decode %s: %w", ErrIntegrity, uri, err)
	}
	if d.Version != FormatVersion {
		return Doc{}, fmt.Errorf("%w: %s has version %d", ErrIncompatible, uri, d.Version)
	}
	if d.Service != service || d.Stage != stage || d.Generation != generation {
		return Doc{}, fmt.Errorf("%w: %s holds %s/%s/%d", ErrIntegrity, uri, d.Service, d.Stage, d.Generation)
	}
	return d, nil
}

// readRaw returns the bytes and clean ETag of an object; a missing one is ErrNotFound.
func (s *S3Baseline) readRaw(ctx context.Context, key string) ([]byte, string, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		if isNotFound(err) {
			return nil, "", fmt.Errorf("%w: s3://%s/%s", ErrNotFound, s.bucket, key)
		}
		return nil, "", fmt.Errorf("get baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	defer func() { _ = out.Body.Close() }()
	b, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, "", fmt.Errorf("read baseline s3://%s/%s: %w", s.bucket, key, err)
	}
	return b, cleanETag(out.ETag), nil
}

func validate(service, stage string, generation int64) error {
	for name, v := range map[string]string{"service": service, "stage": stage} {
		if v == "" || strings.Contains(v, "/") || strings.Contains(v, "..") || strings.Contains(v, "#") ||
			strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return fmt.Errorf("%w: %s %q", ErrInvalidInput, name, v)
		}
	}
	if generation < 1 {
		return fmt.Errorf("%w: generation %d must be >= 1", ErrInvalidInput, generation)
	}
	return nil
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func cleanETag(e *string) string { return strings.Trim(aws.ToString(e), `"`) }

type failKind int

const (
	failOther failKind = iota
	failExists
	failConflict
)

// putFailure tells 412 (object exists) from 409 (concurrent write in flight).
func putFailure(err error) failKind {
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return failOther
	}
	switch ae.ErrorCode() {
	case "PreconditionFailed":
		return failExists
	case "ConditionalRequestConflict":
		return failConflict
	}
	return failOther
}

func isNotFound(err error) bool {
	var nsk *s3types.NoSuchKey
	if errors.As(err, &nsk) {
		return true
	}
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "NoSuchKey" || ae.ErrorCode() == "NotFound")
}
