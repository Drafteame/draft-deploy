// Package summary builds the deploy summary: what each function and each global step of an operation did, read from
// the ledger rows after the run. It is written for people (GITHUB_STEP_SUMMARY) and for the CI notification (a JSON
// file). It is read-only: it never changes the outcome, the exit code or the ledger.
//
// Ledger facts it relies on (verified in the code, not in AWS):
//   - UPDATE_ALIAS Desired carries greenPercent (the traffic asked for). That is the intent, not a read of AWS.
//   - PUBLISH_VERSION Result carries {"version": "N"}. UPDATE_CODE and UPDATE_ALIAS carry only ids and hashes.
//   - SYNC_TRIGGERS Result in mode apply is {"mode":"apply","events":N,"mappings":[...]}; mappings is absent when the
//     result was closed without a record (then the mapping state is unknown). In mode remove_stale it is
//     {"mode":"remove_stale","deletedMappings":N,"deletedRules":M} (counts).
//   - A FAILED step is closed with an empty Result when the call fails or the verify finds nothing applied.
//   - A step that is still INTENT or UNKNOWN was never closed: what it changed is unknown.
//
// A CONFIRMED step does not say whether this run changed the value or found it already there (the engine keeps that
// flag in memory only), so the summary reports the step as confirmed, never as changed.
package summary

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// EnvFile names the file the JSON summary is written to. Without it (and without GITHUB_STEP_SUMMARY) nothing is written.
const EnvFile = "DRAFT_DEPLOY_SUMMARY_FILE"

// Schema and SchemaVersion identify the JSON file. A reader checks both before it reads the rest.
const (
	Schema        = "draft-deploy-summary"
	SchemaVersion = 1
)

// Input is what a summary is built from: the report of the run and the ledger rows of its operation (in step order).
type Input struct {
	Service     string
	Stage       string
	Result      string // Report.Result: SUCCEEDED, FAILED, ROLLED_BACK, BLOCKED, BUSY, IN_PROGRESS...
	FailReason  string // Report.FailReason, when the operation failed without a step to blame
	OperationID string
	Skipped     int // functions the service config disables for the stage
	Steps       []model.Step
	RunURL      string // link to the CI run; empty when not known
	// GenerationFrom is the generation the operation started from (Op.BaseGeneration); GenerationTo the one it closed into
	// (Report.ClosedGeneration). Zero when unknown or not closed.
	GenerationFrom int64
	GenerationTo   int64
}

// Summary is the JSON file. Lines and functions appear in ledger order.
type Summary struct {
	Schema        string      `json:"schema"`
	SchemaVersion int         `json:"schemaVersion"`
	Service       string      `json:"service"`
	Stage         string      `json:"stage"`
	Operation     string      `json:"operation"`
	Conclusion    string      `json:"conclusion"`
	Skipped       int         `json:"skipped"`
	Generation    *Generation `json:"generation,omitempty"`
	Functions     []Function  `json:"functions,omitempty"`
	Global        []Line      `json:"global,omitempty"`
	Failure       *Failure    `json:"failure,omitempty"`
	// Unknown lists, in words, what the ledger does not tell (a step never closed, a trigger result with no record).
	Unknown []string `json:"unknown,omitempty"`
	RunURL  string   `json:"runUrl,omitempty"`
}

// Generation is the service generation before and after the operation. To is zero when the operation did not close.
type Generation struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

// Function is one Lambda function: its steps, and its event source mappings when the deploy synced them.
type Function struct {
	Name     string     `json:"name"`
	Steps    []Line     `json:"steps,omitempty"`
	Triggers []Triggers `json:"triggers,omitempty"` // one per SYNC_TRIGGERS row, in ledger order (apply, then remove_stale)
}

// Line is one ledger step. Status is the ledger status (CONFIRMED, FAILED, INTENT, UNKNOWN). Version is the published
// version when the step reports one. Percent is the traffic an UPDATE_ALIAS asked for (the intent).
type Line struct {
	Kind    string `json:"kind"`
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Percent int    `json:"percent,omitempty"`
}

// Triggers is what SYNC_TRIGGERS did to one function. Known is false when the result has no record: the counts are then
// zero and mean nothing. Removed counts the mappings and rules a remove_stale deleted.
type Triggers struct {
	Mode    string `json:"mode"`
	Status  string `json:"status"`
	Known   bool   `json:"known"`
	Created int    `json:"created"`
	Updated int    `json:"updated"`
	Removed int    `json:"removed"`
}

// Failure is the step that stopped the run, with the cause the ledger recorded for it.
type Failure struct {
	Kind     string `json:"kind,omitempty"`
	Function string `json:"function,omitempty"`
	Cause    string `json:"cause,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

// Build makes the summary of one operation. It never fails: a row it cannot read is reported in Unknown.
func Build(in Input) Summary {
	s := Summary{
		Schema: Schema, SchemaVersion: SchemaVersion, Service: in.Service, Stage: in.Stage,
		Operation: in.OperationID, Conclusion: in.Result, Skipped: in.Skipped, RunURL: in.RunURL,
	}
	if in.GenerationFrom > 0 || in.GenerationTo > 0 {
		s.Generation = &Generation{From: in.GenerationFrom, To: in.GenerationTo}
	}
	index := map[string]int{}
	for _, st := range in.Steps {
		status := string(st.Status)
		if st.Status == model.StepIntent || st.Status == model.StepUnknown {
			s.Unknown = append(s.Unknown, fmt.Sprintf("%s of %s was never closed (%s): what it changed is unknown", st.Kind, orGlobal(st.Function), status))
		}
		if st.Status == model.StepFailed && s.Failure == nil {
			s.Failure = &Failure{Kind: string(st.Kind), Function: st.Function, Cause: st.FailureCause}
		}
		if st.Function == "" {
			s.Global = append(s.Global, Line{Kind: string(st.Kind), Status: status})
			continue
		}
		i, ok := index[st.Function]
		if !ok {
			i = len(s.Functions)
			index[st.Function] = i
			s.Functions = append(s.Functions, Function{Name: st.Function})
		}
		fn := &s.Functions[i]
		if st.Kind == model.StepSyncTriggers {
			t := triggersOf(st)
			fn.Triggers = append(fn.Triggers, t)
			if !t.Known {
				s.Unknown = append(s.Unknown, fmt.Sprintf("event source mappings of %s: %s, the result has no record of them", st.Function, status))
			}
			continue
		}
		fn.Steps = append(fn.Steps, lineOf(st))
	}
	if s.Failure == nil && in.FailReason != "" {
		s.Failure = &Failure{Reason: in.FailReason}
	}
	return s
}

func orGlobal(fn string) string {
	if fn == "" {
		return "a global step"
	}
	return fn
}

func lineOf(st model.Step) Line {
	l := Line{Kind: string(st.Kind), Status: string(st.Status)}
	var r struct {
		Version string `json:"version"`
	}
	if json.Unmarshal([]byte(st.Result), &r) == nil {
		l.Version = r.Version
	}
	if st.Kind == model.StepUpdateAlias {
		var d struct {
			GreenPercent int `json:"greenPercent"`
		}
		if json.Unmarshal([]byte(st.Desired), &d) == nil {
			l.Percent = d.GreenPercent
		}
	}
	return l
}

// triggersOf reads a SYNC_TRIGGERS row. The counts are known only when the row is CONFIRMED and its result has the
// mappings (apply) or the deleted lists (remove_stale).
func triggersOf(st model.Step) Triggers {
	t := Triggers{Mode: modeOf(st.Desired), Status: string(st.Status)}
	if st.Status != model.StepConfirmed || st.Result == "" {
		return t
	}
	var r struct {
		Mode     string `json:"mode"`
		Mappings *[]struct {
			Created bool `json:"created"`
		} `json:"mappings"`
		// remove_stale writes the number of mappings and rules it deleted (see removeStale in steps/triggers).
		DeletedMappings *int `json:"deletedMappings"`
		DeletedRules    *int `json:"deletedRules"`
	}
	if json.Unmarshal([]byte(st.Result), &r) != nil {
		return t
	}
	if r.Mode != "" {
		t.Mode = r.Mode
	}
	switch {
	case r.Mappings != nil:
		t.Known = true
		for _, m := range *r.Mappings {
			if m.Created {
				t.Created++
			} else {
				t.Updated++
			}
		}
	case r.DeletedMappings != nil || r.DeletedRules != nil:
		t.Known = true
		if r.DeletedMappings != nil {
			t.Removed += *r.DeletedMappings
		}
		if r.DeletedRules != nil {
			t.Removed += *r.DeletedRules
		}
	}
	return t
}

func modeOf(desired string) string {
	var d struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(desired), &d) == nil && d.Mode != "" {
		return d.Mode
	}
	return "apply"
}

// Markdown renders the summary for GITHUB_STEP_SUMMARY. One table per function, the unknowns in their own list.
func Markdown(s Summary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "## draft-deploy: %s in %s\n\n", s.Service, s.Stage)
	fmt.Fprintf(&b, "**Conclusion:** %s  \n**Operation:** `%s`", s.Conclusion, s.Operation)
	if s.Generation != nil {
		if s.Generation.To == 0 {
			fmt.Fprintf(&b, "  \n**Generation:** %d (not closed)", s.Generation.From)
		} else {
			fmt.Fprintf(&b, "  \n**Generation:** %d \u2192 %d", s.Generation.From, s.Generation.To)
		}
	}
	if s.Skipped > 0 {
		fmt.Fprintf(&b, "  \n**Skipped (disabled for the stage):** %d", s.Skipped)
	}
	b.WriteString("\n\n")
	if s.Failure != nil {
		fmt.Fprintf(&b, "**Failed at:** %s %s", s.Failure.Kind, s.Failure.Function)
		if s.Failure.Cause != "" {
			fmt.Fprintf(&b, " — %s", s.Failure.Cause)
		}
		if s.Failure.Reason != "" {
			fmt.Fprintf(&b, " (%s)", s.Failure.Reason)
		}
		b.WriteString("\n\n")
	}
	for _, f := range s.Functions {
		fmt.Fprintf(&b, "### %s\n\n| step | status | detail |\n|---|---|---|\n", f.Name)
		for _, l := range f.Steps {
			fmt.Fprintf(&b, "| %s | %s | %s |\n", l.Kind, l.Status, lineDetail(l))
		}
		for _, t := range f.Triggers {
			if t.Known {
				fmt.Fprintf(&b, "| SYNC_TRIGGERS (%s) | %s | created %d, updated %d, removed %d |\n", t.Mode, t.Status, t.Created, t.Updated, t.Removed)
			} else {
				fmt.Fprintf(&b, "| SYNC_TRIGGERS (%s) | %s | unknown: no record |\n", t.Mode, t.Status)
			}
		}
		b.WriteString("\n")
	}
	if len(s.Unknown) > 0 {
		b.WriteString("**Unknown:**\n\n")
		for _, u := range s.Unknown {
			fmt.Fprintf(&b, "- %s\n", u)
		}
		b.WriteString("\n")
	}
	if s.RunURL != "" {
		fmt.Fprintf(&b, "[CI run](%s)\n", s.RunURL)
	}
	return b.String()
}

func lineDetail(l Line) string {
	var parts []string
	if l.Version != "" {
		parts = append(parts, "version "+l.Version)
	}
	if l.Percent > 0 {
		parts = append(parts, fmt.Sprintf("%d%% asked", l.Percent))
	}
	return strings.Join(parts, ", ")
}
