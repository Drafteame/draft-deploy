package recover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// StatusSchemaVersion is the version of the JSON written by `status --json` and
// `status --blocked --json`. Fields are only ever added within a version; a
// rename, removal or change of meaning bumps it.
const StatusSchemaVersion = 1

// StatusStore is what `status` reads. *store.Store satisfies it. Every method
// is a consistent read; status never writes.
type StatusStore interface {
	GetState(ctx context.Context, pk string) (model.State, error)
	GetOp(ctx context.Context, pk, opID string) (model.Op, error)
	ListSteps(ctx context.Context, pk, opID string) ([]model.Step, error)
}

// StatusReader answers `status` and `status --blocked`.
type StatusReader struct {
	store   StatusStore
	scanner statusScanner
	table   string
	now     func() time.Time
}

// NewStatusReader returns a reader. scanner may be nil when only per-service
// status is needed; now defaults to time.Now.
func NewStatusReader(st StatusStore, scanner statusScanner, table string, now func() time.Time) *StatusReader {
	if now == nil {
		now = time.Now
	}
	return &StatusReader{store: st, scanner: scanner, table: table, now: now}
}

// StatusRequest identifies one service/stage.
type StatusRequest struct {
	Account, Region, Service, Stage string
}

// StatusLease is who holds the reservation of a service.
//
// JSON: owner, runId ("<github run>/<attempt>"), epoch, expiresAtMs (epoch
// milliseconds, UTC) and expired (computed against the clock of the reader).
type StatusLease struct {
	Owner       string `json:"owner"`
	RunID       string `json:"runId,omitempty"`
	Epoch       int64  `json:"epoch"`
	ExpiresAtMs int64  `json:"expiresAtMs,omitempty"`
	Expired     bool   `json:"expired"`
}

// StatusOperation is the active operation of a service.
type StatusOperation struct {
	ID             string          `json:"id"`
	Kind           model.OpKind    `json:"kind"`
	Status         model.OpStatus  `json:"status"`
	Phase          model.Phase     `json:"phase,omitempty"`
	Direction      model.Direction `json:"direction"`
	BaseGeneration int64           `json:"baseGeneration"`
	PackageRef     string          `json:"packageRef,omitempty"`
	// ReleaseSHA is the commit of the release that created the operation
	// (Op.ReleaseSHA). Optional: absent on operations created before it existed.
	ReleaseSHA string `json:"releaseSha,omitempty"`
	// TraceID is the trace id of the FIRST run of the operation (from
	// Op.TraceParent), to open it in Datadog. Optional: absent when the
	// operation was recorded without tracing.
	TraceID string `json:"traceId,omitempty"`
}

// StatusLive says who has the service live: the operation that closed the current generation, i.e. the one that left the
// aliases as they are now.
//
// JSON: actor, branch, trigger (manual, merge, tag or recover), releaseSha, releaseVersion, finishedAt (RFC 3339, UTC), generation, plus kind and
// status of that operation. Only generation, kind and status are always present: the rest is omitted when the operation did not
// record it (an operation created before the field existed, or by a run that had none).
//
// A ROLLED_BACK close counts as the live one too: the service was restored to the release before it, but it is that operation
// that closed the generation, and its actor and commit are those of the deploy that was rolled back. Read status before
// deciding what a consumer says to a person.
type StatusLive struct {
	Actor          string         `json:"actor,omitempty"`
	Branch         string         `json:"branch,omitempty"`
	Trigger        string         `json:"trigger,omitempty"`
	ReleaseSHA     string         `json:"releaseSha,omitempty"`
	ReleaseVersion string         `json:"releaseVersion,omitempty"`
	FinishedAt     string         `json:"finishedAt,omitempty"`
	Generation     int64          `json:"generation"`
	Kind           model.OpKind   `json:"kind"`
	Status         model.OpStatus `json:"status"`
}

// statusClosedOpLister is what a StatusStore may also offer (*store.Store does): the operations that closed a generation. A
// store without it shows no `live`.
type statusClosedOpLister interface {
	ListOpsClosedAt(ctx context.Context, pk string, gen int64) ([]model.Op, error)
}

// liveOf reads the operation that closed the current generation. It is nil (and no warning) when there is none to name: the
// service never closed a deploy, or its last close was an onboarding, an adoption or an exit, which are not a deploy of anyone's
// version. More than one closer is a corrupted ledger: no guess, a warning.
func (r *StatusReader) liveOf(ctx context.Context, pk string, state model.State) (*StatusLive, string) {
	lister, ok := r.store.(statusClosedOpLister)
	if !ok || state.Generation < 1 || state.Exited {
		return nil, ""
	}
	ops, err := lister.ListOpsClosedAt(ctx, pk, state.Generation)
	if err != nil {
		return nil, fmt.Sprintf("who has the service live could not be read: %v", err)
	}
	switch len(ops) {
	case 0:
		return nil, ""
	case 1:
	default:
		return nil, fmt.Sprintf("%d operations closed generation %d: who has the service live was not told", len(ops), state.Generation)
	}
	op := ops[0]
	if op.Kind != model.OpKindDeploy && op.Kind != model.OpKindRevert {
		return nil, ""
	}
	live := &StatusLive{
		Actor: op.Actor, Branch: op.Branch, Trigger: op.Trigger, ReleaseSHA: op.ReleaseSHA, ReleaseVersion: op.ReleaseVersion,
		Generation: state.Generation, Kind: op.Kind, Status: op.Status,
	}
	if op.ClosedAt > 0 {
		live.FinishedAt = time.UnixMilli(op.ClosedAt).UTC().Format(time.RFC3339)
	}
	return live, ""
}

// statusTraceID returns the trace id inside a stored W3C traceparent, or "".
func statusTraceID(traceParent string) string {
	link, ok := telemetry.LinkFromTraceParent(traceParent)
	if !ok {
		return ""
	}
	return link.SpanContext.TraceID().String()
}

// StatusStep is one recorded step of the active operation.
type StatusStep struct {
	Number  int64            `json:"number"`
	Kind    model.StepKind   `json:"kind"`
	Status  model.StepStatus `json:"status"`
	Desired string           `json:"desired,omitempty"`
	Result  string           `json:"result,omitempty"`
	// Function is the lane of the step (Step.function, contract-14/15). Optional: empty for a global step.
	Function string `json:"function,omitempty"`
	// FailureCause is why the run stopped at this global step (additive, optional).
	FailureCause string `json:"failureCause,omitempty"`
}

// StatusFunction is the state of ONE function (one lane) of the active operation, derived from its ledger rows
// only: `status` never calls AWS (design 3.1; resume and rollback read AWS to confirm it).
//
// JSON: function, state (BUILDING | BUILT | MOVED | STAGE_VALIDATED | AT_100 | SERVICE_VALIDATED), lastStep
// (number of the last row of the lane), open (number of the INTENT/UNKNOWN row of the lane, omitted when none).
type StatusFunction struct {
	Function string `json:"function"`
	State    string `json:"state"`
	LastStep int64  `json:"lastStep"`
	Open     int64  `json:"open,omitempty"`
}

// StatusLaneFailure is the recorded cause of one failed lane.
type StatusLaneFailure struct {
	Function string `json:"function"`
	Cause    string `json:"cause"`
}

// statusFunctionLister is what a StatusStore may also offer (*store.Store does): the FUNCTION rows of
// an operation, for the lane failures. A store without it shows none.
type statusFunctionLister interface {
	ListFunctions(ctx context.Context, pk, opID string) ([]model.FunctionRow, error)
}

// StatusBlock says why a service is blocked, in words, and what to run.
//
// JSON: reason (the model.BlockReason code, empty when unknown), message,
// blockedStep (0 when unknown), step (the blocked step, null when it is not
// recorded) and suggestedCommand.
type StatusBlock struct {
	Reason           model.BlockReason `json:"reason"`
	Message          string            `json:"message"`
	BlockedStep      int64             `json:"blockedStep"`
	Step             *StatusStep       `json:"step"`
	SuggestedCommand string            `json:"suggestedCommand"`
	// AlternativeCommand is the other way out, `rollback`, when SuggestedCommand is `resume` for an operation with no step half done
	// (additive, omitted otherwise).
	AlternativeCommand string `json:"alternativeCommand,omitempty"`
}

// ServiceStatus is the document written by `status --json`.
//
// Schema (schemaVersion 1):
//
//	schemaVersion int     always StatusSchemaVersion
//	service, stage, account, region string
//	registered    bool    false when the service has no STATE row (never deployed in recoverable mode)
//	availability  string  AVAILABLE | BUSY | BLOCKED ("" when not registered)
//	generation    int     closed deploys of the service
//	lease         object|null   owner, runId, epoch, expiresAtMs, expired
//	operation     object|null   id, kind, status, phase, direction, baseGeneration, packageRef, traceId (optional)
//	block         object|null   reason, message, blockedStep, step, suggestedCommand
//	live          object|null   who has the service live (additive): actor, branch, trigger, releaseSha, releaseVersion, finishedAt, generation, kind, status; null when not registered or when no deploy closed it
//	interruptedOnboarding bool  optional, true only for an interrupted first deploy: no OP row and the lease expired or has no owner (then suggestedCommand is set)
//	onboardingInProgress  bool  optional, true for a first deploy with no OP row yet whose lease is still valid (no suggestedCommand)
//	suggestedCommand string     optional, only with interruptedOnboarding
//	steps         array   number, kind, status, desired, result, function (optional), in order
//	functions     array   optional, only with lane steps: function, state, lastStep, open (additive, contract-15)
//	warnings      array   only present when something looked inconsistent
type ServiceStatus struct {
	SchemaVersion int                `json:"schemaVersion"`
	Service       string             `json:"service"`
	Stage         string             `json:"stage"`
	Account       string             `json:"account"`
	Region        string             `json:"region"`
	Registered    bool               `json:"registered"`
	Availability  model.Availability `json:"availability"`
	Generation    int64              `json:"generation"`
	Lease         *StatusLease       `json:"lease"`
	Operation     *StatusOperation   `json:"operation"`
	Block         *StatusBlock       `json:"block"`
	// Live is the operation that closed the current generation (additive; null when there is none).
	Live *StatusLive `json:"live"`
	// InterruptedOnboarding is true when the first deploy of the service
	// reserved STATE (BUSY or BLOCKED, generation 0, no OP row for the active
	// operation) and its lease has expired or has no owner. Optional (omitted
	// when false); SuggestedCommand is then `draft-deploy resume ...`.
	InterruptedOnboarding bool `json:"interruptedOnboarding,omitempty"`
	// OnboardingInProgress is true for the same STATE shape while the lease is
	// still valid: a live first deploy between reserving and its final
	// transaction. Optional (omitted when false); never with SuggestedCommand.
	OnboardingInProgress bool         `json:"onboardingInProgress,omitempty"`
	SuggestedCommand     string       `json:"suggestedCommand,omitempty"`
	Steps                []StatusStep `json:"steps"`
	// Functions is the per-function state derived from the ledger (several lanes can be open at once).
	Functions []StatusFunction `json:"functions,omitempty"`
	// LaneFailures is why each lane that failed failed (additive, optional): the function key and the
	// cause the run recorded in its FUNCTION row.
	LaneFailures []StatusLaneFailure `json:"laneFailures,omitempty"`
	Warnings     []string            `json:"warnings,omitempty"`
}

// Service reads the state of one service with consistent reads only.
func (r *StatusReader) Service(ctx context.Context, req StatusRequest) (ServiceStatus, error) {
	out := ServiceStatus{
		SchemaVersion: StatusSchemaVersion,
		Service:       req.Service, Stage: req.Stage, Account: req.Account, Region: req.Region,
		Steps: []StatusStep{},
	}
	pk := model.PartitionKey(req.Account, req.Region, req.Service, req.Stage)
	state, err := r.store.GetState(ctx, pk)
	if errors.Is(err, store.ErrServiceExited) {
		err = nil // status is how an exited service is seen
	}
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return ServiceStatus{}, fmt.Errorf("reading state of %s/%s: %w", req.Service, req.Stage, err)
	}
	out.Registered = true
	out.Availability = state.Availability
	if state.Exited {
		out.Availability = model.AvailabilityExited // the row keeps AVAILABLE; see model.AvailabilityExited
	}
	out.Generation = state.Generation
	var liveWarning string
	out.Live, liveWarning = r.liveOf(ctx, pk, state)
	if liveWarning != "" {
		out.Warnings = append(out.Warnings, liveWarning)
	}
	if state.LeaseOwner != "" {
		out.Lease = &StatusLease{
			Owner: state.LeaseOwner, RunID: state.LeaseRunID, Epoch: state.LeaseEpoch,
			ExpiresAtMs: state.LeaseExpiresAt,
			Expired:     state.LeaseExpiresAt <= r.now().UnixMilli(),
		}
	}
	if state.ActiveOperationID == "" {
		if state.Availability != model.AvailabilityAvailable {
			out.Warnings = append(out.Warnings, fmt.Sprintf("service is %s but has no active operation", state.Availability))
		}
		return out, nil
	}
	op, err := r.store.GetOp(ctx, pk, state.ActiveOperationID)
	if errors.Is(err, store.ErrNotFound) && statusInterruptedOnboarding(state) {
		if statusLeaseLive(state, r.now().UnixMilli()) {
			out.OnboardingInProgress = true
			return out, nil
		}
		out.InterruptedOnboarding = true
		out.SuggestedCommand = statusResumeCommand(req.Service, req.Stage)
		return out, nil
	}
	if errors.Is(err, store.ErrNotFound) {
		out.Warnings = append(out.Warnings, fmt.Sprintf("active operation %s has no OP row", state.ActiveOperationID))
		out.Block = statusBlockOf(state, nil, nil, req)
		return out, nil
	}
	if err != nil {
		return ServiceStatus{}, fmt.Errorf("reading operation %s: %w", state.ActiveOperationID, err)
	}
	steps, err := r.store.ListSteps(ctx, pk, state.ActiveOperationID)
	if err != nil {
		return ServiceStatus{}, fmt.Errorf("reading steps of %s: %w", state.ActiveOperationID, err)
	}
	for _, s := range steps {
		out.Steps = append(out.Steps, statusStepOf(s))
	}
	out.Operation = &StatusOperation{
		ID: state.ActiveOperationID, Kind: op.Kind, Status: op.Status, Phase: op.Phase,
		Direction: op.Direction, BaseGeneration: op.BaseGeneration, PackageRef: op.PackageRef, ReleaseSHA: op.ReleaseSHA,
		TraceID: statusTraceID(op.TraceParent),
	}
	out.Block = statusBlockOf(state, &op, out.Steps, req)
	if fl, ok := r.store.(statusFunctionLister); ok {
		rows, ferr := fl.ListFunctions(ctx, pk, state.ActiveOperationID)
		if ferr != nil {
			out.Warnings = append(out.Warnings, fmt.Sprintf("the lane failures could not be read: %v", ferr))
		}
		for _, row := range rows {
			if row.FailureCause != "" {
				_, key, _ := strings.Cut(row.SK, "#FUNCTION#")
				out.LaneFailures = append(out.LaneFailures, StatusLaneFailure{Function: key, Cause: row.FailureCause})
			}
		}
	}
	return out, nil
}

// statusInterruptedOnboarding recognises an onboarding that died after
// reserving: BUSY or BLOCKED with generation 0, whose active OP row is missing
// (the caller has checked the missing row). A missing OP at generation > 0 is
// not an onboarding and stays a read problem.
func statusInterruptedOnboarding(st model.State) bool {
	return st.Generation == 0 && (st.Availability == model.AvailabilityBusy || st.Availability == model.AvailabilityBlocked)
}

// statusLeaseLive reports whether STATE carries a lease owner whose lease has
// not expired at nowMs. A live onboarding keeps STATE BUSY, generation 0 and no
// OP row for its whole window, so only a dead lease means it was interrupted.
// The same expiry comparison as StatusLease.Expired.
func statusLeaseLive(st model.State, nowMs int64) bool {
	return st.LeaseOwner != "" && st.LeaseExpiresAt > nowMs
}

func statusResumeCommand(service, stage string) string {
	return fmt.Sprintf("draft-deploy resume --service-name %s --stage %s", service, stage)
}

func statusStepOf(s model.Step) StatusStep {
	n := int64(0)
	if _, tail, ok := strings.Cut(s.SK, "#STEP#"); ok {
		n, _ = strconv.ParseInt(tail, 10, 64)
	}
	return StatusStep{Number: n, Kind: s.Kind, Status: s.Status, Desired: s.Desired, Result: s.Result, Function: s.Function, FailureCause: s.FailureCause}
}

// statusFunctionsOf derives the state of each lane from the rows, in order of first appearance. Only lane steps
// count (a global step names no function, TAKEOVER is not a step). The state is the furthest point the lane
// CONFIRMED (design 3.1): a FAILED or open row does not advance it; `open` says there is one.
func statusFunctionsOf(steps []StatusStep) []StatusFunction {
	var order []string
	byFn := map[string]*StatusFunction{}
	moved, at100, staged, built := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]map[model.StepKind]bool{}
	validated := map[string]bool{}
	for _, st := range steps {
		if st.Function == "" || st.Kind == model.StepTakeover {
			continue
		}
		f := byFn[st.Function]
		if f == nil {
			f = &StatusFunction{Function: st.Function}
			byFn[st.Function] = f
			order = append(order, st.Function)
		}
		f.LastStep = st.Number
		f.Open = 0
		if st.Status == model.StepIntent || st.Status == model.StepUnknown {
			f.Open = st.Number
		}
		confirmed := st.Status == model.StepConfirmed
		switch st.Kind {
		case model.StepUpdateAlias:
			moved[st.Function] = true // any row: INTENT may have landed, and resume reads AWS to say
			staged[st.Function] = false
			var d struct {
				GreenPercent int `json:"greenPercent"`
			}
			if confirmed && json.Unmarshal([]byte(st.Desired), &d) == nil && d.GreenPercent == 100 {
				at100[st.Function] = true
			}
		case model.StepValidateStage:
			if confirmed && moved[st.Function] {
				staged[st.Function] = true
			}
		case model.StepValidateService:
			if confirmed {
				validated[st.Function] = true
			}
		case model.StepPublishVersion, model.StepPreflight:
			if confirmed {
				if built[st.Function] == nil {
					built[st.Function] = map[model.StepKind]bool{}
				}
				built[st.Function][st.Kind] = true
			}
		}
	}
	out := make([]StatusFunction, 0, len(order))
	for _, name := range order {
		f := byFn[name]
		switch b := built[name]; {
		case validated[name]:
			f.State = "SERVICE_VALIDATED"
		case at100[name]:
			f.State = "AT_100"
		case staged[name]:
			f.State = "STAGE_VALIDATED"
		case moved[name]:
			f.State = "MOVED"
		case b[model.StepPublishVersion] && b[model.StepPreflight]:
			f.State = "BUILT"
		default:
			f.State = "BUILDING"
		}
		out = append(out, *f)
	}
	return out
}

// statusBlockOf builds the block section, or nil when nothing is blocked.
func statusBlockOf(state model.State, op *model.Op, steps []StatusStep, req StatusRequest) *StatusBlock {
	blocked := state.Availability == model.AvailabilityBlocked || (op != nil && op.Status == model.OpBlocked)
	if !blocked {
		return nil
	}
	b := &StatusBlock{}
	if op != nil {
		b.Reason = op.BlockReason
		b.BlockedStep = op.BlockedStep
	}
	b.Message = statusReasonText(b.Reason)
	b.SuggestedCommand = statusSuggestedCommand(b.Reason, req.Service, req.Stage)
	if op != nil && op.Status == model.OpBlocked && b.Reason != model.BlockDrift && statusIsAdopt(b.SuggestedCommand) && statusNothingHalfDone(steps) {
		// Stopped from outside with every step closed: nothing is drifted or half applied, so adopt (which accepts what AWS holds)
		// is wrong. The operation is open and `resume` or `rollback` take it, the same commands the interrupted outcome names.
		b.Message = "the deploy was stopped from outside and no step is half done; the operation is still open"
		b.SuggestedCommand = statusResumeCommand(req.Service, req.Stage)
		b.AlternativeCommand = fmt.Sprintf("draft-deploy rollback --service-name %s --stage %s", req.Service, req.Stage)
	}
	for i := range steps {
		if steps[i].Number == b.BlockedStep && b.BlockedStep != 0 {
			b.Step = &steps[i]
		}
	}
	return b
}

func statusIsAdopt(cmd string) bool { return strings.HasPrefix(cmd, "draft-deploy adopt ") }

// statusNothingHalfDone: the ledger has steps and none is INTENT or UNKNOWN.
func statusNothingHalfDone(steps []StatusStep) bool {
	for _, st := range steps {
		if st.Status == model.StepIntent || st.Status == model.StepUnknown {
			return false
		}
	}
	return true
}

// WriteJSON writes the status as indented JSON.
func (s ServiceStatus) WriteJSON(w io.Writer) error {
	return statusWriteJSON(w, s)
}

func statusWriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return fmt.Errorf("writing JSON: %w", err)
	}
	return nil
}

// WriteText writes the human readable status.
func (s ServiceStatus) WriteText(w io.Writer, now time.Time) error {
	var b statusBuf
	b.f("Service:      %s (stage %s, account %s, %s)\n", s.Service, s.Stage, s.Account, s.Region)
	if !s.Registered {
		b.s("State:        not registered (no deploy has been recorded for this service)\n")
		return statusWrite(w, b.String())
	}
	b.f("Availability: %s\n", s.Availability)
	b.f("Generation:   %d\n", s.Generation)
	if l := s.Live; l != nil {
		b.f("Live:         %s\n", statusLiveLine(l))
	} else {
		b.s("Live:         unknown (no deploy has closed this service)\n")
	}
	if l := s.Lease; l != nil {
		b.f("Reservation:  owner %s, run %s, epoch %d, %s\n", l.Owner, statusOr(l.RunID, "unknown"), l.Epoch, statusExpiry(l, now))
	} else {
		b.s("Reservation:  none\n")
	}
	if o := s.Operation; o != nil {
		b.f("Operation:    %s %s, %s, direction %s, phase %s\n", o.ID, o.Kind, o.Status, o.Direction, statusOr(string(o.Phase), "-"))
		if o.ReleaseSHA != "" {
			b.f("Release SHA:  %s\n", o.ReleaseSHA)
		}
		if o.TraceID != "" {
			b.f("Trace:        %s\n", o.TraceID)
		}
	} else {
		b.s("Operation:    none\n")
	}
	if s.Lease == nil && s.Availability == model.AvailabilityBusy && s.Operation != nil && !s.Operation.Status.IsFinal() && !s.InterruptedOnboarding {
		// The run that held the service was interrupted at a clean cut and released the reservation itself:
		// nothing is running and nothing has to expire, so either command takes it now.
		b.f("Next:         %s, or draft-deploy rollback --service-name %s --stage %s\n", statusResumeCommand(s.Service, s.Stage), s.Service, s.Stage)
	}
	if s.OnboardingInProgress {
		b.s("Onboarding:   in progress (the first deploy of this service reserved it and holds a valid lease; no operation row yet)\n")
	}
	if s.InterruptedOnboarding {
		b.s("Onboarding:   interrupted (the first deploy of this service reserved it, has no operation row and its lease expired or has no owner)\n")
		b.f("Next:         %s\n", s.SuggestedCommand)
	}
	if k := s.Block; k != nil {
		b.f("Blocked:      %s\n", k.Message)
		if k.Step != nil {
			b.f("At step:      %d %s (%s)\n", k.Step.Number, k.Step.Kind, k.Step.Status)
		} else if k.BlockedStep != 0 {
			b.f("At step:      %d (not recorded)\n", k.BlockedStep)
		}
		if k.AlternativeCommand != "" {
			b.f("Next:         %s, or %s\n", k.SuggestedCommand, k.AlternativeCommand)
		} else {
			b.f("Next:         %s\n", k.SuggestedCommand)
		}
	}
	for _, st := range s.Steps {
		b.f("  step %d  %s  %s\n", st.Number, st.Kind, st.Status)
	}
	for _, fn := range s.Functions {
		if fn.Open != 0 {
			b.f("  function %s  %s  (step %d open)\n", fn.Function, fn.State, fn.Open)
		} else {
			b.f("  function %s  %s\n", fn.Function, fn.State)
		}
	}
	for _, st := range s.Steps {
		if st.FailureCause != "" {
			b.f("  step %d failure: %s\n", st.Number, st.FailureCause)
		}
	}
	for _, lf := range s.LaneFailures {
		b.f("  lane failure %s: %s\n", lf.Function, lf.Cause)
	}
	for _, w := range s.Warnings {
		b.f("Warning:      %s\n", w)
	}
	return statusWrite(w, b.String())
}

// statusBuf builds text. A strings.Builder never fails, so its write errors are
// dropped here, in one place.
type statusBuf struct{ strings.Builder }

func (b *statusBuf) f(format string, args ...any) { _, _ = fmt.Fprintf(&b.Builder, format, args...) }

func (b *statusBuf) s(str string) { _, _ = b.Builder.WriteString(str) }

func statusExpiry(l *StatusLease, now time.Time) string {
	exp := time.UnixMilli(l.ExpiresAtMs).UTC().Format(time.RFC3339)
	if l.Expired {
		return "expired at " + exp
	}
	return fmt.Sprintf("expires at %s (in %s)", exp, time.UnixMilli(l.ExpiresAtMs).Sub(now).Round(time.Second))
}

func statusOr(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

func statusWrite(w io.Writer, s string) error {
	if _, err := io.WriteString(w, s); err != nil {
		return fmt.Errorf("writing output: %w", err)
	}
	return nil
}

// statusLiveLine is the text of who has the service live: "<actor> (<source>) branch <branch>, commit <sha>, <finished>".
func statusLiveLine(l *StatusLive) string {
	parts := []string{statusOr(l.Actor, "unknown actor")}
	if l.Trigger != "" {
		parts[0] += " (" + l.Trigger + ")"
	}
	if l.Branch != "" {
		parts = append(parts, "branch "+l.Branch)
	}
	if l.ReleaseSHA != "" {
		parts = append(parts, "commit "+shortSHA(l.ReleaseSHA))
	}
	if l.ReleaseVersion != "" {
		parts = append(parts, "version "+l.ReleaseVersion)
	}
	if l.FinishedAt != "" {
		parts = append(parts, l.FinishedAt)
	}
	parts = append(parts, fmt.Sprintf("generation %d, %s %s", l.Generation, l.Kind, l.Status))
	return strings.Join(parts, ", ")
}
