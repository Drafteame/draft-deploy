//go:build faultinject

package fault

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"

	rfault "github.com/Drafteame/draft-deploy/internal/recovery/fault"
)

// CutExitCode is the exit status of a process cut by the env hook. It mimics a
// SIGKILL (128+9): no deferred function runs and nothing is flushed.
const CutExitCode = 137

// ErrCut is returned by a CutHook built without an onCut function.
var ErrCut = errors.New("fault cut")

type noopHook struct{}

func (noopHook) Cut(string, rfault.Phase) error { return nil }

// current is the hook this package last installed (the env hook from init, or
// the one from Install). rfault.Install cannot read the active hook, so the
// package keeps its own record to restore the previous one.
var (
	currentMu sync.Mutex
	current   rfault.Hook = noopHook{}
)

// Install makes h the active hook of internal/recovery/fault (through
// rfault.Install, which only exists with the faultinject tag) and returns a
// function that puts back the hook that was active before, for example the one
// the env-driven init installed.
func Install(h rfault.Hook) (restore func()) {
	currentMu.Lock()
	defer currentMu.Unlock()
	prev := current
	set(h)
	return func() {
		currentMu.Lock()
		defer currentMu.Unlock()
		set(prev)
	}
}

// set installs h and records it. Callers hold currentMu.
func set(h rfault.Hook) {
	current = h
	rfault.Install(h)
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
