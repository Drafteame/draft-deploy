package log

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// resetHooks isolates a test from the hooks of the others.
func resetHooks(t *testing.T) {
	t.Helper()
	exitMu.Lock()
	exitHooks = nil
	exitMu.Unlock()
	t.Cleanup(func() {
		exitMu.Lock()
		exitHooks = nil
		exitMu.Unlock()
	})
}

func TestRunAtExitRunsEachHookOnceInOrder(t *testing.T) {
	resetHooks(t)
	var order []string
	AtExit(func() { order = append(order, "a") })
	AtExit(func() { order = append(order, "b") })
	RunAtExit()
	RunAtExit() // the process closes through RunAtExit and then Exit: the second call must not repeat them
	if got := strings.Join(order, ","); got != "a,b" {
		t.Fatalf("hooks ran %q, want a,b once", got)
	}
	AtExit(func() { order = append(order, "c") })
	RunAtExit()
	if got := strings.Join(order, ","); got != "a,b,c" {
		t.Fatalf("a hook registered after a run must run at the next one: %q", got)
	}
}

// Exit, Exitf and Terminate run the hooks BEFORE the process ends and keep the exit code. They end the
// process, so they run in a child of the test binary.
func TestTheExitsRunTheHooksAndKeepTheCode(t *testing.T) {
	if mode := os.Getenv("LOG_TEST_EXIT_MODE"); mode != "" {
		AtExit(func() { _, _ = os.Stdout.WriteString("HOOK-RAN\n") })
		switch mode {
		case "terminate":
			Terminate(3)
		case "exit":
			Exit(4, "boom")
		case "exitf":
			Exitf(5, "boom %d", 1)
		}
		return
	}
	for mode, code := range map[string]int{"terminate": 3, "exit": 4, "exitf": 5} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTheExitsRunTheHooksAndKeepTheCode$")
		cmd.Env = append(os.Environ(), "LOG_TEST_EXIT_MODE="+mode)
		out, err := cmd.Output()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != code {
			t.Errorf("%s: err %v, want exit code %d", mode, err, code)
		}
		if !strings.Contains(string(out), "HOOK-RAN") {
			t.Errorf("%s: the AtExit hook did not run before the process ended (stdout %q)", mode, out)
		}
	}
}
