package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// # Verify against AWS (X2)
//
// A Verifier builds the VerifyFunc the engine runs (Spec.Verify, ResolveSpec.Verify)
// to resolve a step that is INTENT or UNKNOWN: it reads AWS with observe (L1,
// read-only) and says whether the change of the step is there.
//
// Three answers, and the third is the important one:
//
//   - applied: AWS has what was asked. The engine closes the step CONFIRMED.
//   - not applied: AWS does not have it. The engine closes the step FAILED
//     (ErrNotApplied) and the caller retries as a new step.
//   - indeterminate: an error wrapping ErrIndeterminate. The engine leaves the
//     step as it was (INTENT or UNKNOWN) and returns *UnknownError.
//
// "Not applied" is only said when it is certain. A timeout does not mean the call
// died: Lambda may still be applying it (LastUpdateStatus=InProgress, State=Pending).
// An immediate read would say "not there" about a change that lands a second
// later, and a wrong FAILED rolls back a change AWS applied. So:
//
//  1. While the function is updating (or created and not yet active), the answer
//     is indeterminate, whatever the fields say: an update in flight can still
//     fail and roll back.
//  2. A "not applied" is checked with a second photo. If the function moved
//     between the two reads (new RevisionId, an update started) the answer is
//     indeterminate. If the second photo shows the change, it is applied.
//
// The second photo is taken after a settle wait (WithSettle, 2 s by default) and
// behind the lease guard (WithGuard). The wait gives a request that a timeout left
// queued in AWS time to land. It is NOT a guarantee: a synchronous call (alias,
// concurrency, tags...) has no "in flight" signal, so a very late request can still
// land after two "not applied" photos. The engine's backoff and G1 complement it.
//
// An indeterminate step is resolved later: resume calls Engine.Resolve again, when
// AWS is stable. Rule 5 (Guard before the read) is the engine's.
//
// The verifier opens no span: recovery.step.verify belongs to the engine.

// ErrIndeterminate is what a VerifyFunc returns when it cannot tell whether AWS
// applied the change (an update in flight, a photo that moved, a state that needs
// a person). Telemetry class: lost_response.
var ErrIndeterminate = errors.New("engine: cannot tell whether AWS applied the step")

// PendingUpdateError says the function is still being updated or created.
type PendingUpdateError struct {
	Function         string
	State            string
	LastUpdateStatus string
}

func (e *PendingUpdateError) Error() string {
	return fmt.Sprintf("%v: function %s is State=%s LastUpdateStatus=%s", ErrIndeterminate, e.Function, e.State, e.LastUpdateStatus)
}
func (e *PendingUpdateError) Unwrap() error { return ErrIndeterminate }

func init() {
	telemetry.RegisterLostResponse(ErrIndeterminate)
}

// Note on emptiness: UpdateAlias, AsyncInvoke and ProvisionedConcurrency with an
// empty want, and a function without alias, answer "applied" by vacuity. The
// steps always run with the alias present, so this cannot happen in a real run.

// ObserveFunc reads AWS. The default is observe.Observe over a LambdaReader.
type ObserveFunc func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error)

// VerifierOption configures NewVerifier.
type VerifierOption func(*Verifier)

// WithObserver replaces the AWS read (tests).
func WithObserver(f ObserveFunc) VerifierOption { return func(v *Verifier) { v.observe = f } }

// Verifier builds the VerifyFunc of each kind of step.
type Verifier struct {
	alias   string
	observe ObserveFunc
	settle  time.Duration
	sleep   func(ctx context.Context, d time.Duration) error
	guard   func() error
}

func ctxSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DefaultSettle is the wait between the two photos of a "not applied" answer.
const DefaultSettle = 2 * time.Second

// WithSettle sets the wait between the first "not applied" photo and the second
// one, and the function that waits (inject one that does not sleep in tests; it
// must return the context's error if ctx ends). A nil sleep keeps the default,
// which waits on ctx.Done() and a timer.
func WithSettle(d time.Duration, sleep func(ctx context.Context, d time.Duration) error) VerifierOption {
	return func(v *Verifier) {
		v.settle = d
		if sleep != nil {
			v.sleep = sleep
		}
	}
}

// WithGuard sets the lease guard (rule 5). The engine runs Guard once before the
// VerifyFunc; the verifier runs it again before every photo after the first. A
// refusal is indeterminate, never "not applied", and no further read is made.
func WithGuard(g func() error) VerifierOption { return func(v *Verifier) { v.guard = g } }

// NewVerifier returns a Verifier that reads AWS through r (read-only: it cannot
// mutate anything). aliasName is the production alias (live).
func NewVerifier(r awsapi.LambdaReader, aliasName string, opts ...VerifierOption) *Verifier {
	v := &Verifier{alias: aliasName, settle: DefaultSettle, sleep: ctxSleep}
	v.observe = func(ctx context.Context, a string, ts []observe.Target) (model.Snapshot, error) {
		return observe.Observe(ratelimit.WithPhase(ctx, "verify"), r, a, ts)
	}
	for _, o := range opts {
		o(v)
	}
	return v
}

// decision is what a verifier concludes from one photo of the function.
type decision struct {
	applied bool
	result  map[string]string // STEP.result when applied, canonical JSON; nil: none
	err     error             // indeterminate
}

func (v *Verifier) photo(ctx context.Context, t observe.Target) (model.FunctionSnapshot, error) {
	snap, err := v.observe(ctx, v.alias, []observe.Target{t})
	if err != nil {
		return model.FunctionSnapshot{}, err
	}
	fs, ok := snap.Functions[t.Key]
	if !ok {
		return model.FunctionSnapshot{}, fmt.Errorf("%w: the photo has no function %q", ErrIndeterminate, t.Key)
	}
	return fs, nil
}

// pending: the function is being created or updated.
func pending(t observe.Target, fs model.FunctionSnapshot) error {
	if fs.Exists && (fs.LastUpdateStatus == "InProgress" || fs.State == "Pending") {
		return &PendingUpdateError{Function: t.Name, State: fs.State, LastUpdateStatus: fs.LastUpdateStatus}
	}
	return nil
}

func (v *Verifier) check(t observe.Target, decide func(model.FunctionSnapshot) decision) VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		fs, err := v.photo(ctx, t)
		if err != nil {
			return false, "", err
		}
		d := judge(t, fs, decide)
		if d.err != nil {
			return false, "", d.err
		}
		if d.applied {
			return true, canonical(d.result), nil
		}
		// Not applied: wait, re-check the guard and take a second photo; only a
		// stable one says "not applied".
		if serr := v.sleep(ctx, v.settle); serr != nil {
			return false, "", fmt.Errorf("%w: canceled while waiting for the second read: %w", ErrIndeterminate, serr)
		}
		if v.guard != nil {
			if gerr := v.guard(); gerr != nil {
				return false, "", fmt.Errorf("%w: lease guard before the second read: %w", ErrIndeterminate, gerr)
			}
		}
		again, err := v.photo(ctx, t)
		if err != nil {
			return false, "", err
		}
		if d := judge(t, again, decide); d.err != nil || d.applied {
			if d.err != nil {
				return false, "", d.err
			}
			return true, canonical(d.result), nil
		}
		if moved(fs, again) {
			return false, "", fmt.Errorf("%w: function %s changed while it was being read", ErrIndeterminate, t.Name)
		}
		return false, "", nil
	}
}

func judge(t observe.Target, fs model.FunctionSnapshot, decide func(model.FunctionSnapshot) decision) decision {
	if err := pending(t, fs); err != nil {
		return decision{err: err}
	}
	return decide(fs)
}

// moved: the two photos differ in anything.
func moved(a, b model.FunctionSnapshot) bool { return !reflect.DeepEqual(a, b) }

// canonical is STEP.result: JSON with sorted keys and no spaces (CONTRACTS,
// Conventions). nil gives no result.
func canonical(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	b, _ := json.Marshal(m) // map[string]string cannot fail; encoding/json sorts the keys
	return string(b)
}

func applied(kv ...string) decision {
	r := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		r[kv[i]] = kv[i+1]
	}
	return decision{applied: true, result: r}
}

// CreateFunction (CREATE_FUNCTION): the function exists. A function that exists
// but is in State=Failed was created and is broken: a person decides. When
// wantCodeSHA256 (hex or Lambda's base64) is not empty, a function with another $LATEST code is not ours:
// indeterminate, never "applied" on a function somebody else made.
func (v *Verifier) CreateFunction(t observe.Target, wantCodeSHA256 string) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		switch {
		case !fs.Exists:
			return decision{}
		case wantCodeSHA256 != "" && !model.SameCodeSHA256(fs.CodeSHA256, wantCodeSHA256):
			return decision{err: fmt.Errorf("%w: function %s exists with other code", ErrIndeterminate, t.Name)}
		case fs.State == "Failed":
			return decision{err: fmt.Errorf("%w: function %s exists in State=Failed", ErrIndeterminate, t.Name)}
		}
		return applied()
	})
}

// DeleteFunction (DELETE_FUNCTION): the function is gone.
func (v *Verifier) DeleteFunction(t observe.Target) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision { return decision{applied: !fs.Exists} })
}

// UpdateCode (UPDATE_CODE): $LATEST has the wanted code hash. Result:
// {"codeSha256": ...}.
func (v *Verifier) UpdateCode(t observe.Target, codeSHA256 string) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		if fs.Exists && fs.CodeSHA256 == codeSHA256 {
			return applied("codeSha256", codeSHA256)
		}
		return decision{}
	})
}

// PublishVersion (PUBLISH_VERSION): a version that was not in known (the
// versions before the step) exists. Exactly one new version is the result:
// {"version": ...}; more than one is indeterminate (one may be another process's
// and UpdateAlias would route traffic to it). The photo has no per-version code,
// so this proves a version was published, not what it contains. Contract request:
// FunctionSnapshot.VersionCodeSHA256[version], to compare with the expected $LATEST.
func (v *Verifier) PublishVersion(t observe.Target, known []string) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		var fresh []string
		for _, ver := range fs.Versions {
			if !slices.Contains(known, ver) {
				fresh = append(fresh, ver)
			}
		}
		switch {
		case !fs.Exists || len(fresh) == 0:
			return decision{}
		case len(fresh) > 1:
			return decision{err: fmt.Errorf("%w: %d new versions of %s, one may not be ours", ErrIndeterminate, len(fresh), t.Name)}
		}
		return applied("version", fresh[0])
	})
}

// UpdateAlias (UPDATE_ALIAS): the alias routes exactly as wanted (version to
// weight). Result: {"aliasRevisionId": ...}.
func (v *Verifier) UpdateAlias(t observe.Target, routing map[string]float64) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		if fs.Exists && fs.AliasName != "" && sameRouting(fs.AliasRouting, routing) {
			return applied("aliasRevisionId", fs.AliasRevID)
		}
		return decision{}
	})
}

func sameRouting(a, b map[string]float64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, w := range a {
		if o, ok := b[k]; !ok || math.Abs(o-w) > 1e-9 {
			return false
		}
	}
	return true
}

// ReservedConcurrency (UPDATE_UNPUBLISHED_FIELD): want nil means "removed".
func (v *Verifier) ReservedConcurrency(t observe.Target, want *int32) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		return decision{applied: fs.Exists && sameInt(fs.ReservedConcurrency, want)}
	})
}

// ProvisionedConcurrency (UPDATE_UNPUBLISHED_FIELD): the alias has the wanted
// amount and AWS says it is READY. IN_PROGRESS and FAILED are indeterminate
// (the step waits for READY; FAILED needs a person). want nil means "removed".
func (v *Verifier) ProvisionedConcurrency(t observe.Target, want *int32) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		if !fs.Exists || !sameInt(fs.ProvisionedConcurrency, want) {
			return decision{}
		}
		if want != nil && fs.ProvisionedStatus != "READY" {
			return decision{err: fmt.Errorf("%w: provisioned concurrency of %s is %s", ErrIndeterminate, t.Name, fs.ProvisionedStatus)}
		}
		return decision{applied: true}
	})
}

func sameInt(a, b *int32) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// AsyncInvoke (UPDATE_UNPUBLISHED_FIELD): the asynchronous invocation config is
// exactly want (keys of observe.Async*). Empty means "removed".
func (v *Verifier) AsyncInvoke(t observe.Target, want map[string]string) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		return decision{applied: fs.Exists && maps.Equal(nonNil(fs.AsyncInvoke), nonNil(want))}
	})
}

// Tags (UPDATE_UNPUBLISHED_FIELD): every tag in set has its value and no tag in
// remove is there. Other tags are not looked at.
func (v *Verifier) Tags(t observe.Target, set map[string]string, remove []string) VerifyFunc {
	return v.check(t, func(fs model.FunctionSnapshot) decision {
		if !fs.Exists {
			return decision{}
		}
		for k, val := range set {
			if got, ok := fs.Tags[k]; !ok || got != val {
				return decision{}
			}
		}
		for _, k := range remove {
			if _, ok := fs.Tags[k]; ok {
				return decision{}
			}
		}
		return decision{applied: true}
	})
}

func nonNil(m map[string]string) map[string]string {
	if m == nil {
		return map[string]string{}
	}
	return m
}
