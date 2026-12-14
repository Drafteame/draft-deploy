package pkgstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Limits on what Verify accepts from the (untrusted) bucket.
const (
	// MaxManifestBytes is the largest manifest Verify reads.
	MaxManifestBytes = 1 << 20
	// MaxFunctions is the largest number of functions a manifest may declare.
	MaxFunctions = 256
	// DefaultMaxZipBytes is the default cap on one ZIP (250 MiB).
	DefaultMaxZipBytes int64 = 250 << 20
)

// Typed verification failures; test with errors.Is.
var (
	// ErrPackageIncomplete: the manifest is missing. It is uploaded last, so
	// the package was never finished (or is not there).
	ErrPackageIncomplete = errors.New("package incomplete: manifest not found")
	// ErrManifestTampered: the manifest is unreadable, too big, or does not
	// match the hash in its prefix.
	ErrManifestTampered = errors.New("manifest does not match package hash")
	// ErrManifestVersion: the manifest format is not understood by this build.
	ErrManifestVersion = errors.New("unsupported manifest version")
	// ErrZipKeyOutsidePrefix: a zipKey points outside the package prefix.
	ErrZipKeyOutsidePrefix = errors.New("zipKey outside package prefix")
	// ErrZipMissing: a ZIP listed in the manifest does not exist.
	ErrZipMissing = errors.New("package zip missing")
	// ErrZipTampered: a ZIP's bytes do not match its manifest sha256.
	ErrZipTampered = errors.New("package zip does not match manifest sha256")
	// ErrVersionIDMissing: S3 returned no VersionId (bucket not versioned), so
	// the verified bytes cannot be pinned for Lambda.
	ErrVersionIDMissing = errors.New("object has no version id: bucket versioning required")
	// ErrManifestIdentity: the manifest is for another account or region than
	// the expected ones.
	ErrManifestIdentity = errors.New("manifest account or region differs from expected")
	// ErrZipTooLarge: a ZIP exceeds the size cap (see WithMaxZipBytes).
	ErrZipTooLarge = errors.New("package zip exceeds size cap")
)

// VerifyOption tunes Verify.
type VerifyOption func(*verifyConfig)

type verifyConfig struct{ maxZip int64 }

// WithMaxZipBytes sets the largest ZIP Verify accepts (default DefaultMaxZipBytes).
func WithMaxZipBytes(n int64) VerifyOption { return func(c *verifyConfig) { c.maxZip = n } }

var hashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// VerifiedZip is one ZIP that was read and hashed. Pass Key and VersionID to
// Lambda (S3Key, S3ObjectVersion) so it reads exactly the verified bytes.
type VerifiedZip struct {
	Key       string
	VersionID string
	SHA256    string
	Size      int64
}

// VerifiedPackage is the result of a successful Verify.
type VerifiedPackage struct {
	Manifest          model.Manifest
	ManifestKey       string
	ManifestVersionID string
	// Zips is keyed by function key.
	Zips map[string]VerifiedZip
}

// Verify checks that packages/<service>/<stage>/<hash> is complete and
// untampered: the manifest exists, its identity (service, stage, account,
// region, hash) matches, its recomputed hash equals hash, and every ZIP's
// sha256 (streamed, never held in memory) equals the manifest's.
//
// account and region are the EXPECTED ones (G1 gets them from STS/config) and
// must be non-empty: an empty value is an input error, never "skip the check".
//
// TOCTOU: each object's VersionId comes from the same GetObject that supplied
// the hashed bytes, so VersionID names exactly the verified content. Deploy
// code must pass it as S3ObjectVersion; reading by key alone would let a
// later overwrite slip in. Verify only reads and never compiles anything.
//
// Error classification: a body that fails mid-read (network cut) returns the
// read error untyped, never ErrZipTampered, so callers can retry. If the body
// ends cleanly the sha256 decides, even when ContentLength disagrees. ZIPs
// larger than the cap give ErrZipTooLarge (by ContentLength without reading,
// or after reading cap+1 bytes).
//
// Telemetry: Verify opens recovery.package.fetch under ctx. It carries
// package.hash (once the hash is known to be well formed),
// package.bytes (total size of the verified ZIPs) and package.files (their
// count; on failure, those verified before it), plus the package.verified
// event on success. A failure sets error.class.
//
// Note: without s3:ListBucket on the role, S3 answers AccessDenied instead of
// NoSuchKey for absent keys, so an incomplete package shows up as an untyped
// S3 error rather than ErrPackageIncomplete. That is still fail-closed.
func (s *Store) Verify(ctx context.Context, service, stage, account, region, hash string, opts ...VerifyOption) (pkg *VerifiedPackage, err error) {
	ctx, end := telemetry.Start(ctx, telemetry.SpanPackageFetch)
	defer telemetry.EndWith(end, &err)()
	cfg := verifyConfig{maxZip: DefaultMaxZipBytes}
	for _, o := range opts {
		o(&cfg)
	}
	if account == "" || region == "" {
		return nil, errors.New("expected account and region are required")
	}
	if err := validIdent("service", service); err != nil {
		return nil, err
	}
	if err := validIdent("stage", stage); err != nil {
		return nil, err
	}
	if !hashRe.MatchString(hash) {
		return nil, fmt.Errorf("invalid package hash %q", hash)
	}
	// info is written when Verify returns, on success and on failure: Bytes
	// and Files then count the ZIPs verified so far.
	info := telemetry.PackageInfo{Hash: hash}
	defer func() { telemetry.Annotate(ctx, info) }()
	mkey := ManifestKey(service, stage, hash)
	m, mver, err := s.readManifest(ctx, mkey)
	if err != nil {
		return nil, err
	}
	if err := checkManifest(m, service, stage, account, region, hash); err != nil {
		return nil, err
	}
	prefix := Prefix(service, stage, hash)
	out := &VerifiedPackage{Manifest: m, ManifestKey: mkey, ManifestVersionID: mver, Zips: map[string]VerifiedZip{}}
	fks := slices.Sorted(maps.Keys(m.Functions))
	for _, fk := range fks {
		if err := checkZipKey(prefix, m.Functions[fk].ZipKey); err != nil {
			return nil, fmt.Errorf("function %q: %w", fk, err)
		}
	}
	var mu sync.Mutex
	err = parallel(ctx, s.workers, fks, func(ctx context.Context, fk string) error {
		fn := m.Functions[fk]
		z, err := s.hashZip(ctx, fn.ZipKey, cfg.maxZip)
		if err != nil {
			return fmt.Errorf("function %q: %w", fk, err)
		}
		if z.SHA256 != fn.ZipSHA256 {
			return fmt.Errorf("function %q (%s): %w: got %s want %s", fk, fn.ZipKey, ErrZipTampered, z.SHA256, fn.ZipSHA256)
		}
		mu.Lock()
		out.Zips[fk] = z
		info.Bytes += z.Size
		info.Files++
		if s.progress != nil {
			s.progress(Progress{Op: "verify", Done: int(info.Files), Total: len(fks), Bytes: info.Bytes})
		}
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, err
	}
	telemetry.Event(ctx, telemetry.EventPackageVerified, info)
	return out, nil
}

func validIdent(what, v string) error {
	if v == "" || v == "." || strings.ContainsAny(v, `/\`) || strings.Contains(v, "..") {
		return fmt.Errorf("invalid %s %q", what, v)
	}
	return nil
}

func (s *Store) readManifest(ctx context.Context, key string) (model.Manifest, string, error) {
	var m model.Manifest
	var body []byte
	var ver string
	mapGet := func(err error) error {
		if isNotFound(err) {
			return fmt.Errorf("%w (%s)", ErrPackageIncomplete, key)
		}
		return fmt.Errorf("reading manifest %s: %w", key, err)
	}
	err := s.readObject(ctx, "reading manifest", key, mapGet, func(res *s3.GetObjectOutput, r io.Reader) error {
		b, err := io.ReadAll(io.LimitReader(r, MaxManifestBytes+1))
		if err != nil {
			return fmt.Errorf("reading manifest %s: %w", key, err)
		}
		body, ver = b, aws.ToString(res.VersionId)
		return nil
	})
	if err != nil {
		return m, "", err
	}
	if len(body) > MaxManifestBytes {
		return m, "", fmt.Errorf("%w: larger than %d bytes", ErrManifestTampered, MaxManifestBytes)
	}
	if ver == "" {
		return m, "", fmt.Errorf("manifest %s: %w", key, ErrVersionIDMissing)
	}
	if err := json.Unmarshal(body, &m); err != nil {
		return m, "", fmt.Errorf("%w: invalid JSON: %v", ErrManifestTampered, err)
	}
	return m, ver, nil
}

func checkManifest(m model.Manifest, service, stage, account, region, hash string) error {
	if m.Version != model.ManifestVersion {
		return fmt.Errorf("%w: %d", ErrManifestVersion, m.Version)
	}
	if len(m.Functions) > MaxFunctions {
		return fmt.Errorf("%w: %d functions (max %d)", ErrManifestTampered, len(m.Functions), MaxFunctions)
	}
	if _, ok := m.Functions[m.Scope]; m.Scope != "" && (!ok || len(m.Functions) != 1) {
		return fmt.Errorf("%w: scope %q is not the only function of the package", ErrManifestTampered, m.Scope)
	}
	if m.Scope != "" && len(m.Skipped) > 0 {
		return fmt.Errorf("%w: a --function package cannot list skipped functions", ErrManifestTampered)
	}
	for _, k := range m.Skipped {
		if _, ok := m.Functions[k]; ok || CheckFunctionKey(k) != nil {
			return fmt.Errorf("%w: skipped function %q is invalid or also in the package", ErrManifestTampered, k)
		}
	}
	if m.Service != service || m.Stage != stage || m.Hash != hash {
		return fmt.Errorf("%w: manifest identity %s/%s/%s differs from prefix", ErrManifestTampered, m.Service, m.Stage, m.Hash)
	}
	if m.Account != account || m.Region != region {
		return fmt.Errorf("%w: manifest %s/%s, expected %s/%s", ErrManifestIdentity, m.Account, m.Region, account, region)
	}
	got, err := ComputeHash(m)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrManifestTampered, err)
	}
	if got != hash {
		return fmt.Errorf("%w: recomputed %s, prefix %s", ErrManifestTampered, got, hash)
	}
	return nil
}

// checkZipKey requires key to be exactly <prefix>/<name>.zip: no traversal,
// no nesting, not the manifest, so a manifest cannot point at another package.
func checkZipKey(prefix, key string) error {
	rest, ok := strings.CutPrefix(key, prefix+"/")
	if !ok || rest == "" || path.Clean(key) != key || strings.Contains(rest, "/") ||
		!strings.HasSuffix(rest, ".zip") || rest == ".zip" {
		return fmt.Errorf("%w: %q (prefix %s)", ErrZipKeyOutsidePrefix, key, prefix)
	}
	return nil
}

func (s *Store) hashZip(ctx context.Context, key string, maxZip int64) (VerifiedZip, error) {
	z := VerifiedZip{Key: key}
	mapGet := func(err error) error {
		if isNotFound(err) {
			return fmt.Errorf("%w: %s", ErrZipMissing, key)
		}
		return fmt.Errorf("reading zip %s: %w", key, err)
	}
	err := s.readObject(ctx, "reading zip", key, mapGet, func(res *s3.GetObjectOutput, body io.Reader) error {
		if res.ContentLength != nil && *res.ContentLength > maxZip {
			return fmt.Errorf("%w: %s is %d bytes (cap %d)", ErrZipTooLarge, key, *res.ContentLength, maxZip)
		}
		h := sha256.New()
		n, err := io.Copy(h, io.LimitReader(body, maxZip+1))
		if err != nil {
			return fmt.Errorf("reading zip %s: %w", key, err)
		}
		if n > maxZip {
			return fmt.Errorf("%w: %s exceeds %d bytes", ErrZipTooLarge, key, maxZip)
		}
		z.VersionID = aws.ToString(res.VersionId)
		if z.VersionID == "" {
			return fmt.Errorf("zip %s: %w", key, ErrVersionIDMissing)
		}
		z.SHA256, z.Size = hex.EncodeToString(h.Sum(nil)), n
		return nil
	})
	return z, err
}

func isNotFound(err error) bool {
	var nsk *types.NoSuchKey
	var nf *types.NotFound
	if errors.As(err, &nsk) || errors.As(err, &nf) {
		return true
	}
	c := errorCode(err)
	return c == "NoSuchKey" || c == "NotFound"
}

// ctxReader fails reads once ctx is done, so cancellation interrupts streaming.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
