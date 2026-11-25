//go:build faultinject

package fault

import (
	"errors"
	"fmt"
	"os"
	"strings"
	_ "unsafe" // go:linkname, see Install

	rfault "github.com/Drafteame/draft-deploy/internal/recovery/fault"
)

// CutExitCode is the exit status of a process cut by the env hook. It mimics a
// SIGKILL (128+9): no deferred function runs and nothing is flushed.
const CutExitCode = 137

// ErrCut is returned by a CutHook built without an onCut function.
var ErrCut = errors.New("fault cut")

// active is the unexported hook variable of internal/recovery/fault, reached
// through go:linkname. K0 documents that only faultinject files may assign it,
// but it lives in another package, so there is no other way to do it without a
// K0 change (an Install function in a faultinject-tagged file of that package).
// Nothing outside files with the faultinject tag can name it.
//
//go:linkname active github.com/Drafteame/draft-deploy/internal/recovery/fault.active
var active rfault.Hook

// Install makes h the active hook of internal/recovery/fault and returns a
// function that puts the previous one back.
func Install(h rfault.Hook) (restore func()) {
	prev := active
	active = h
	return func() { active = prev }
}

// ParseCut parses "<step>:<phase>".
func ParseCut(spec string) (step string, phase rfault.Phase, err error) {
	step, ph, ok := strings.Cut(spec, ":")
	if !ok || step == "" || strings.Contains(ph, ":") {
		return "", "", fmt.Errorf("fault cut %q: want <step>:<phase>", spec)
	}
	for _, p := range rfault.Phases {
		if string(p) == ph {
			return step, p, nil
		}
	}
	return "", "", fmt.Errorf("fault cut %q: unknown phase %q (valid: %v)", spec, ph, rfault.Phases)
}

// CutHook cuts at one step and phase.
type CutHook struct {
	step  string
	phase rfault.Phase
	onCut func(step string, phase rfault.Phase) error
}

// NewCutHook builds a hook from "<step>:<phase>". When the point is reached it
// calls onCut and returns its result; a nil onCut makes Cut return an error
// wrapping ErrCut, which is how in-process tests stop a deploy.
func NewCutHook(spec string, onCut func(step string, phase rfault.Phase) error) (*CutHook, error) {
	step, phase, err := ParseCut(spec)
	if err != nil {
		return nil, err
	}
	if onCut == nil {
		onCut = func(step string, phase rfault.Phase) error {
			return fmt.Errorf("cut at %s:%s: %w", step, phase, ErrCut)
		}
	}
	return &CutHook{step: step, phase: phase, onCut: onCut}, nil
}

// Cut implements the hook of internal/recovery/fault.
func (h *CutHook) Cut(step string, phase rfault.Phase) error {
	if step != h.step || phase != h.phase {
		return nil
	}
	return h.onCut(step, phase)
}

func exitProcess(step string, phase rfault.Phase) error {
	fmt.Fprintf(os.Stderr, "fault: cut at %s:%s\n", step, phase)
	os.Exit(CutExitCode)
	return nil
}

// init is the only reader of DRAFT_DEPLOY_FAULT_CUT in the module. A malformed
// value panics: a chaos test that silently does not cut would prove nothing.
func init() {
	spec := os.Getenv(rfault.EnvCut)
	if spec == "" {
		return
	}
	h, err := NewCutHook(spec, exitProcess)
	if err != nil {
		panic(err)
	}
	Install(h)
}
