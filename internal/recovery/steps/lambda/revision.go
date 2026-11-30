package lambda

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// # RevisionId (X7)
//
// Lambda gives every function a RevisionId that changes with each modification.
// Revisions closes the cycle that makes a frozen process harmless: the lease
// fences DynamoDB, but Lambda does not know our lease, so a call that was already
// about to go out would go out. With a RevisionId read BEFORE the freeze, Lambda
// rejects it (412 PreconditionFailed) when somebody else touched the function.
//
// The cycle, per function:
//
//  1. Read: Seed (the Snapshot.RevisionID that L1 observed) or Observe (reads
//     $LATEST now).
//  2. Save: Revisions keeps the value; a mutation without one is refused
//     (ErrRevisionRequired) before any step or AWS call.
//  3. Send: the step carries it (Code, SettingsChange, Publish: RevisionID) and
//     so do AddPermission and RemovePermission. The Guard and the single attempt
//     (RetryMaxAttempts=1) are the ones of X3: nothing but the call after Guard.
//  4. Refresh: after UpdateFunctionCode and UpdateFunctionConfiguration the value
//     is the SETTLED RevisionId of $LATEST, delivered by X3 through
//     Config.OnRevision (Revisions.OnRevision) once the settled configuration
//     matched what the step requested (the RevisionId in the response of the
//     call is stale: AWS moves it on settle, T0 run d15f566a). No extra read.
//     If the settled configuration does not match (a foreign change of a
//     requested field) the callback is not called and the value is dropped. A
//     foreign change of a field the step did not request is not detectable and
//     is adopted. Only if the callback did not arrive (a step that Verify
//     closed, a settled configuration without RevisionId) the value is re-read
//     from $LATEST.
//     RESIDUAL WINDOW: PublishVersion returns the RevisionId of the NEW VERSION
//     and AddPermission/RemovePermission return none, so after them the refresh
//     is a read of $LATEST, which can adopt the revision of another actor that
//     changed the function between our call and the read. If the read fails the
//     value is dropped.
//  5. After a 412, or any step that did not end CONFIRMED, the value is dropped.
//     A 412 is never retried with the same RevisionId (the engine does not either).
//     The step is FAILED, or CONFIRMED if Verify finds that AWS already has what
//     was asked (for instance our own earlier attempt moved the revision). The
//     next step needs a fresh Observe or Seed: the caller re-observes and builds a
//     NEW step; the engine never rereads inside the same step.
//
// What is covered: UpdateFunctionCode, UpdateFunctionConfiguration, PublishVersion,
// AddPermission and RemovePermission. Not covered (these calls do not carry a
// RevisionId): concurrency, asynchronous invocation, tags, create and delete;
// for those the final verification against AWS remains. Measured in T0: reserved
// and provisioned concurrency and tag/untag DO move the RevisionId of $LATEST
// although they do not carry it, so a later call with the saved value gets a 412.
//
// Permissions have no step kind of their own: X8 runs them inside its steps
// (RECONCILE_HTTP_API, SYNC_TRIGGERS), in Spec.Call, and owns their Spec.Verify.
// Revisions.AddPermission and RemovePermission are the guarded calls it uses,
// ONLY inside the Spec.Call of an engine step, with a Spec.Verify that READS the
// resource policy. Do not retry them blindly: an AddPermission whose response was
// lost and is sent again answers ResourceConflictException ("statement id already
// exists"), which the engine classifies as a retryable conflict although the
// permission is there; and a RemovePermission sent again answers not found.
// Measured in T0: a permission change does NOT move the RevisionId of $LATEST or
// of the configuration (update_with_pre_permission_revision accepted); a
// permission with a QUALIFIER that is an alias moves the RevisionId of the ALIAS
// (permissions_qualifier_revision, remove/add_permission_qualified_alias), and
// that is the one the call must carry.

// ErrRevisionRequired: a mutation without a RevisionId. Nothing was written and
// AWS was not called.
var ErrRevisionRequired = fmt.Errorf("%w: no RevisionId known for the function, Seed or Observe it first", ErrInvalidParams)

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrRevisionRequired) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// IsStaleRevision says that err is Lambda's 412 (PreconditionFailed): the
// RevisionId that the call carried is not the current one.
func IsStaleRevision(err error) bool {
	var api smithy.APIError
	if errors.As(err, &api) {
		switch api.ErrorCode() {
		case "PreconditionFailedException", "PreconditionFailed":
			return true
		}
	}
	var st interface{ HTTPStatusCode() int }
	return errors.As(err, &st) && st.HTTPStatusCode() == 412
}

// Revisions tracks the RevisionId of each function of ONE operation. Steps of an
// operation run one at a time; the mutex only protects the map.
type Revisions struct {
	s         *Steps
	mu        sync.Mutex
	rev       map[string]string
	delivered map[string]bool // OnRevision gave the value during the current step
}

// NewRevisions returns an empty tracker. Build the steps with
// Config.OnRevision = r.OnRevision and then call Bind(steps).
func NewRevisions() *Revisions {
	return &Revisions{rev: map[string]string{}, delivered: map[string]bool{}}
}

// Bind sets the steps that the wrappers and Observe use. It returns r.
func (r *Revisions) Bind(s *Steps) *Revisions {
	r.s = s
	return r
}

// OnRevision is the Config.OnRevision of the steps: it saves the RevisionId of the
// output of our own UpdateFunctionCode or UpdateFunctionConfiguration.
func (r *Revisions) OnRevision(function, revisionID string) {
	if revisionID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rev[function], r.delivered[function] = revisionID, true
}

func (r *Revisions) resetDelivered(function string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.delivered, function)
}

func (r *Revisions) wasDelivered(function string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.delivered[function]
}

// Seed saves the RevisionId a caller observed (Snapshot.RevisionID). An empty
// value forgets the function.
func (r *Revisions) Seed(function, revisionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if revisionID == "" {
		delete(r.rev, function)
		return
	}
	r.rev[function] = revisionID
}

// Current is the saved RevisionId, or "".
func (r *Revisions) Current(function string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rev[function]
}

// Forget drops the saved value: the next mutation needs Seed or Observe.
func (r *Revisions) Forget(function string) { r.Seed(function, "") }

// Observe reads the RevisionId of $LATEST now and saves it. It is what the caller
// runs before it builds a NEW step after a 412.
func (r *Revisions) Observe(ctx context.Context, function string) (string, error) {
	cfg, err := r.s.getFunction(ctx, function, "")
	if err != nil {
		return "", err
	}
	id := aws.ToString(cfg.RevisionId)
	if id == "" {
		return "", fmt.Errorf("lambda steps: GetFunction(%s) returned no RevisionId", function)
	}
	r.Seed(function, id)
	return id, nil
}

func (r *Revisions) need(function, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if id := r.Current(function); id != "" {
		return id, nil
	}
	return "", ErrRevisionRequired
}

// after applies the end of a step: refresh when it was CONFIRMED, drop otherwise.
func (r *Revisions) after(ctx context.Context, function string, res engine.Result) {
	if res.Status != model.StepConfirmed {
		r.Forget(function)
		return
	}
	if r.wasDelivered(function) {
		return // the revision of our own output, no read
	}
	if _, err := r.Observe(ctx, function); err != nil {
		r.Forget(function) // not fatal: the next mutation asks for Observe
	}
}

// UpdateCode is Steps.UpdateCode carrying the saved RevisionId.
func (r *Revisions) UpdateCode(ctx context.Context, c Code) (engine.Result, error) {
	id, err := r.need(c.Function, c.RevisionID)
	if err != nil {
		return engine.Result{}, err
	}
	c.RevisionID = id
	r.resetDelivered(c.Function)
	res, err := r.s.UpdateCode(ctx, c)
	r.after(ctx, c.Function, res)
	return res, err
}

// UpdateSettings is Steps.UpdateSettings carrying the saved RevisionId.
func (r *Revisions) UpdateSettings(ctx context.Context, c SettingsChange) (engine.Result, error) {
	id, err := r.need(c.Function, c.RevisionID)
	if err != nil {
		return engine.Result{}, err
	}
	c.RevisionID = id
	r.resetDelivered(c.Function)
	res, err := r.s.UpdateSettings(ctx, c)
	r.after(ctx, c.Function, res)
	return res, err
}

// Publish is Steps.Publish carrying the saved RevisionId.
func (r *Revisions) Publish(ctx context.Context, p Publish) (PublishResult, error) {
	id, err := r.need(p.Function, p.RevisionID)
	if err != nil {
		return PublishResult{}, err
	}
	p.RevisionID = id
	r.resetDelivered(p.Function)
	res, err := r.s.Publish(ctx, p)
	r.after(ctx, p.Function, res.Result)
	return res, err
}

// PermissionGrant is an AddPermission call.
type PermissionGrant struct {
	Function      string
	StatementID   string
	Action        string
	Principal     string
	SourceARN     string
	SourceAccount string
	Qualifier     string
	// RevisionID overrides the saved one when not empty.
	RevisionID string
}

// PermissionRevoke is a RemovePermission call.
type PermissionRevoke struct {
	Function    string
	StatementID string
	Qualifier   string
	RevisionID  string // overrides the saved one when not empty
}

// permissionDone applies the result of a permission call. A refused call that
// certainly changed nothing and that the engine retries (throttling, a conflict
// that is not a 412) keeps the value, because the same Call runs again with the
// same RevisionId. Anything else drops it: after a 412 or an ambiguous answer
// the value is stale or unknown. After a success it is re-read.
func (r *Revisions) permissionDone(ctx context.Context, function string, err error) {
	switch {
	case err == nil:
		if _, oerr := r.Observe(ctx, function); oerr != nil {
			r.Forget(function)
		}
	case IsStaleRevision(err):
		r.Forget(function)
	default:
		switch telemetry.ClassifyError(err) {
		case telemetry.ClassThrottle, telemetry.ClassConflict:
		default:
			r.Forget(function)
		}
	}
}

// AddPermission calls Lambda AddPermission with the saved RevisionId, behind the
// lease Guard (rule 5) and with a single SDK attempt. It is meant to run inside
// the Spec.Call of an X8 step, whose engine owns the retries and the Verify. A
// 412 is returned as it is (IsStaleRevision) and drops the saved value.
func (r *Revisions) AddPermission(ctx context.Context, api awsapi.LambdaPermissions, g PermissionGrant) error {
	if g.Function == "" || g.StatementID == "" || g.Action == "" || g.Principal == "" {
		return fmt.Errorf("%w: function, statement id, action and principal are required", ErrInvalidParams)
	}
	id, err := r.need(g.Function, g.RevisionID)
	if err != nil {
		return err
	}
	in := &awslambda.AddPermissionInput{
		FunctionName: aws.String(g.Function), StatementId: aws.String(g.StatementID), Action: aws.String(g.Action),
		Principal: aws.String(g.Principal), RevisionId: aws.String(id),
	}
	if g.SourceARN != "" {
		in.SourceArn = aws.String(g.SourceARN)
	}
	if g.SourceAccount != "" {
		in.SourceAccount = aws.String(g.SourceAccount)
	}
	if g.Qualifier != "" {
		in.Qualifier = aws.String(g.Qualifier)
	}
	telemetry.Annotate(ctx, telemetry.LambdaRevisionBefore(id))
	if err := r.s.guard(); err != nil { // rule 5: nothing between the guard and the call
		return err
	}
	_, err = api.AddPermission(ctx, in, singleAttempt)
	err = safe("AddPermission", err)
	r.permissionDone(ctx, g.Function, err)
	r.annotateAfter(ctx, g.Function, err)
	return err
}

// RemovePermission is AddPermission for RemovePermission.
func (r *Revisions) RemovePermission(ctx context.Context, api awsapi.LambdaPermissions, g PermissionRevoke) error {
	if g.Function == "" || g.StatementID == "" {
		return fmt.Errorf("%w: function and statement id are required", ErrInvalidParams)
	}
	id, err := r.need(g.Function, g.RevisionID)
	if err != nil {
		return err
	}
	in := &awslambda.RemovePermissionInput{FunctionName: aws.String(g.Function), StatementId: aws.String(g.StatementID), RevisionId: aws.String(id)}
	if g.Qualifier != "" {
		in.Qualifier = aws.String(g.Qualifier)
	}
	telemetry.Annotate(ctx, telemetry.LambdaRevisionBefore(id))
	if err := r.s.guard(); err != nil { // rule 5: nothing between the guard and the call
		return err
	}
	_, err = api.RemovePermission(ctx, in, singleAttempt)
	err = safe("RemovePermission", err)
	r.permissionDone(ctx, g.Function, err)
	r.annotateAfter(ctx, g.Function, err)
	return err
}

func (r *Revisions) annotateAfter(ctx context.Context, function string, err error) {
	if id := r.Current(function); err == nil && id != "" {
		telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(id))
	}
}
