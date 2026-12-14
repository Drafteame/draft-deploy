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
	"regexp"
	"strconv"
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
	// ErrConcurrentWrite means S3 answered 409 ConditionalRequestConflict: a
	// concurrent write of the same key is in flight and the outcome is unknown.
	// It is retryable: wait and read again (or Put again).
	ErrConcurrentWrite = errors.New("baseline concurrent write in flight")
	// ErrNotFound means no baseline is stored at that key.
	ErrNotFound = errors.New("baseline not found")
	// ErrIntegrity means the stored bytes are corrupt, do not match the
	// expected hash, or describe another service, stage or generation than the
	// key that led to them (or the Ref's key and hash disagree).
	ErrIntegrity = errors.New("baseline integrity check failed")
	// ErrIncompatible means the document has a format version this build does not know.
	ErrIncompatible = errors.New("baseline format version not supported")
	// ErrInvalidInput means service, stage, generation or the Ref (URI or hash)
	// are not valid, including a legacy "<generation>.json" key; S3 was not touched.
	ErrInvalidInput = errors.New("invalid baseline input")
)

// Doc is the baseline document: enough to rebuild the state of every function.
type Doc struct {
	Version    int            `json:"version"`
	Service    string         `json:"service"`
	Stage      string         `json:"stage"`
	Generation int64          `json:"generation"`
	Snapshot   model.Snapshot `json:"snapshot"`
}

// Ref points at a stored baseline. It is exactly what the close writes to
// STATE (baselineRef = URI, baselineSha256 = SHA256) and what every reader
// passes back to Get.
type Ref struct {
	// URI is s3://<bucket>/baselines/<service>/<stage>/<generation>-<sha256>.json.
	// The key is content-addressed: it contains the SHA-256 of the bytes.
	URI    string
	SHA256 string // hex SHA-256 of the stored bytes (also inside the key)
	ETag   string // S3 ETag of the stored object, when S3 returned one
}

// Baseline stores and reads baselines.
type Baseline interface {
	// Put stores the baseline of one generation at the key derived from the
	// generation AND the SHA-256 of the content (contract-13). It never
	// overwrites (If-None-Match: *) and it never collides: the same content is
	// the same key, so a retry after a lost response (or after a failed close)
	// succeeds and returns the existing object's Ref; other content goes to
	// another key, so an orphan left by a failed close never blocks a later
	// close of the same generation. A concurrent write in flight fails with
	// ErrConcurrentWrite. Hand the returned Ref to the close (S5): it is the
	// only way to locate the baseline later.
	Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (Ref, error)
	// Get reads the baseline that ref (taken from STATE: baselineRef and
	// baselineSha256) points to. Nobody builds the key from a generation. ref.SHA256
	// is mandatory: an empty or malformed one is ErrInvalidInput, so a reader
	// cannot skip the check. The key must be a content-addressed key of this
	// service and stage in this store's bucket and its embedded hash must equal
	// ref.SHA256 (ErrIntegrity otherwise); the bytes must hash to ref.SHA256
	// (ErrIntegrity), checked before parsing. A missing object is ErrNotFound.
	// Corrupt JSON, or a document whose service, stage or generation differ
	// from the key, is ErrIntegrity. The caller compares Doc.Generation with the
	// generation it expects (STATE.generation for the current baseline).
	Get(ctx context.Context, service, stage string, ref Ref) (Doc, error)
}

// Finder locates the baseline of a generation that is NOT the current one (so
// STATE has no Ref for it): `revert` reads it by the generation number.
type Finder interface {
	// Find lists the objects under baselines/<service>/<stage>/<generation>- and returns the
	// Ref of the only one. ErrNotFound when there is none; ErrAmbiguous (naming every key)
	// when there are several: a close that failed after its Put leaves an object nobody
	// references, and which of the two is the real one cannot be guessed.
	Find(ctx context.Context, service, stage string, generation int64) (Ref, error)
}

// ErrAmbiguous means more than one baseline object exists for one generation.
var ErrAmbiguous = errors.New("more than one baseline for the generation")

// Key returns baselines/<service>/<stage>/<generation>-<sha256>.json, where
// sha256 is the hex SHA-256 of the document bytes (see Encode).
func Key(service, stage string, generation int64, sha256Hex string) string {
	return fmt.Sprintf("baselines/%s/%s/%d-%s.json", service, stage, generation, sha256Hex)
}

// Locator is a parsed baseline URI.
type Locator struct {
	Bucket     string
	Key        string
	Service    string
	Stage      string
	Generation int64
	SHA256     string
}

var keyPattern = regexp.MustCompile(`^baselines/([^/]+)/([^/]+)/([1-9][0-9]*)-([0-9a-f]{64})\.json$`)

var bucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

var legacyKeyPattern = regexp.MustCompile(`^baselines/[^/]+/[^/]+/[0-9]+\.json$`)

// ParseURI splits a baselineRef into bucket, key, service, stage, generation and
// hash. It fails with ErrInvalidInput for anything that is not a
// content-addressed baseline URI; the old "<generation>.json" key (before
// contract-13) is rejected explicitly: no reader exists for it (see CONTRACTS.md).
func ParseURI(uri string) (Locator, error) {
	rest, ok := strings.CutPrefix(uri, "s3://")
	if !ok {
		return Locator{}, fmt.Errorf("%w: baseline ref %q is not an s3:// URI", ErrInvalidInput, uri)
	}
	bucket, key, ok := strings.Cut(rest, "/")
	if !ok || bucket == "" {
		return Locator{}, fmt.Errorf("%w: baseline ref %q has no bucket or key", ErrInvalidInput, uri)
	}
	m := keyPattern.FindStringSubmatch(key)
	if m == nil {
		if legacyKeyPattern.MatchString(key) {
			return Locator{}, fmt.Errorf("%w: %q is a legacy baseline key (<generation>.json), not supported since contract-13", ErrInvalidInput, uri)
		}
		return Locator{}, fmt.Errorf("%w: %q is not a baseline key", ErrInvalidInput, uri)
	}
	gen, err := strconv.ParseInt(m[3], 10, 64)
	if err != nil {
		return Locator{}, fmt.Errorf("%w: generation in %q: %w", ErrInvalidInput, uri, err)
	}
	if !bucketPattern.MatchString(bucket) {
		return Locator{}, fmt.Errorf("%w: %q has an invalid bucket name", ErrInvalidInput, uri)
	}
	if err := validate(m[1], m[2], gen); err != nil {
		return Locator{}, fmt.Errorf("baseline ref %q: %w", uri, err)
	}
	return Locator{Bucket: bucket, Key: key, Service: m[1], Stage: m[2], Generation: gen, SHA256: m[4]}, nil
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

var (
	_ Baseline = (*S3Baseline)(nil)
	_ Finder   = (*S3Baseline)(nil)
)

// NewS3 returns a Baseline that stores documents in bucket.
func NewS3(client awsapi.S3, bucket string) *S3Baseline {
	return &S3Baseline{client: client, bucket: bucket}
}

// Put implements Baseline. The key carries the SHA-256 of the content, so an
// existing object at the key is the same content by construction; the bytes
// are read back and hashed anyway, because the name alone proves nothing.
func (s *S3Baseline) Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (ref Ref, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanBaselinePut)
	defer telemetry.EndWith(end, &err)()
	if err := validate(service, stage, generation); err != nil {
		return Ref{}, err
	}
	body, sum, err := Encode(Doc{Version: FormatVersion, Service: service, Stage: stage, Generation: generation, Snapshot: snap})
	if err != nil {
		return Ref{}, err
	}
	telemetry.Annotate(ctx, telemetry.BaselineInfo{SHA256: sum, Bytes: int64(len(body))})
	key := Key(service, stage, generation, sum)
	uri := "s3://" + s.bucket + "/" + key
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
		if foundSum := sha256Hex(found); foundSum != sum {
			// Same name, other bytes: the object was altered or is corrupt. Never overwritten.
			return Ref{}, fmt.Errorf("%w: %s does not hash to its own name (found sha256 %s)", ErrIntegrity, uri, foundSum)
		}
		return Ref{URI: uri, SHA256: sum, ETag: etag}, nil
	}
	return Ref{}, fmt.Errorf("put baseline %s: %w", uri, err)
}

// Get implements Baseline.
func (s *S3Baseline) Get(ctx context.Context, service, stage string, ref Ref) (doc Doc, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanBaselineGet)
	defer telemetry.EndWith(end, &err)()
	if err := validate(service, stage, 1); err != nil {
		return Doc{}, err
	}
	if !sha256Pattern.MatchString(ref.SHA256) {
		return Doc{}, fmt.Errorf("%w: the baseline hash (STATE.baselineSha256) is required and must be 64 hex characters", ErrInvalidInput)
	}
	loc, err := ParseURI(ref.URI)
	if err != nil {
		return Doc{}, err
	}
	if loc.Bucket != s.bucket {
		return Doc{}, fmt.Errorf("%w: %q is not in bucket %q", ErrInvalidInput, ref.URI, s.bucket)
	}
	if loc.Service != service || loc.Stage != stage {
		return Doc{}, fmt.Errorf("%w: %s belongs to %s/%s, not %s/%s", ErrIntegrity, ref.URI, loc.Service, loc.Stage, service, stage)
	}
	if loc.SHA256 != ref.SHA256 {
		return Doc{}, fmt.Errorf("%w: key hash %s differs from the expected hash %s: %s", ErrIntegrity, loc.SHA256, ref.SHA256, ref.URI)
	}
	b, _, err := s.readRaw(ctx, loc.Key)
	if err != nil {
		return Doc{}, err
	}
	telemetry.Annotate(ctx, telemetry.BaselineInfo{SHA256: sha256Hex(b), Bytes: int64(len(b))})
	if sha256Hex(b) != ref.SHA256 {
		return Doc{}, fmt.Errorf("%w: hash mismatch: %s", ErrIntegrity, ref.URI)
	}
	var d Doc
	if err := json.Unmarshal(b, &d); err != nil {
		return Doc{}, fmt.Errorf("%w: decode %s: %w", ErrIntegrity, ref.URI, err)
	}
	if d.Version != FormatVersion {
		return Doc{}, fmt.Errorf("%w: %s has version %d", ErrIncompatible, ref.URI, d.Version)
	}
	if d.Service != service || d.Stage != stage || d.Generation != loc.Generation {
		return Doc{}, fmt.Errorf("%w: %s holds %s/%s/%d", ErrIntegrity, ref.URI, d.Service, d.Stage, d.Generation)
	}
	return d, nil
}

// Find implements Finder. The prefix ends in "-": generation 5 never matches 50-...
// It needs a client that can list (the production *s3.Client can).
func (s *S3Baseline) Find(ctx context.Context, service, stage string, generation int64) (Ref, error) {
	if err := validate(service, stage, generation); err != nil {
		return Ref{}, err
	}
	lister, ok := s.client.(awsapi.S3Lister)
	if !ok {
		return Ref{}, fmt.Errorf("%w: the S3 client of this baseline cannot list objects", ErrInvalidInput)
	}
	prefix := fmt.Sprintf("baselines/%s/%s/%d-", service, stage, generation)
	var keys []string
	var token *string
	for {
		out, err := lister.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix), ContinuationToken: token})
		if err != nil {
			return Ref{}, fmt.Errorf("list baselines %s: %w", prefix, err)
		}
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
		if !aws.ToBool(out.IsTruncated) || out.NextContinuationToken == nil {
			break
		}
		token = out.NextContinuationToken
	}
	switch len(keys) {
	case 0:
		return Ref{}, fmt.Errorf("%w: no baseline of generation %d under s3://%s/%s", ErrNotFound, generation, s.bucket, prefix)
	case 1:
		uri := "s3://" + s.bucket + "/" + keys[0]
		loc, err := ParseURI(uri)
		if err != nil {
			return Ref{}, err
		}
		return Ref{URI: uri, SHA256: loc.SHA256}, nil
	}
	return Ref{}, fmt.Errorf("%w: generation %d has %d objects (%s): one of them is the leftover of a close that failed; remove the unreferenced one(s) or use --to-generation of a neighbouring generation", ErrAmbiguous, generation, len(keys), strings.Join(keys, ", "))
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

var sha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
