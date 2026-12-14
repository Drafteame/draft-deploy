package pkgstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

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
	// sleep waits between retries of a conflicting write; injectable for tests.
	sleep func(ctx context.Context, d time.Duration) error
	// rd bounds the reads of package objects (see read.go).
	rd readTuning
	// workers is how many ZIPs Upload writes and Verify reads at once (1 is one after the other).
	workers int
	// progress, when set, hears every ZIP that Upload wrote or Verify read (see Progress).
	progress func(Progress)
}

// Progress is how far an Upload or a Verify has got: Done of Total ZIPs, Bytes of TotalBytes (the total is 0 when the sizes are
// not known up front, as in Verify before it has read them).
type Progress struct {
	Op                string // "upload" or "verify"
	Done, Total       int
	Bytes, TotalBytes int64
}

// WithProgress returns a copy that reports every ZIP moved to fn, from the goroutine that moved it.
func (s *Store) WithProgress(fn func(Progress)) *Store {
	c := *s
	c.progress = fn
	return &c
}

// DefaultWorkers is how many ZIPs a Store moves at once. S3 has no per-request quota at this scale (thousands of
// requests per second per prefix); the limit is the bandwidth of the runner.
const DefaultWorkers = 8

// Retry policy for ConditionalRequestConflict (HTTP 409).
const (
	putAttempts     = 3
	putBackoff      = 100 * time.Millisecond
	codeConflict    = "ConditionalRequestConflict"
	codePrecondFail = "PreconditionFailed"
)

// New returns a Store over bucket.
func New(c awsapi.S3, bucket string) *Store {
	return &Store{s3: c, bucket: bucket, sleep: sleepCtx, rd: defaultReadTuning(), workers: DefaultWorkers}
}

// WithSleep returns a copy whose retry wait is fn (tests use it to avoid real waits).
func (s *Store) WithSleep(fn func(ctx context.Context, d time.Duration) error) *Store {
	c := *s
	c.sleep = fn
	return &c
}

// WithWorkers returns a copy that moves n ZIPs at once (n < 1 is DefaultWorkers; 1 is one after the other).
func (s *Store) WithWorkers(n int) *Store {
	c := *s
	if n < 1 {
		n = DefaultWorkers
	}
	c.workers = n
	return &c
}

// parallel runs fn for every key, at most workers at a time. The first error to arrive cancels the rest and is the
// one returned (with one worker that is the first failing key, as in a plain loop).
func parallel(ctx context.Context, workers int, keys []string, fn func(ctx context.Context, key string) error) error {
	workers = max(workers, 1)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		first error
	)
	sem := make(chan struct{}, workers)
	for _, k := range keys {
		if cctx.Err() != nil {
			break
		}
		select {
		case sem <- struct{}{}:
		case <-cctx.Done():
		}
		if cctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := fn(cctx, k); err != nil {
				mu.Lock()
				if first == nil {
					first = err
					cancel()
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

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
//
// Concurrent writers of the same key can get 409 ConditionalRequestConflict;
// that is retried (3 attempts, doubling wait) and a later 412 means the object
// exists. Because ReleaseID is not part of the hash, when the package already
// existed (412) the stored manifest keeps the ReleaseID and the BaseGeneration
// of the first writer, not the ones passed here.
func (s *Store) Upload(ctx context.Context, m model.Manifest, zips map[string][]byte) (string, error) {
	for fn, mf := range m.Functions {
		if err := CheckFunctionKey(fn); err != nil {
			return "", err
		}
		if err := checkUploadZipKey(Prefix(m.Service, m.Stage, m.Hash), mf.ZipKey); err != nil {
			return "", err
		}
	}
	fns := slices.Sorted(maps.Keys(m.Functions))
	for _, fn := range fns {
		if _, ok := zips[fn]; !ok {
			return "", fmt.Errorf("no zip for function %q", fn)
		}
	}
	var totalBytes int64
	for _, fn := range fns {
		totalBytes += int64(len(zips[fn]))
	}
	var pmu sync.Mutex
	done, doneBytes := 0, int64(0)
	if s.progress != nil {
		s.progress(Progress{Op: "upload", Total: len(fns), TotalBytes: totalBytes})
	}
	if err := parallel(ctx, s.workers, fns, func(ctx context.Context, fn string) error {
		if err := s.putOnce(ctx, m.Functions[fn].ZipKey, "application/zip", zips[fn]); err != nil {
			return fmt.Errorf("uploading zip of %s: %w", fn, err)
		}
		if s.progress != nil {
			pmu.Lock()
			done++
			doneBytes += int64(len(zips[fn]))
			p := Progress{Op: "upload", Done: done, Total: len(fns), Bytes: doneBytes, TotalBytes: totalBytes}
			s.progress(p) // under the lock: the counts reach the listener in order
			pmu.Unlock()
		}
		return nil
	}); err != nil {
		return "", err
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
	wait := putBackoff
	var err error
	for attempt := 1; attempt <= putAttempts; attempt++ {
		_, err = s.s3.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(s.bucket),
			Key:         aws.String(key),
			Body:        bytes.NewReader(data),
			ContentType: aws.String(contentType),
			IfNoneMatch: aws.String("*"),
		})
		switch {
		case err == nil, errorCode(err) == codePrecondFail:
			return nil
		case errorCode(err) != codeConflict:
			return err
		}
		if attempt == putAttempts {
			break
		}
		if serr := s.sleep(ctx, wait); serr != nil {
			return serr
		}
		wait *= 2
	}
	return fmt.Errorf("conflicting writes did not settle after %d attempts: %w", putAttempts, err)
}

func errorCode(err error) string {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode()
	}
	return ""
}

// ErrBadFunctionKey is returned for a function key that cannot be part of a
// single-level ZIP object name.
var ErrBadFunctionKey = errors.New("invalid function key")

var functionKeyRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// CheckFunctionKey rejects function keys that would not give a valid
// <prefix>/<key>.zip object (no "/", no empty name, no odd characters). Verify
// of a package requires the same single-level shape.
func CheckFunctionKey(key string) error {
	if !functionKeyRE.MatchString(key) {
		return fmt.Errorf("%w: %q (use letters, digits, '.', '_' or '-', starting with a letter or digit)", ErrBadFunctionKey, key)
	}
	return nil
}

// checkUploadZipKey requires key to be exactly <prefix>/<name>.zip, one level deep.
func checkUploadZipKey(prefix, key string) error {
	rest, ok := strings.CutPrefix(key, prefix+"/")
	if !ok || rest == "" || path.Clean(key) != key || strings.Contains(rest, "/") ||
		!strings.HasSuffix(rest, ".zip") || rest == ".zip" {
		return fmt.Errorf("%w: zip key %q must be %s/<name>.zip", ErrBadFunctionKey, key, prefix)
	}
	return nil
}
