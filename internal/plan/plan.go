// Package plan contains the read-only plan contract shared by readers,
// comparators, and outputters.
package plan

import (
	"encoding/json"
	"fmt"
	"sort"
)

const SchemaVersion = "v1"

type Action string

const (
	Create   Action = "CREATE"
	Update   Action = "UPDATE"
	Delete   Action = "DELETE"
	Conflict Action = "CONFLICT"
)

type ResourceIdentity struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

type Difference struct {
	Field    string `json:"field"`
	Observed any    `json:"observed"`
	Desired  any    `json:"desired"`
}

// Warning means the plan could not verify or safely own something. It is not
// a configuration difference and must remain visible in human and JSON output.
type Warning struct {
	Resource *ResourceIdentity `json:"resource,omitempty"`
	Code     string            `json:"code"`
	Message  string            `json:"message"`
}

// ReadError is deliberately separate from a difference: a failed AWS read
// must never be rendered as an absent or matching value.
type ReadError struct {
	Resource  *ResourceIdentity `json:"resource,omitempty"`
	Operation string            `json:"operation"`
	Err       error             `json:"-"`
}

func (e ReadError) Error() string {
	if e.Resource == nil {
		return fmt.Sprintf("reading %s: %v", e.Operation, e.Err)
	}
	return fmt.Sprintf("reading %s %s: %v", e.Resource.Type, e.Resource.Name, e.Err)
}

func (e ReadError) MarshalJSON() ([]byte, error) {
	type output struct {
		Resource  *ResourceIdentity `json:"resource,omitempty"`
		Operation string            `json:"operation"`
		Message   string            `json:"message"`
	}
	return json.Marshal(output{Resource: e.Resource, Operation: e.Operation, Message: e.Error()})
}

type Change struct {
	Resource ResourceIdentity `json:"resource"`
	Action   Action           `json:"action"`
	Diffs    []Difference     `json:"differences,omitempty"`
}

type Verification struct {
	Resource  ResourceIdentity `json:"resource"`
	Field     string           `json:"field"`
	Supported bool             `json:"supported"`
	Reason    string           `json:"reason,omitempty"`
}

type Header struct {
	Service string `json:"service"`
	Stage   string `json:"stage"`
	Account string `json:"account"`
	Region  string `json:"region"`
}

type Result struct {
	Schema        string         `json:"schemaVersion"`
	Header        Header         `json:"header"`
	Changes       []Change       `json:"changes,omitempty"`
	Warnings      []Warning      `json:"warnings,omitempty"`
	Errors        []ReadError    `json:"errors,omitempty"`
	Verifications []Verification `json:"verifications,omitempty"`
	// Unchanged lists resources the plan read and found as the config asks (rules,
	// targets and permissions of events and HTTP routes). It is additive and does
	// not make the plan "have changes".
	Unchanged []ResourceIdentity `json:"unchanged,omitempty"`
	// SkippedFunctions are the functions the service config disables for the
	// stage: not read, compared or planned.
	SkippedFunctions []string `json:"skippedFunctions,omitempty"`
}

func (r *Result) Sort() {
	sort.Slice(r.Changes, func(i, j int) bool {
		return resourceKey(r.Changes[i].Resource) < resourceKey(r.Changes[j].Resource)
	})
	for i := range r.Changes {
		sort.Slice(r.Changes[i].Diffs, func(a, b int) bool {
			return r.Changes[i].Diffs[a].Field < r.Changes[i].Diffs[b].Field
		})
	}
	sort.Slice(r.Unchanged, func(i, j int) bool {
		return resourceKey(r.Unchanged[i]) < resourceKey(r.Unchanged[j])
	})
	sort.Slice(r.Warnings, func(i, j int) bool {
		return warningKey(r.Warnings[i]) < warningKey(r.Warnings[j])
	})
	sort.Slice(r.Errors, func(i, j int) bool {
		return errorKey(r.Errors[i]) < errorKey(r.Errors[j])
	})
	sort.Slice(r.Verifications, func(i, j int) bool {
		return verificationKey(r.Verifications[i]) < verificationKey(r.Verifications[j])
	})
}

func resourceKey(r ResourceIdentity) string { return r.Type + "\x00" + r.Name }
func warningKey(w Warning) string {
	if w.Resource == nil {
		return "\x00" + w.Code + "\x00" + w.Message
	}
	return resourceKey(*w.Resource) + "\x00" + w.Code + "\x00" + w.Message
}
func errorKey(e ReadError) string {
	if e.Resource == nil {
		return "\x00" + e.Operation
	}
	return resourceKey(*e.Resource) + "\x00" + e.Operation
}
func verificationKey(v Verification) string {
	return resourceKey(v.Resource) + "\x00" + v.Field
}

func (a Action) Valid() bool { return a == Create || a == Update || a == Delete || a == Conflict }
