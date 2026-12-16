// Package iam holds the ENSURE_IAM step (X8): it wraps resources.EnsureRole so
// the change of the service role is a recorded step (INTENT before the call,
// closed after it) under the lease guard.
//
// # What it does
//
//   - A role that is an external ref is not touched: no AWS call and no step.
//   - Before anything is written, the IAM rule of L5 is applied: a deploy only
//     adds permissions. The current policies of the role are read (read only),
//     merged with the desired ones the way EnsureRole will write them (a policy
//     name in the input replaces that policy; the others stay) and compared with
//     planner.CheckIAMRule. A removal without --allow-iam-removal (or an
//     --allow-iam-removal deploy that also changes code, configuration or adds
//     permissions) returns *RemovalRejectedError and writes nothing.
//   - The step calls resources.EnsureRole on a client whose mutating calls
//     (CreateRole, UpdateAssumeRolePolicy, PutRolePolicy) each run the lease
//     guard right before the AWS call (rule 5; EnsureRole reads first, so the
//     engine's single guard is not enough).
//
// # Repeatable
//
// EnsureRole is idempotent (SPEC: these steps are repeated, not asked about). A
// cut at any phase leaves the step INTENT; Resolve with VerifyIAM reads the role:
// everything applied is CONFIRMED, otherwise the step is FAILED (not applied) and
// the caller runs EnsureIAM again with Retry. IAM is eventually consistent, so
// "not applied" can be said too early; that only costs one more (harmless) run.
//
// A guard that fails inside Call (before one of the writes) leaves the step
// UNKNOWN, not INTENT: the engine only recognizes its own guard error. Resume
// resolves it with VerifyIAM. A repeated CreateRole that answers EntityAlreadyExists
// for a role that is ours (the first attempt created it and the read did not see it
// yet) is tolerated and the step goes on with that role.
//
// # Telemetry
//
// The step span is the engine's (recovery.step with step.kind=ENSURE_IAM). The
// catalog has no IAM-specific attribute and this package adds none. The ledger
// and the errors never carry a policy document, a resource ARN or a condition:
// STEP.desired has the role name, the trust services and one digest per policy.
// The removals a rejected deploy tried are reported as a count only
// (RemovalRejectedError.Count); the planner error with the full pairs is behind
// Unwrap and must not be forwarded to telemetry. plan.iam.removals is G1's.
//
// # Wiring
//
// NewClient builds the production IAM client with SDK retries off: the engine
// owns the retries (a retry inside the SDK could apply a change and then look
// like a conflict).
package iam

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// Errors of the step; distinguish them with errors.Is.
var (
	// ErrInvalidInput: bad input or wiring. Nothing was written.
	ErrInvalidInput = errors.New("iam steps: invalid input")
	// ErrRoleNotManaged: the role exists and draft-deploy does not manage it.
	ErrRoleNotManaged = errors.New("iam steps: the role exists and is not managed by draft-deploy")
	// ErrRemovalRejected: the deploy would remove permissions (see
	// RemovalRejectedError). Nothing was written.
	ErrRemovalRejected = errors.New("iam steps: the deploy removes permissions")
)

// RemovalRejectedError is what a rejected IAM rule returns. Its text carries
// counts only: the pairs (ARNs, conditions) stay in the wrapped planner error,
// which callers must not send to telemetry.
type RemovalRejectedError struct {
	Count           int
	HasCodeChange   bool
	HasConfigChange bool
	cause           error
}

func (e *RemovalRejectedError) Error() string {
	return fmt.Sprintf("%v: %d permission(s) would be removed (code change %t, configuration change %t); nothing was written",
		ErrRemovalRejected, e.Count, e.HasCodeChange, e.HasConfigChange)
}

// Is makes errors.Is(err, ErrRemovalRejected) work.
func (e *RemovalRejectedError) Is(target error) bool { return target == ErrRemovalRejected }

// Unwrap exposes the planner error (full pairs: do not forward it to telemetry).
func (e *RemovalRejectedError) Unwrap() error { return e.cause }

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		for _, t := range []error{ErrInvalidInput, ErrRoleNotManaged, ErrRemovalRejected,
			planner.ErrIAMRemoval, planner.ErrIAMReasonRequired, planner.ErrIAMRemovalOnly} {
			if errors.Is(err, t) {
				return telemetry.ClassValidation, true
			}
		}
		return "", false
	})
}

// Runner is what the step needs from *engine.Engine.
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
}

// Config configures New.
type Config struct {
	Engine Runner
	// IAM reads and writes roles. Build the production one with NewClient.
	IAM resources.IAM
	// Guard is the lease guard (G1 passes lease.Guard). Required. It runs right
	// before every mutating IAM call.
	Guard func() error
}

// Steps builds the IAM step of ONE operation.
type Steps struct {
	run   Runner
	iam   resources.IAM
	guard func() error
}

// New validates cfg.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.IAM == nil || cfg.Guard == nil {
		return nil, fmt.Errorf("%w: an engine, an IAM client and the lease guard are required", ErrInvalidInput)
	}
	return &Steps{run: cfg.Engine, iam: cfg.IAM, guard: cfg.Guard}, nil
}

// EnsureInput describes one ENSURE_IAM step.
type EnsureInput struct {
	Service, Stage string
	Role           config.ResourceSpec
	Trust          []string
	Policies       map[string]config.PolicyConfig

	// The IAM rule (planner.IAMRuleInput): --allow-iam-removal, --reason and what
	// else the plan changes.
	AllowRemoval    bool
	Reason          string
	HasCodeChange   bool
	HasConfigChange bool

	// Retry is the explicit retry of an ENSURE_IAM that verify found not applied
	// (the previous step is FAILED).
	Retry bool
}

func (in EnsureInput) roleName() string { return in.Role.PhysicalRoleName(in.Service, in.Stage) }

func (in EnsureInput) validate() error {
	switch {
	case in.Role.Ref != "":
		return nil
	case in.Service == "" || in.Stage == "" || in.Role.Name == "":
		return fmt.Errorf("%w: service, stage and the role name are required", ErrInvalidInput)
	case in.Role.ManagedBy != config.ManagedBy:
		return fmt.Errorf("%w: the role must be managed by %s or be an external ref", ErrInvalidInput, config.ManagedBy)
	}
	return nil
}

func (in EnsureInput) desired() string {
	digests := make(map[string]string, len(in.Policies))
	for name, p := range in.Policies {
		digests[name] = digest(p.Document)
	}
	trust := slices.Clone(in.Trust)
	slices.Sort(trust)
	managed := slices.Clone(in.Role.ManagedPolicyArns)
	slices.Sort(managed)
	return canonical(map[string]any{"role": in.roleName(), "trust": trust, "managed": managed, "policies": digests, "allowRemoval": in.AllowRemoval})
}

// EnsureIAM applies the IAM rule, then creates or updates the service role as a
// recorded step. An external role ref is a no-op: no step and a zero Result.
func (s *Steps) EnsureIAM(ctx context.Context, in EnsureInput) (engine.Result, error) {
	if err := in.validate(); err != nil {
		return engine.Result{}, err
	}
	if in.Role.Ref != "" {
		return engine.Result{}, nil
	}
	if err := s.check(ctx, in); err != nil {
		return engine.Result{}, err
	}
	return s.run.Run(ctx, engine.Spec{
		Kind:        model.StepEnsureIAM,
		Desired:     in.desired(),
		AfterFailed: in.Retry,
		Verify:      s.VerifyIAM(in),
		Call: func(ctx context.Context) (string, error) {
			res, err := resources.EnsureRoleDetaching(ctx, guarded{s.iam, s.guard}, in.Service, in.Stage, in.Role, in.Trust, in.Policies, in.AllowRemoval)
			if err != nil {
				return "", safe("EnsureRole", err)
			}
			return canonical(map[string]any{"created": res.Created, "updated": res.Updated}), nil
		},
	})
}

// check is the IAM rule and the ownership check, before any step is written.
func (s *Steps) check(ctx context.Context, in EnsureInput) error {
	role, err := s.iam.GetRole(ctx, in.roleName())
	var current planner.IAMPolicy
	switch {
	case errors.Is(err, resources.ErrNotFound):
		// A new role has nothing to remove; the rule still sees what it adds.
	case err != nil:
		return safe("GetRole", err)
	case role.ManagedBy != config.ManagedBy:
		return fmt.Errorf("%w: %s", ErrRoleNotManaged, in.roleName())
	default:
		if current, err = merge(role.Policies, nil); err != nil {
			return err
		}
		current.TrustServices = slices.Clone(role.Trust)
		current.ManagedPolicies = slices.Clone(role.ManagedPolicies)
	}
	docs := make(map[string]map[string]any, len(in.Policies))
	for name, p := range in.Policies {
		docs[name] = p.Document
	}
	desired, err := merge(role.Policies, docs)
	if err != nil {
		return err
	}
	desired.TrustServices = slices.Clone(in.Trust)
	desired.ManagedPolicies = desiredManaged(role.ManagedPolicies, in.Role.ManagedPolicyArns, in.AllowRemoval)
	_, err = planner.CheckIAMRule(planner.IAMRuleInput{
		Current: current, Desired: desired, AllowRemoval: in.AllowRemoval, Reason: in.Reason,
		HasCodeChange: in.HasCodeChange, HasConfigChange: in.HasConfigChange,
	})
	return rejected(err)
}

// desiredManaged is the managed policy set the IAM rule compares. A deploy only
// attaches: attached policies the spec does not list stay (a warning in plan, not a
// removal). With --allow-iam-removal the declared list is exact, so the ones it
// does not list are removals and are detached.
func desiredManaged(attached, declared []string, allowRemoval bool) []string {
	if allowRemoval {
		return slices.Clone(declared)
	}
	return append(slices.Clone(attached), declared...)
}

// merge parses every policy of a role into one IAMPolicy (what planner.IAMRuleInput
// asks for). Policies in over replace those of the same name in base, the way
// PutRolePolicy does.
func merge(base, over map[string]map[string]any) (planner.IAMPolicy, error) {
	all := make(map[string]map[string]any, len(base)+len(over))
	for n, d := range base {
		all[n] = d
	}
	for n, d := range over {
		all[n] = d
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	slices.Sort(names)
	var out planner.IAMPolicy
	for _, n := range names {
		p, err := planner.ParseIAMPolicy(all[n])
		if err != nil {
			return planner.IAMPolicy{}, fmt.Errorf("%w: policy %q: %w", ErrInvalidInput, n, err)
		}
		out.Statements = append(out.Statements, p.Statements...)
	}
	return out, nil
}

// rejected turns the planner's errors into ones that carry counts only.
func rejected(err error) error {
	var rem *planner.IAMRemovalError
	var only *planner.IAMRemovalOnlyError
	switch {
	case errors.As(err, &rem):
		return &RemovalRejectedError{Count: len(rem.Removed), cause: err}
	case errors.As(err, &only):
		return &RemovalRejectedError{Count: only.RemovalCount(), HasCodeChange: only.HasCodeChange, HasConfigChange: only.HasConfigChange, cause: err}
	}
	return err
}

// VerifyIAM reads the role and says whether ENSURE_IAM is applied: the role
// exists, is managed, has the trust and every desired policy as written. Use it
// in Resolve. A read that fails is an error (the step is left as it was).
func (s *Steps) VerifyIAM(in EnsureInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		if in.Role.Ref != "" {
			return true, "", nil
		}
		role, err := s.iam.GetRole(ctx, in.roleName())
		switch {
		case errors.Is(err, resources.ErrNotFound):
			return false, "", nil
		case err != nil:
			return false, "", safe("GetRole", err)
		case role.ManagedBy != config.ManagedBy || !sameSet(role.Trust, in.Trust):
			return false, "", nil
		}
		for name, p := range in.Policies {
			if got, ok := role.Policies[name]; !ok || digest(got) != digest(p.Document) {
				return false, "", nil
			}
		}
		for _, arn := range in.Role.ManagedPolicyArns {
			if !slices.Contains(role.ManagedPolicies, arn) {
				return false, "", nil
			}
		}
		if in.AllowRemoval {
			for _, arn := range role.ManagedPolicies {
				if !slices.Contains(in.Role.ManagedPolicyArns, arn) {
					return false, "", nil
				}
			}
		}
		return true, canonical(map[string]any{"verified": true}), nil
	}
}

// guarded runs the lease guard right before each mutating call of the IAM client.
type guarded struct {
	resources.IAM
	guard func() error
}

func (g guarded) CreateRole(ctx context.Context, name string, trust []string, managedBy string, tags map[string]string) (resources.Role, error) {
	if err := g.guard(); err != nil {
		return resources.Role{}, err
	}
	role, err := g.IAM.CreateRole(ctx, name, trust, managedBy, tags)
	var api smithy.APIError
	if errors.As(err, &api) && api.ErrorCode() == "EntityAlreadyExists" {
		// IAM is eventually consistent: an earlier attempt of this step created the
		// role and GetRole did not see it yet. If it is ours, go on with it.
		if existing, gerr := g.IAM.GetRole(ctx, name); gerr == nil && existing.ManagedBy == managedBy {
			return existing, nil
		}
	}
	return role, err
}

func (g guarded) UpdateTrust(ctx context.Context, name string, trust []string) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.IAM.UpdateTrust(ctx, name, trust)
}

func (g guarded) PutPolicy(ctx context.Context, role, name string, doc map[string]any) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.IAM.PutPolicy(ctx, role, name, doc)
}

func (g guarded) AttachManagedPolicy(ctx context.Context, role, arn string) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.IAM.AttachManagedPolicy(ctx, role, arn)
}

func (g guarded) DetachManagedPolicy(ctx context.Context, role, arn string) error {
	if err := g.guard(); err != nil {
		return err
	}
	return g.IAM.DetachManagedPolicy(ctx, role, arn)
}

// WaitRole is a read: it is not guarded.
func (g guarded) WaitRole(ctx context.Context, name string) error {
	if w, ok := g.IAM.(resources.RoleReadiness); ok {
		return w.WaitRole(ctx, name)
	}
	return nil
}

func sameSet(a, b []string) bool {
	x, y := slices.Clone(a), slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(slices.Compact(x), slices.Compact(y))
}

func digest(doc map[string]any) string {
	b, _ := json.Marshal(doc) // maps are written with sorted keys
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func canonical(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "" // unreachable: only strings, bools and slices go in
	}
	return string(b)
}

// safeError is an AWS error whose text is not used (IAM messages can quote the
// policy that was sent): the text is the operation and the error code; Unwrap
// keeps the original for classification.
type safeError struct {
	op  string
	err error
}

func (e *safeError) Error() string { return e.op + ": " + errorCode(e.err) }
func (e *safeError) Unwrap() error { return e.err }

func errorCode(err error) string {
	var api smithy.APIError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline exceeded"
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
