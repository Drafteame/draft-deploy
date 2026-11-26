package recover

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
)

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
	// syncApply: SYNC_TRIGGERS in mode apply was confirmed (not undone).
	syncApply bool
	// lastRestore and validated: per function name, the step number of the last
	// restore move (a move whose version is the baseline one) and of the last
	// CONFIRMED VALIDATE_SERVICE.
	validations map[string]int64
	// pending are the steps left INTENT or UNKNOWN, in order. A TAKEOVER row written after a
	// pending step hides it from the engine (it only looks at the last row), so every row is
	// looked at, not only the last one.
	pending []model.Step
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

// readLedger parses the steps. A desired value that does not parse is skipped:
// the kinds rollback acts on always parse (they were written by the step
// packages), and an unknown shape must never be guessed.
func readLedger(steps []model.Step) ledgerView {
	v := ledgerView{steps: steps, moves: map[string][]aliasMove{}, deletedCreated: map[string]bool{}, fields: map[string]*fieldTouch{}, validations: map[string]int64{}}
	for _, s := range steps {
		seq := stepNumber(s)
		if s.Kind != model.StepTakeover && (s.Status == model.StepIntent || s.Status == model.StepUnknown) {
			v.pending = append(v.pending, s)
		}
		switch s.Kind {
		case model.StepUpdateAlias:
			var d struct {
				Alias        string `json:"alias"`
				Blue         string `json:"blue"`
				From         string `json:"from"`
				Function     string `json:"function"`
				GreenPercent int    `json:"greenPercent"`
				Version      string `json:"version"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) != nil || d.Function == "" {
				continue
			}
			if _, seen := v.moves[d.Function]; !seen {
				v.order = append(v.order, d.Function)
			}
			v.moves[d.Function] = append(v.moves[d.Function], aliasMove{Seq: seq, Status: s.Status, Alias: d.Alias, Version: d.Version, Blue: d.Blue, From: d.From, GreenPercent: d.GreenPercent})
		case model.StepCreateFunction:
			var d struct {
				Function string `json:"function"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) == nil && d.Function != "" {
				v.created = append(v.created, createdFn{Name: d.Function, Seq: seq, Status: s.Status})
			}
		case model.StepDeleteFunction:
			var d struct {
				Function string `json:"function"`
				Mode     string `json:"mode"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) != nil || d.Function == "" || s.Status == model.StepFailed {
				continue
			}
			// A delete left INTENT or UNKNOWN may have gone through: it counts as one that
			// did until it is resolved (the view is read again after that).
			switch {
			case d.Mode == lifecycle.DeleteCreated.String():
				if s.Status == model.StepConfirmed {
					v.deletedCreated[d.Function] = true
				}
			case !slices.Contains(v.deleted, d.Function):
				v.deleted = append(v.deleted, d.Function)
			}
		case model.StepUpdateUnpublishedField:
			v.readField(s.Desired)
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
				Mode string `json:"mode"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) == nil && d.Mode == "apply" && s.Status == model.StepConfirmed {
				v.syncApply = true
			}
		case model.StepValidateService:
			var d struct {
				Function string `json:"function"`
			}
			if json.Unmarshal([]byte(s.Desired), &d) == nil && d.Function != "" && s.Status == model.StepConfirmed {
				v.validations[d.Function] = seq
			}
		}
	}
	slices.SortStableFunc(v.deleted, strings.Compare)
	return v
}

func (v *ledgerView) readField(desired string) {
	var d struct {
		Field    string            `json:"field"`
		Function string            `json:"function"`
		Alias    string            `json:"alias"`
		Value    *int32            `json:"value"`
		Set      map[string]string `json:"set"`
		Remove   []string          `json:"remove"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil || d.Function == "" {
		return
	}
	f := v.fields[d.Function]
	if f == nil {
		f = &fieldTouch{tagKeys: map[string]bool{}}
		v.fields[d.Function] = f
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

// rollbackStarted reports whether an earlier rollback of this operation already
// wrote steps (a restore move is one whose version is the baseline blue one).
func (m aliasMove) isRestoreTo(blue string) bool {
	return blue != "" && m.Version == blue && m.GreenPercent == 100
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

// lastRestore is the number of the last CONFIRMED restore move (0: none).
func lastRestore(moves []aliasMove, blue string) int64 {
	var seq int64
	for _, m := range moves {
		if m.Status == model.StepConfirmed && m.isRestoreTo(blue) {
			seq = m.Seq
		}
	}
	return seq
}

// pendingKinds are the step kinds rollback can close when they are left INTENT or
// UNKNOWN: they name what they touched in their desired value, or they only read.
func resolvableKind(k model.StepKind) bool {
	switch k {
	case model.StepUpdateAlias, model.StepUpdateUnpublishedField, model.StepDeleteFunction, model.StepReconcileHTTPAPI,
		model.StepPreflight, model.StepValidateStage, model.StepValidateService, model.StepTakeover:
		return true
	}
	return false
}

func (v ledgerView) pendingError(opID string) error {
	for _, p := range v.pending {
		if !resolvableKind(p.Kind) {
			return fmt.Errorf("%w: step %d (%s) of %s is %s and its desired value does not say which function it touched; run `draft-deploy resume` to resolve it first",
				ErrRollbackPending, stepNumber(p), p.Kind, opID, p.Status)
		}
	}
	return nil
}
