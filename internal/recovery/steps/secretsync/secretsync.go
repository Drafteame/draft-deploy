// Package secretsync holds the SYNC_SECRETS step of the recoverable deploy: it syncs the service's EJSON secrets file to
// its AWS Secrets Manager secret as a recorded step (INTENT before the call, closed after it) under the lease guard.
//
// # What it does
//
// The step adds and modifies the keys of the secret to match the file (secrets.Sync) and creates the secret when it
// does not exist. It never deletes a key: the keys the file no longer has stay until the deploy closes, when the
// executor deletes them (Prune, a hook of the close that is not a ledger step and never fails the deploy), because the
// functions that are still live may read them.
//
// # Order
//
// The step runs right after ENSURE_IAM and before the first function step: the functions read the secret when their
// execution environment starts, so it has to hold the new keys before the first alias moves to code that reads them.
//
// # Repeatable and verified
//
// Sync computes its changes against the live secret, so a repeat after a cut is safe. A cut at any phase leaves the step
// INTENT; Resolve with Verify reads the secret: when it already matches the file the step is CONFIRMED, otherwise it is
// FAILED (not applied) and the caller runs Sync again with Retry. A guard that fails inside Call (the lease check that
// runs right before each write of the store) leaves the step UNKNOWN, as the IAM step does, and resume resolves it with
// Verify.
//
// # What the ledger holds
//
// STEP.desired and STEP.result hold the secret name, the file path and the NAMES of the keys added, modified and
// pending deletion, and the two secret versions around the write. Never a value and never a hash of a value: a hash of a
// low entropy value (a flag, a port) can be reversed by brute force. Errors carry the operation and the AWS error code,
// never its message.
package secretsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// ErrInvalidInput: bad input or wiring, or a file that cannot be synced (see secrets.EmptyFileError). Nothing was written.
var ErrInvalidInput = errors.New("secret sync: invalid input")

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		var empty *secrets.EmptyFileError
		if errors.Is(err, ErrInvalidInput) || errors.As(err, &empty) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// Values are the decrypted keys of the EJSON file, in memory only. They print as a redaction so a log line, a %v of a
// struct that holds them or a JSON encoding cannot leak them.
type Values map[string]string

const redacted = "secretsync.Values{redacted}"

// String redacts the values.
func (Values) String() string { return redacted }

// GoString redacts the values (%#v).
func (Values) GoString() string { return redacted }

// MarshalJSON redacts the values.
func (Values) MarshalJSON() ([]byte, error) { return json.Marshal(redacted) }

// Runner is what the step needs from *engine.Engine.
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
}

// Config configures New.
type Config struct {
	Engine Runner
	// Store reads and writes the secret.
	Store secrets.Store
	// Guard is the lease guard (lease.Guard). Required. It runs right before every write of the store.
	Guard func() error
}

// Steps builds the SYNC_SECRETS step of ONE operation.
type Steps struct {
	run   Runner
	store secrets.Store
	guard func() error
}

// New validates cfg.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.Store == nil || cfg.Guard == nil {
		return nil, fmt.Errorf("%w: an engine, a secrets store and the lease guard are required", ErrInvalidInput)
	}
	return &Steps{run: cfg.Engine, store: cfg.Store, guard: cfg.Guard}, nil
}

// SyncInput describes one SYNC_SECRETS step.
type SyncInput struct {
	// Name is the Secrets Manager secret and File the EJSON file it is synced from (relative path, for the record).
	Name, File string
	// Desired are the decrypted keys of the file. Memory only.
	Desired Values
	// Added, Modified and Deleted are the key NAMES the preflight saw (secrets.Changes); Created says the secret did not
	// exist. They go into STEP.desired. Deleted are the keys the close removes after the rollout, not this step.
	Added, Modified, Deleted []string
	Created                  bool
	// Retry is the explicit retry of a SYNC_SECRETS that verify found not applied (the previous step is FAILED).
	Retry bool
}

func (in SyncInput) validate() error {
	if in.Name == "" {
		return fmt.Errorf("%w: the secret name is required", ErrInvalidInput)
	}
	return nil
}

// desired is the canonical STEP.desired: names and counts, never a value.
func (in SyncInput) desired() string {
	return canonical(map[string]any{
		"secret": in.Name, "file": in.File, "created": in.Created,
		"added": sorted(in.Added), "modified": sorted(in.Modified), "deleted": sorted(in.Deleted),
	})
}

// Result is what STEP.result holds once the call returned (the names of the keys and the versions around the write).
type Result struct {
	Created  bool     `json:"created"`
	Added    []string `json:"added"`
	Modified []string `json:"modified"`
	Deleted  []string `json:"deleted"`
	// PreviousVersion and Version are the secret's versions before and after an update of an existing secret.
	PreviousVersion string `json:"previousVersion,omitempty"`
	Version         string `json:"version,omitempty"`
}

// ParseResult reads a STEP.result; ok is false when it is not the result of a sync call (empty, or the one a verify
// writes), so the caller knows it has no versions.
func ParseResult(raw string) (Result, bool) {
	var r Result
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil {
		return Result{}, false
	}
	return r, r.Created || r.Version != "" || len(r.Added) > 0 || len(r.Modified) > 0
}

// Sync adds and modifies the secret's keys as a recorded step.
func (s *Steps) Sync(ctx context.Context, in SyncInput) (engine.Result, error) {
	if err := in.validate(); err != nil {
		return engine.Result{}, err
	}
	return s.run.Run(ctx, engine.Spec{
		Kind:        model.StepSyncSecrets,
		Desired:     in.desired(),
		AfterFailed: in.Retry,
		Verify:      s.Verify(in),
		Call: func(ctx context.Context) (string, error) {
			changes, err := secrets.Sync(ctx, guarded{s.store, s.guard}, in.Name, in.Desired)
			if err != nil {
				return "", safe("Sync", err)
			}
			return canonical(Result{
				Created: changes.Created, Added: sorted(changes.Added), Modified: sorted(changes.Modified), Deleted: sorted(changes.Deleted),
				PreviousVersion: changes.PreviousVersion, Version: changes.Version,
			}), nil
		},
	})
}

// Verify reads the secret and says whether SYNC_SECRETS is applied: it exists and holds every key of the file with its
// value. Keys pending deletion do not count (the close removes them). Use it in Resolve. A read that fails is an error
// (the step is left as it was).
func (s *Steps) Verify(in SyncInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		changes, err := secrets.Check(ctx, s.store, in.Name, in.Desired)
		switch {
		case err != nil:
			return false, "", safe("Check", err)
		case changes.Created || len(changes.Added) > 0 || len(changes.Modified) > 0:
			return false, "", nil
		}
		return true, canonical(map[string]any{"verified": true}), nil
	}
}

// guarded runs the lease guard right before each write of the store (rule 5): Sync reads first and writes after, so the
// guard the engine runs before Call is not enough on a store call that comes later.
type guarded struct {
	secrets.Store
	guard func() error
}

// Create runs the guard, then creates the secret.
func (g guarded) Create(ctx context.Context, name string, values map[string]any) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.Store.Create(ctx, name, values)
}

// Put runs the guard, then writes the new version.
func (g guarded) Put(ctx context.Context, name string, values map[string]any) (string, error) {
	if err := g.guard(); err != nil {
		return "", err
	}
	return g.Store.Put(ctx, name, values)
}

// EncodeKeys is the JSON array of key names the OP keeps in secretsDeletedKeys.
func EncodeKeys(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	return canonical(sorted(keys))
}

// DecodeKeys reads what EncodeKeys wrote (nil when empty or unreadable).
func DecodeKeys(raw string) []string {
	var keys []string
	if raw == "" || json.Unmarshal([]byte(raw), &keys) != nil {
		return nil
	}
	return keys
}

// GuardedStore is the store with the lease guard before every write: the close uses it for the deletion of the keys that
// left the file, which runs outside the engine.
func GuardedStore(store secrets.Store, guard func() error) secrets.Store {
	return guarded{store, guard}
}

func sorted(in []string) []string {
	out := slices.Clone(in)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return out
}

func canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "" // unreachable: only strings, bools and slices go in
	}
	return string(b)
}

// safeError is an AWS error whose text is not used: the text is the operation and the error code; Unwrap keeps the
// original for classification.
type safeError struct {
	op  string
	err error
}

func (e *safeError) Error() string { return e.op + ": " + errorCode(e.err) }
func (e *safeError) Unwrap() error { return e.err }

func errorCode(err error) string {
	var api smithy.APIError
	var empty *secrets.EmptyFileError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
	case errors.As(err, &empty):
		return empty.Error()
	case errors.As(err, &api):
		return api.ErrorCode()
	}
	return fmt.Sprintf("%T", err)
}

func safe(op string, err error) error {
	var se *safeError
	if err == nil || errors.As(err, &se) {
		return err
	}
	return &safeError{op: op, err: err}
}
