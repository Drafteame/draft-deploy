// Package httpapi holds the RECONCILE_HTTP_API step (X8): it wraps
// httpapi.Reconcile (internal/httpapi, unchanged) so the change of the HTTP API
// is a recorded step, and RestoreStage, the rollback step that puts the stage
// back on the deployment that was serving before.
//
// # The previous deployment is noted before anything changes
//
// Reconcile reimports the definition, creates a deployment and moves the stage to
// it. Before the step is written, Reconcile (this package's) reads which
// deployment the stage serves and writes it in STEP.desired
// ("previousDeployment"). A re-run after a cut must not take the half-promoted
// deployment as the previous one, so when the ledger of the operation already
// has a RECONCILE_HTTP_API step its recorded value wins (PreviousDeployment).
// RestoreStage (CH-08.3) reads that value from the ledger of the deploy being
// rolled back and moves the stage back with one call; if the stage already serves
// it, it makes no call.
//
// # Repeatable
//
// The step is idempotent (reimport overwrites, a new deployment is created, the
// stage is moved). A cut leaves it INTENT; Resolve with VerifyReconcile reads the
// stage: serving a deployment other than the previous one (and the domain mapping
// in place, when one is desired) is CONFIRMED, otherwise FAILED (not applied) and
// the caller runs Reconcile again with Retry.
//
// # Lease guard
//
// httpapi.Reconcile makes several mutating calls with reads in between, so the
// engine's single guard is not enough: the clients are wrapped and the lease guard
// runs right before each mutation (CreateAPI, EnsureAPIStage, UpdateStageAutoDeploy,
// AddPermission, ReimportAPI, CreateDeployment, PromoteStage, CreateAPIMapping).
// Reads and waits are not guarded.
//
// # Obligations of the caller (G1 / contract)
//
//   - Reconcile calls httpapi.Reconcile with completeLambdas=nil: the aliases the
//     routes point to must already be completed. G1 must order every function step
//     (code, config, version, alias, validation of the stage) BEFORE
//     RECONCILE_HTTP_API.
//   - The invoke permission httpapi.Reconcile adds to each alias
//     (AddAPIGatewayPermission, internal/httpapi, which this task may not change)
//     is sent WITHOUT RevisionId: that package's client has no way to carry it. It
//     is guarded by the lease and read first (EnsureLambdaPermission is
//     idempotent), but a frozen process could still add it after the function
//     changed. The permission only lets the API invoke the alias and is repeated
//     without effect; closing the gap needs a contract change (a RevisionId-aware
//     permissions client in internal/httpapi).
//   - RestoreStage of an API that had no deployment before the deploy (a new API)
//     returns ErrNoPreviousDeployment and restores nothing: rolling back a new API
//     is deleting it, which this step does not do.
//   - A guard that fails inside Call leaves the step UNKNOWN, not INTENT (the
//     engine only recognizes its own guard error); resume resolves it.
//
// # Not irreversible
//
// Routes removed from the definition are not deleted from a live stage: the stage
// keeps serving its current deployment (a snapshot) until PromoteStage, and
// RestoreStage returns to the previous snapshot, so no X5-style gate is needed.
//
// # Telemetry and secrets
//
// The span is the engine's recovery.step (step.kind=RECONCILE_HTTP_API); the
// catalog has no HTTP API attribute and none is added here. Errors from AWS keep
// their class but their text is replaced by the operation and the error code. The
// ledger has the API id, the stage, the definition hash, the git revision and
// deployment ids; no route, CORS value or domain.
//
// # Wiring
//
// NewClient builds the production client with SDK retries off (the engine owns
// the retries); the same client is the Lambda permissions client.
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

// Errors of the steps; distinguish them with errors.Is.
var (
	// ErrInvalidInput: bad input or wiring. Nothing was written.
	ErrInvalidInput = errors.New("httpapi steps: invalid input")
	// ErrNoPreviousDeployment: the operation has no recorded previous deployment
	// to go back to (the API had none, or it was never reconciled).
	ErrNoPreviousDeployment = errors.New("httpapi steps: there is no previous deployment recorded")
)

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrInvalidInput) || errors.Is(err, ErrNoPreviousDeployment) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// Runner is what the steps need from *engine.Engine.
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
}

// Ledger lists the steps of an operation (*store.Store).
type Ledger interface {
	ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
}

// Config configures New.
type Config struct {
	Engine Runner
	// API is the HTTP API client; it may also implement the optional interfaces of
	// internal/httpapi (mapping reader and writer, API creator, stage ensurer,
	// deployment readiness). Build the production one with NewClient.
	API apiv2.APIGatewayV2
	// Permissions adds the API Gateway invoke permission to the Lambda aliases
	// (NewClient's client is both).
	Permissions apiv2.LambdaPermissions
	// Ledger, PK and OpID find the previous deployment recorded by this operation.
	Ledger Ledger
	PK     string
	OpID   string
	// Guard is the lease guard (G1 passes lease.Guard). Required.
	Guard func() error
}

// Steps builds the HTTP API steps of ONE operation.
type Steps struct {
	run    Runner
	api    gateway
	perms  apiv2.LambdaPermissions
	ledger Ledger
	pk     string
	opID   string
	guard  func() error
}

// New validates cfg.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.API == nil || cfg.Ledger == nil || cfg.PK == "" || cfg.OpID == "" || cfg.Guard == nil {
		return nil, fmt.Errorf("%w: an engine, an API client, the ledger, the partition, the operation id and the lease guard are required", ErrInvalidInput)
	}
	s := &Steps{run: cfg.Engine, ledger: cfg.Ledger, pk: cfg.PK, opID: cfg.OpID, guard: cfg.Guard}
	s.api = gateway{c: cfg.API, guard: cfg.Guard}
	if cfg.Permissions != nil {
		s.perms = permissions{p: cfg.Permissions, guard: cfg.Guard}
	}
	return s, nil
}

// NewClient is the production HTTP API client (also the Lambda permissions
// client) with the SDK retryer off. account is the AWS account id.
func NewClient(cfg aws.Config, account string) *apiv2.AWSClient {
	cfg.RetryMaxAttempts = 1
	cfg.Retryer = func() aws.Retryer { return aws.NopRetryer{} }
	return apiv2.NewAWSClientWithLambda(cfg, account, lambdaclient.ClassicLambda(cfg, nil))
}

// ReconcileInput describes one RECONCILE_HTTP_API step.
type ReconcileInput struct {
	// Desired is the compiled HTTP API (httpapi.Compile).
	Desired apiv2.Desired
	// Revision is the git revision written in the deployment description. Required.
	Revision string
	// Retry is the explicit retry of a step that verify found not applied (the
	// previous step is FAILED).
	Retry bool
	// Origin is the branch and trigger of this deploy, recorded with its routes so a
	// later deploy knows who declared each one (see Declarations).
	Origin apiv2.Origin
}

func (in ReconcileInput) validate() error {
	switch {
	case in.Desired.APIID == "" && in.Desired.Name == "":
		return fmt.Errorf("%w: the API needs an id or a name", ErrInvalidInput)
	case in.Revision == "":
		return fmt.Errorf("%w: the revision is required", ErrInvalidInput)
	}
	return nil
}

const (
	actionReconcile = "reconcile"
	actionRestore   = "restore"
)

// Reconcile reads the deployment the stage serves, records it in the step and
// reconciles the HTTP API (see the package documentation).
func (s *Steps) Reconcile(ctx context.Context, in ReconcileInput) (engine.Result, error) {
	if err := in.validate(); err != nil {
		return engine.Result{}, err
	}
	desired, err := s.resolve(ctx, in.Desired)
	if err != nil {
		return engine.Result{}, err
	}
	previous, recorded, err := s.PreviousDeployment(ctx, s.opID)
	if err != nil {
		return engine.Result{}, err
	}
	if !recorded {
		if previous, err = s.activeDeployment(ctx, desired); err != nil {
			return engine.Result{}, err
		}
	}
	return s.run.Run(ctx, engine.Spec{
		Kind: model.StepReconcileHTTPAPI,
		Desired: canonical(map[string]any{
			"action": actionReconcile, "apiId": desired.APIID, "name": desired.Name, "stage": string(apiv2.DefaultStage),
			"openapiHash": desired.Hash, "revision": in.Revision, "previousDeployment": previous,
			"routes": routeKeys(in.Desired.Routes), "branch": in.Origin.Branch, "trigger": in.Origin.Trigger,
		}),
		AfterFailed: in.Retry,
		Verify:      s.VerifyReconcile(in.Desired, previous),
		Call: func(ctx context.Context) (string, error) {
			res, err := apiv2.Reconcile(ctx, s.api, s.perms, desired, in.Revision, nil)
			if err != nil {
				return "", safe("Reconcile", err)
			}
			return canonical(map[string]any{
				"apiId": res.APIID, "previousDeployment": previous, "newDeployment": res.NewDeploymentID,
				"stagePromoted": res.StagePromoted, "mappingCreated": res.MappingCreated,
			}), nil
		},
	})
}

// RestoreInput describes the rollback step.
type RestoreInput struct {
	// Desired identifies the API (id or name); only those fields are used.
	Desired apiv2.Desired
	// DeploymentOp is the operation whose ledger holds the RECONCILE_HTTP_API
	// step to undo (the deploy being rolled back).
	DeploymentOp string
}

// RestoreStage is the rollback step (CH-08.3): the stage goes back to the
// deployment recorded before the deploy promoted. It is a rollback step, so it may
// follow a FAILED step. If the stage already serves it, nothing is called.
func (s *Steps) RestoreStage(ctx context.Context, in RestoreInput) (engine.Result, error) {
	if in.DeploymentOp == "" || (in.Desired.APIID == "" && in.Desired.Name == "") {
		return engine.Result{}, fmt.Errorf("%w: the API and the deploy operation are required", ErrInvalidInput)
	}
	desired, err := s.resolve(ctx, in.Desired)
	if err != nil {
		return engine.Result{}, err
	}
	previous, recorded, err := s.PreviousDeployment(ctx, in.DeploymentOp)
	if err != nil {
		return engine.Result{}, err
	}
	if !recorded || previous == "" || desired.APIID == "" {
		return engine.Result{}, ErrNoPreviousDeployment
	}
	stage := string(apiv2.DefaultStage)
	return s.run.Run(ctx, engine.Spec{
		Kind:        model.StepReconcileHTTPAPI,
		Desired:     canonical(map[string]any{"action": actionRestore, "apiId": desired.APIID, "stage": stage, "deployment": previous}),
		AfterFailed: true,
		Verify: func(ctx context.Context) (bool, string, error) {
			cur, err := s.activeDeployment(ctx, desired)
			return err == nil && cur == previous, canonical(map[string]any{"deployment": previous}), err
		},
		Call: func(ctx context.Context) (string, error) {
			cur, err := s.activeDeployment(ctx, desired)
			if err != nil {
				return "", err
			}
			if cur != previous {
				if err := s.api.PromoteStage(ctx, desired.APIID, stage, previous); err != nil {
					return "", safe("PromoteStage", err)
				}
			}
			return canonical(map[string]any{"deployment": previous}), nil
		},
	})
}

// PreviousDeployment returns the deployment the stage served before the
// RECONCILE_HTTP_API step of operation op, as that step recorded it. recorded is
// false when the operation has no such step; the value can be empty when the API
// had no deployment then.
func (s *Steps) PreviousDeployment(ctx context.Context, op string) (id string, recorded bool, err error) {
	rows, err := s.ledger.ListSteps(ctx, s.pk, op)
	if err != nil {
		return "", false, fmt.Errorf("httpapi steps: read the ledger: %w", err)
	}
	for _, r := range rows {
		if r.Kind != model.StepReconcileHTTPAPI {
			continue
		}
		var d struct {
			Action   string `json:"action"`
			Previous string `json:"previousDeployment"`
		}
		if json.Unmarshal([]byte(r.Desired), &d) == nil && d.Action == actionReconcile {
			return d.Previous, true, nil // the first one is the true "before"
		}
	}
	return "", false, nil
}

// VerifyReconcile reads the API and says whether the reconcile is applied: the
// stage serves a deployment other than previous and, when the definition wants a
// domain mapping, the mapping exists. Use it in Resolve with the previous
// deployment PreviousDeployment returns.
func (s *Steps) VerifyReconcile(desired apiv2.Desired, previous string) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		d, err := s.resolve(ctx, desired)
		if err != nil {
			return false, "", err
		}
		if d.APIID == "" {
			return false, "", nil // the API was never created
		}
		cur, err := s.activeDeployment(ctx, d)
		if err != nil {
			var nf *apiv2.StageNotFoundError
			if errors.As(err, &nf) {
				return false, "", nil
			}
			return false, "", err
		}
		if cur == "" || cur == previous {
			return false, "", nil
		}
		if d.Mapping != nil {
			if d.Mapping.APIID == "" {
				d.Mapping.APIID = d.APIID
			}
			ok, err := s.mappingExists(ctx, *d.Mapping)
			if err != nil || !ok {
				return false, "", err
			}
		}
		return true, canonical(map[string]any{"apiId": d.APIID, "newDeployment": cur}), nil
	}
}

// resolve finds the API id by name when the desired one has none (read only).
// An owned API that does not exist yet keeps an empty id.
func (s *Steps) resolve(ctx context.Context, d apiv2.Desired) (apiv2.Desired, error) {
	if d.Mapping != nil { // Preflight fills the mapping's API id: do not write into the caller's copy
		m := *d.Mapping
		d.Mapping = &m
	}
	out, err := apiv2.Preflight(ctx, s.api.c, d)
	if err != nil {
		return d, safe("Preflight", err)
	}
	return out, nil
}

// activeDeployment is the deployment the default stage serves ("" when the API
// does not exist yet or the stage serves none).
func (s *Steps) activeDeployment(ctx context.Context, d apiv2.Desired) (string, error) {
	if d.APIID == "" {
		return "", nil
	}
	st, err := s.api.c.GetStage(ctx, d.APIID, string(apiv2.DefaultStage))
	if err != nil {
		var api smithy.APIError
		if errors.As(err, &api) && (api.ErrorCode() == "NotFoundException" || api.ErrorCode() == "ResourceNotFoundException") {
			return "", nil // an owned API whose stage is created by the reconcile
		}
		return "", safe("GetStage", err)
	}
	return st.ActiveDeployment, nil
}

func (s *Steps) mappingExists(ctx context.Context, want apiv2.MappingSpec) (bool, error) {
	r, ok := s.api.c.(apiv2.APIMappingReader)
	if !ok {
		return false, fmt.Errorf("%w: the client cannot read API mappings", ErrInvalidInput)
	}
	for token := ""; ; {
		page, err := r.ListAPIMappings(ctx, want.DomainName, token)
		if err != nil {
			return false, safe("ListApiMappings", err)
		}
		for _, m := range page.Items {
			if m.Key == want.Key {
				return apiv2.CompareMapping(want, &m) == apiv2.MappingNoop, nil
			}
		}
		if page.Next == "" {
			return false, nil
		}
		token = page.Next
	}
}

func canonical(v any) string {
	b, err := json.Marshal(v) // maps are written with sorted keys
	if err != nil {
		return "" // unreachable: only strings and bools go in
	}
	return string(b)
}

// safeError is an AWS error reduced to the operation, the error code and the message
// AWS sent, so the ledger and the log say why a call was refused, not only its type.
// The message is one line, at most maxErrorMessage bytes, and every word that looks
// like a host name, a path, an ARN or an e-mail is replaced (a domain name must never
// reach the ledger or telemetry). Unwrap keeps the original for classification.
type safeError struct {
	op  string
	err error
}

func (e *safeError) Error() string {
	if msg := errorMessage(e.err); msg != "" {
		return e.op + ": " + errorCode(e.err) + ": " + msg
	}
	return e.op + ": " + errorCode(e.err)
}
func (e *safeError) Unwrap() error { return e.err }

const maxErrorMessage = 300

// errorMessage is the message of an AWS API error as described on safeError; it is empty
// for any other error.
func errorMessage(err error) string {
	var api smithy.APIError
	if !errors.As(err, &api) {
		return ""
	}
	words := strings.Fields(api.ErrorMessage())
	for i, w := range words {
		if strings.ContainsAny(strings.TrimRight(w, ".,;:"), "./:@\\") {
			words[i] = "<redacted>"
		}
	}
	msg := strings.Join(words, " ")
	if len(msg) > maxErrorMessage {
		msg = strings.ToValidUTF8(msg[:maxErrorMessage], "") + "..."
	}
	return msg
}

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
