package recover

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

// stepModeOf reads the top-level "mode" of a step's desired value.
func stepModeOf(desired string) string {
	var d struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil {
		return ""
	}
	return d.Mode
}

// What rollback undoes is read from the LEDGER of the operation (the steps the
// deploy wrote) and from the baseline of its base generation, never from the
// package or from what a process remembers. This file turns the ledger into a
// ledgerView; rollback_exec.go acts on it.

// aliasMove is one UPDATE_ALIAS of the ledger.
type aliasMove struct {
	Seq          int64
	Status       model.StepStatus
	Alias        string
	Version      string
	Blue         string
	From         string
	GreenPercent int
}

// fieldTouch is what the ledger says the deploy changed outside the version, per
// function. Values are the LAST ones written (a resumed rollback sees its own).
type fieldTouch struct {
	reserved        bool
	reservedValue   *int32
	provisioned     bool
	provisionedAlia string
	async           bool
	asyncAlias      string
	tagKeys         map[string]bool
}

type createdFn struct {
	Name   string
	Seq    int64
	Status model.StepStatus
}

// apiTouch is the RECONCILE_HTTP_API of the deploy.
// syncRecord is what one function's SYNC_TRIGGERS of mode apply recorded.
type syncRecord struct {
	Alias    string
	Seq      int64
	Mappings []triggers.MappingChange
	Recorded bool
}

// syncAttempt is a SYNC_TRIGGERS of mode apply that did not confirm (failed, or ended unknown): its effects on the event source
// mappings are not known from the row, so rollback looks for the ones the operation tagged on AWS.
type syncAttempt struct {
	Alias  string
	Status model.StepStatus
}

type apiTouch struct {
	Seq    int64
	Status model.StepStatus
	APIID  string
	Name   string
}

// ledgerView is the ledger read once.
type ledgerView struct {
	steps []model.Step
	// moves are the UPDATE_ALIAS steps by function NAME, in ledger order.
	moves map[string][]aliasMove
	// order is the order in which functions first moved (restore goes in reverse).
	order   []string
	created []createdFn
	// deleted are the functions a forward DELETE_FUNCTION confirmed (irreversible).
	deleted []string
	// deletedCreated are the created functions an earlier rollback already deleted.
	deletedCreated map[string]bool
	fields         map[string]*fieldTouch
	api            *apiTouch
	// latestTouched: UPDATE_CODE or UPDATE_PUBLISHED_CONFIG ran (applied to $LATEST,
	// which rollback does not revert).
	latestTouched bool
	// syncApply: SYNC_TRIGGERS in mode apply was confirmed.
	syncApply bool
	// syncs are the confirmed SYNC_TRIGGERS of mode apply, by function: what the deploy did to the event source mappings (when the
	// row recorded it), so rollback can undo it. undone are the functions whose undo is already confirmed (a resumed rollback).
	syncs  map[string]syncRecord
	undone map[string]bool
	// attempts are the SYNC_TRIGGERS of mode apply that did not confirm, by function (the last one wins).
	attempts map[string]syncAttempt
	// pending are the steps left INTENT or UNKNOWN, in order (TAKEOVER rows are not steps: the
	// engine skips them, and so does this list).
	pending []model.Step
	// unnamed are the rows of a kind rollback acts on per function that carry no Step.Function
	// (written before contract-14): which function they touched cannot be told, and it is never
	// derived from the Desired value.
	unnamed []model.Step
}

func stepNumber(s model.Step) int64 {
	i := strings.LastIndex(s.SK, "#STEP#")
	if i < 0 {
		return 0
	}
	n, err := strconv.ParseInt(s.SK[i+len("#STEP#"):], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// readLedger parses the steps. The function a step touched is Step.Function (written by the
// engine from Spec.Function, contract-14), never the Desired value; Desired only gives the
// rest of the step (alias, version, mode, field). A desired value that does not parse is
// skipped: the kinds rollback acts on always parse (they were written by the step packages),
// and an unknown shape must never be guessed.
func readLedger(steps []model.Step) ledgerView {
	v := ledgerView{steps: steps, moves: map[string][]aliasMove{}, deletedCreated: map[string]bool{}, fields: map[string]*fieldTouch{}, syncs: map[string]syncRecord{}, undone: map[string]bool{}, attempts: map[string]syncAttempt{}}
	for _, s := range steps {
		seq := stepNumber(s)
		if s.Kind != model.StepTakeover && (s.Status == model.StepIntent || s.Status == model.StepUnknown) {
			v.pending = append(v.pending, s)
		}
		if actsPerFunction(s.Kind) && s.Function == "" {
			v.unnamed = append(v.unnamed, s)
			continue
		}
		switch s.Kind {
		case model.StepUpdateAlias:
			var d struct {
				Alias        string `json:"alias"`
				Blue         string `json:"blue"`
				From         string `json:"from"`
				GreenPercent int    `json:"greenPercent"`
				Version      string `json:"version"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) != nil {
				continue
			}
			if _, seen := v.moves[s.Function]; !seen {
				v.order = append(v.order, s.Function)
			}
			v.moves[s.Function] = append(v.moves[s.Function], aliasMove{Seq: seq, Status: s.Status, Alias: d.Alias, Version: d.Version, Blue: d.Blue, From: d.From, GreenPercent: d.GreenPercent})
		case model.StepCreateFunction:
			v.created = append(v.created, createdFn{Name: s.Function, Seq: seq, Status: s.Status})
		case model.StepDeleteFunction:
			var d struct {
				Mode string `json:"mode"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) != nil || s.Status == model.StepFailed {
				continue
			}
			// A delete left INTENT or UNKNOWN may have gone through: it counts as one that
			// did until it is resolved (the view is read again after that).
			switch {
			case d.Mode == lifecycle.DeleteCreated.String():
				if s.Status == model.StepConfirmed {
					v.deletedCreated[s.Function] = true
				}
			case !slices.Contains(v.deleted, s.Function):
				v.deleted = append(v.deleted, s.Function)
			}
		case model.StepUpdateUnpublishedField:
			v.readField(s)
		case model.StepReconcileHTTPAPI:
			var d struct {
				Action string `json:"action"`
				APIID  string `json:"apiId"`
				Name   string `json:"name"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) == nil && d.Action == "reconcile" && v.api == nil {
				v.api = &apiTouch{Seq: seq, Status: s.Status, APIID: d.APIID, Name: d.Name}
			}
		case model.StepUpdateCode, model.StepUpdatePublishedConfig:
			v.latestTouched = true
		case model.StepSyncTriggers:
			var d struct {
				Mode  string `json:"mode"`
				Alias string `json:"alias"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) != nil {
				break
			}
			if s.Status != model.StepConfirmed {
				if d.Mode == "apply" {
					v.attempts[s.Function] = syncAttempt{Alias: d.Alias, Status: s.Status}
				}
				break
			}
			switch d.Mode {
			case "apply":
				v.syncApply = true
				ms, recorded := triggers.RecordedMappings(s.Result)
				if recorded {
					delete(v.attempts, s.Function) // a recorded apply after a failed one settles the function; one without a record leaves the failed attempt's mappings to the tag search
				}
				prev := v.syncs[s.Function]
				v.syncs[s.Function] = syncRecord{Alias: d.Alias, Seq: seq, Mappings: append(prev.Mappings, ms...), Recorded: recorded || prev.Recorded}
			case triggers.ModeUndo:
				v.undone[s.Function] = true
			}
		}
	}
	slices.SortStableFunc(v.deleted, strings.Compare)
	return v
}

func (v *ledgerView) readField(s model.Step) {
	var d struct {
		Field  string            `json:"field"`
		Alias  string            `json:"alias"`
		Value  *int32            `json:"value"`
		Set    map[string]string `json:"set"`
		Remove []string          `json:"remove"`
	}
	if json.Unmarshal([]byte(s.Desired), &d) != nil {
		return
	}
	f := v.fields[s.Function]
	if f == nil {
		f = &fieldTouch{tagKeys: map[string]bool{}}
		v.fields[s.Function] = f
	}
	switch d.Field {
	case "reserved_concurrency":
		f.reserved, f.reservedValue = true, d.Value
	case "provisioned_concurrency":
		f.provisioned, f.provisionedAlia = true, d.Alias
	case "async_invoke":
		f.async, f.asyncAlias = true, d.Alias
	case "tags_set":
		for k := range d.Set {
			f.tagKeys[k] = true
		}
	case "tags_remove":
		for _, k := range d.Remove {
			f.tagKeys[k] = true
		}
	}
}

// greenOf is the version the deploy published for a function: the target of its
// first move that is not a restore to the baseline version. "" when the function
// never moved to anything but blue.
func greenOf(moves []aliasMove, blue string) string {
	for _, m := range moves {
		if m.Version != "" && m.Version != blue {
			return m.Version
		}
	}
	return ""
}

// actsPerFunction: the kinds whose rows rollback reads to decide what to undo for ONE function,
// so a row of them with no Step.Function cannot be used.
func actsPerFunction(k model.StepKind) bool {
	switch k {
	case model.StepUpdateAlias, model.StepCreateFunction, model.StepDeleteFunction, model.StepUpdateUnpublishedField:
		return true
	}
	return false
}

// resolvableKind: the step kinds rollback can close when they are left INTENT or UNKNOWN: from a
// read of AWS (X2's Verifier), or FAILED without reading (supersededKind, and PREFLIGHT and
// VALIDATE_*, which only read or invoke).
func resolvableKind(k model.StepKind) bool {
	switch k {
	case model.StepUpdateAlias, model.StepUpdateUnpublishedField, model.StepDeleteFunction, model.StepReconcileHTTPAPI,
		model.StepCreateFunction, model.StepUpdateCode, model.StepPublishVersion,
		model.StepPreflight, model.StepValidateStage, model.StepValidateService:
		return true
	}
	return supersededKind(k)
}

// supersededKind: the kinds a rollback closes FAILED WITHOUT reading AWS when they are left pending
// (an exception to "a pending step is closed only from a verify", CONTRACTS.md): they do not change
// the traffic and rollback does not revert them. UPDATE_PUBLISHED_CONFIG only touches $LATEST, which
// serves nothing (the baseline of the close is a NEW observation, so whatever stayed is recorded);
// ENSURE_IAM is additive and what it added stays; SYNC_SECRETS may have written the secret, which rollback never touches. The row says so (supersededResult) and the report warns.
func supersededKind(k model.StepKind) bool {
	return k == model.StepUpdatePublishedConfig || k == model.StepEnsureIAM || k == model.StepSyncSecrets
}

// supersededResult marks a step closed by supersededKind.
const supersededResult = "superseded by rollback; effect not verified"

// perFunctionPending: the resolvable kinds that are about one function, which must then be named
// by Step.Function (PREFLIGHT and VALIDATE_* are closed FAILED without reading AWS and need none).
func perFunctionPending(k model.StepKind) bool {
	switch k {
	case model.StepUpdateAlias, model.StepUpdateUnpublishedField, model.StepDeleteFunction,
		model.StepCreateFunction, model.StepUpdateCode, model.StepPublishVersion:
		return true
	}
	return false
}

// refusal says why rollback cannot read the ledger, before it takes the turn: a row it must act
// on names no function, a pending step is of a kind rollback never closes, a per-function pending
// step names no function, or two steps are pending in the same lane (contract-15: one per function is allowed).
// A pending SYNC_TRIGGERS is refused here too, BEFORE the lease and writing nothing: the operation
// stays FORWARD, so `resume` and `adopt` remain available (taking the turn would make it ROLLBACK for ever).
func (v ledgerView) refusal(opID string) error {
	if len(v.unnamed) > 0 {
		s := v.unnamed[0]
		return fmt.Errorf("%w: step %d (%s) of %s records no function (Step.Function is empty), so rollback cannot tell which function it touched and never guesses it from the desired value; a person has to decide",
			ErrRollbackPending, stepNumber(s), s.Kind, opID)
	}
	for _, p := range v.pending {
		switch {
		case p.Kind == model.StepSyncTriggers && stepModeOf(p.Desired) != triggers.ModeUndo:
			return syncPendingError(p, opID)
		case !resolvableKind(p.Kind):
			return fmt.Errorf("%w: step %d (%s) of %s is %s and rollback has nothing to close it with; a person has to decide (`draft-deploy resume` completes the deploy forward, it does not revert it)",
				ErrRollbackPending, stepNumber(p), p.Kind, opID, p.Status)
		case perFunctionPending(p.Kind) && p.Function == "":
			return fmt.Errorf("%w: step %d (%s) of %s is %s and records no function (Step.Function is empty), so it cannot be resolved and is never guessed from the desired value",
				ErrRollbackPending, stepNumber(p), p.Kind, opID, p.Status)
		}
	}
	return v.lanesRefusal(opID)
}

// lanesRefusal is the rule of contract-15 for several pending steps: at most ONE per lane (a lane is Step.Function;
// the empty one is the global lane) and each one is the LAST row of its lane. Two pending steps of one lane, or a
// pending step with a later row in its lane, is a ledger a cut cannot leave: a person decides.
func (v ledgerView) lanesRefusal(opID string) error {
	seen := map[string]int64{}
	for _, p := range v.pending {
		if first, dup := seen[p.Function]; dup {
			return fmt.Errorf("%w: steps %d and %d of %s are left pending in the same lane (%s); a cut leaves one pending step per function at most",
				ErrRollbackPending, first, stepNumber(p), opID, laneLabel(p.Function))
		}
		seen[p.Function] = stepNumber(p)
	}
	for _, p := range v.pending {
		for _, s := range v.steps {
			if s.Kind != model.StepTakeover && s.Function == p.Function && stepNumber(s) > stepNumber(p) {
				return fmt.Errorf("%w: the pending step %d (%s) of %s is not the last step of its lane (%s)", ErrRollbackPending, stepNumber(p), p.Kind, opID, laneLabel(p.Function))
			}
		}
	}
	return nil
}

func laneLabel(fn string) string {
	if fn == "" {
		return "global"
	}
	return fn
}

// syncPendingError is the refusal of a SYNC_TRIGGERS left pending: it may have ADDED an event source
// that the previous code would receive (F18), and the ledger does not say which.
func syncPendingError(s model.Step, opID string) error {
	return fmt.Errorf("%w: step %d (SYNC_TRIGGERS) of %s is %s: it may have added an event source that the previous code would receive, and the ledger does not say which one; a person has to decide. `draft-deploy resume` completes the deploy forward (the operation stays in the forward direction); `draft-deploy adopt` records whatever AWS has now",
		ErrRollbackPending, stepNumber(s), opID, s.Status)
}
