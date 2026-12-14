//go:build faultinject

package fault

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	rfault "github.com/Drafteame/draft-deploy/internal/recovery/fault"
)

func TestParseCut(t *testing.T) {
	t.Parallel()
	step, phase, err := ParseCut("2:after_intent")
	if err != nil || step != "2" || phase != rfault.AfterIntent {
		t.Fatalf("ParseCut = %q %q %v", step, phase, err)
	}
	for _, bad := range []string{"", "2", "2:nope", ":after_call", "2:after_call:x"} {
		if _, _, err := ParseCut(bad); err == nil {
			t.Errorf("ParseCut(%q) should fail", bad)
		}
	}
}

func TestCutHookMatchesOnlyItsStepAndPhase(t *testing.T) {
	t.Parallel()
	h, err := NewCutHook("2:after_intent", func(step string, phase rfault.Phase) error {
		return fmt.Errorf("cut at %s:%s: %w", step, phase, ErrCut)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range rfault.Phases {
		for _, step := range []string{"1", "2", "3"} {
			got := h.Cut(step, p)
			want := step == "2" && p == rfault.AfterIntent
			if errors.Is(got, ErrCut) != want {
				t.Errorf("Cut(%s,%s) = %v, want cut=%v", step, p, got, want)
			}
		}
	}
}

func TestInstalledHookIsReachedThroughTheContract(t *testing.T) {
	h, err := NewCutHook("1:before_confirm", func(string, rfault.Phase) error { return ErrCut })
	if err != nil {
		t.Fatal(err)
	}
	restore := Install(h)
	t.Cleanup(restore)
	if err := rfault.Cut("1", rfault.BeforeIntent); err != nil {
		t.Fatalf("other phase: %v", err)
	}
	if err := rfault.Cut("1", rfault.BeforeConfirm); !errors.Is(err, ErrCut) {
		t.Fatalf("rfault.Cut = %v, want ErrCut", err)
	}
}

const helperEnv = "FAULT_TEST_HELPER"

// TestCutHelperProcess is the child of TestEnvCutStopsTheProcess. It does
// nothing unless the parent asked for it. The tagged init of this package has
// already read DRAFT_DEPLOY_FAULT_CUT from the child environment.
func TestCutHelperProcess(t *testing.T) {
	if os.Getenv(helperEnv) != "1" {
		t.Skip("helper process")
	}
	for _, c := range []struct {
		step  string
		phase rfault.Phase
	}{
		{"1", rfault.AfterIntent},
		{"2", rfault.BeforeIntent},
		{"2", rfault.AfterIntent}, // the configured cut: the process dies here
		{"2", rfault.AfterCall},
	} {
		if err := rfault.Cut(c.step, c.phase); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		fmt.Printf("passed %s:%s\n", c.step, c.phase)
	}
	fmt.Println("survived")
}

func TestEnvCutStopsTheProcess(t *testing.T) {
	t.Parallel()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCutHelperProcess$", "-test.v")
	cmd.Env = append(os.Environ(), helperEnv+"=1", rfault.EnvCut+"=2:after_intent")
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != CutExitCode {
		t.Fatalf("exit = %v, want exit code %d\n%s", err, CutExitCode, out)
	}
	got := string(out)
	for _, want := range []string{"passed 1:after_intent", "passed 2:before_intent"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	for _, bad := range []string{"passed 2:after_intent", "passed 2:after_call", "survived"} {
		if strings.Contains(got, bad) {
			t.Errorf("process went past the cut (%q):\n%s", bad, got)
		}
	}
}

// Not parallel: it swaps the process-wide hook.
func TestInstallRestoresThePreviousHook(t *testing.T) {
	first, _ := NewCutHook("1:after_call", nil)
	second, _ := NewCutHook("2:after_call", nil)
	restoreFirst := Install(first)
	restoreSecond := Install(second)
	if err := rfault.Cut("2", rfault.AfterCall); !errors.Is(err, ErrCut) {
		t.Fatalf("second hook not active: %v", err)
	}
	restoreSecond()
	if err := rfault.Cut("1", rfault.AfterCall); !errors.Is(err, ErrCut) {
		t.Fatalf("restore must bring back the first hook: %v", err)
	}
	if err := rfault.Cut("2", rfault.AfterCall); err != nil {
		t.Fatalf("second hook still active after restore: %v", err)
	}
	restoreFirst()
	if err := rfault.Cut("1", rfault.AfterCall); err != nil {
		t.Fatalf("first hook still active after restore: %v", err)
	}
}
