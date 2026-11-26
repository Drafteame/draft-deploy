// Package fault is the contract for fault injection (B2 implements it).
//
// Hard rule: nothing here can be activated in a production binary. The hook
// call sites in the engine are untagged and call Cut, but the default hook is a
// no-op. The only code that can install a real hook or an AWS interceptor lives
// in files guarded by the `faultinject` build tag (or in _test files), so no
// production code path reads DRAFT_DEPLOY_FAULT_CUT.
package fault

// EnvCut is read ONLY by the faultinject-tagged implementation.
// Format: <step>:<phase>, for example "2:after_intent".
const EnvCut = "DRAFT_DEPLOY_FAULT_CUT"

// Phase is the point of a step at which the process is cut.
type Phase string

// Cut phases.
const (
	BeforeIntent  Phase = "before_intent"
	AfterIntent   Phase = "after_intent"
	AfterCall     Phase = "after_call"
	BeforeConfirm Phase = "before_confirm"
)

// Phases lists every valid phase.
var Phases = []Phase{BeforeIntent, AfterIntent, AfterCall, BeforeConfirm}

// Hook decides whether to cut at a given step and phase. A real implementation
// (faultinject only) terminates the process or returns an error when the
// configured cut matches.
type Hook interface {
	Cut(step string, phase Phase) error
}

type noop struct{}

func (noop) Cut(string, Phase) error { return nil }

// active is unexported on purpose: only files guarded by the faultinject build
// tag (B2) may reassign it, from an init function. It is a no-op everywhere else.
var active Hook = noop{}

// Cut is called by the engine at every phase of every step. In a production
// build it always returns nil.
func Cut(step string, phase Phase) error {
	return active.Cut(step, phase)
}
