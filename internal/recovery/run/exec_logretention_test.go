package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// logRetentionEnv is a one-function service whose log group exists with the
// retention Lambda gives it (never expires), and whose package asks for days.
func logRetentionEnv(t *testing.T, days any) (*env, string, string) {
	t.Helper()
	e := newEnv(t)
	e.logs = fakes.NewLogs()
	e.serverlessFn("a", "code-a")
	group := "/aws/lambda/" + e.names["a"]
	e.logs.AddGroup(group, 0)
	e.seedService()
	cfg := baseConfig()
	if days != nil {
		cfg["logRetentionDays"] = set(days)
	}
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg}), group
}

// The retention of the manifest is applied to the log group after a successful deploy, with the
// configured days (an int in memory, a float64 after the JSON round trip of a package).
func TestExecuteAppliesLogRetentionAfterASuccessfulDeploy(t *testing.T) {
	for name, days := range map[string]any{"int": 14, "float64 from JSON": float64(14)} {
		t.Run(name, func(t *testing.T) {
			e, h, group := logRetentionEnv(t, days)
			_, res, err := execute(t, e, e.execInput(h, "x1"))
			if err != nil || res.Status != model.OpSucceeded || len(res.Warnings) != 0 {
				t.Fatalf("err %v result %+v", err, res)
			}
			if got, ok := e.logs.Retention(group); !ok || got != 14 {
				t.Fatalf("retention = %d (exists %v), want 14", got, ok)
			}
			if calls := e.logs.Calls(); len(calls) != 1 || calls[0].Group != group || calls[0].Days != 14 {
				t.Fatalf("calls = %+v", calls)
			}
		})
	}
}

// Without logRetentionDays (or 0) nothing is called, as in the non-recoverable deploy.
func TestExecuteDoesNotApplyLogRetentionWhenNotConfigured(t *testing.T) {
	for name, days := range map[string]any{"absent": nil, "zero": 0} {
		t.Run(name, func(t *testing.T) {
			e, h, group := logRetentionEnv(t, days)
			if _, res, err := execute(t, e, e.execInput(h, "x1")); err != nil || res.Status != model.OpSucceeded {
				t.Fatalf("err %v result %+v", err, res)
			}
			if calls := e.logs.Calls(); len(calls) != 0 {
				t.Fatalf("calls = %+v", calls)
			}
			if got, _ := e.logs.Retention(group); got != 0 {
				t.Fatalf("retention changed to %d", got)
			}
		})
	}
}

// Like main, the call is not preceded by a read: a group that already has the value
// is set again (PutRetentionPolicy is idempotent) and the deploy is clean.
func TestExecuteLogRetentionIsIdempotent(t *testing.T) {
	e, h, group := logRetentionEnv(t, 30)
	e.logs.AddGroup(group, 30)
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil || res.Status != model.OpSucceeded || len(res.Warnings) != 0 {
		t.Fatalf("err %v result %+v", err, res)
	}
	if got, _ := e.logs.Retention(group); got != 30 || len(e.logs.Calls()) != 1 {
		t.Fatalf("retention %d calls %+v", got, e.logs.Calls())
	}
}

// A log group that does not exist yet (the function was never invoked) is skipped without a warning.
func TestExecuteLogRetentionSkipsAMissingGroup(t *testing.T) {
	e, h, _ := logRetentionEnv(t, 7)
	e.logs = fakes.NewLogs() // no group
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil || res.Status != model.OpSucceeded || len(res.Warnings) != 0 {
		t.Fatalf("err %v result %+v", err, res)
	}
}

// A failure is a warning: the deploy still SUCCEEDED, with no error (exit code unchanged).
func TestExecuteLogRetentionFailureIsAWarningNotAFailure(t *testing.T) {
	e, h, _ := logRetentionEnv(t, 14)
	e.logs.RejectAll(errors.New("AccessDenied"))
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err %v result %+v", err, res)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "log retention failed") || !strings.Contains(res.Warnings[0], "AccessDenied") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	if st := e.state(t); st.Generation != 2 {
		t.Fatalf("state = %+v", st)
	}
}

// A deploy that does not succeed never applies it (as main, which applies it only after the deploy).
func TestExecuteDoesNotApplyLogRetentionWhenTheDeployFails(t *testing.T) {
	e, h, group := logRetentionEnv(t, 14)
	e.failHealth("a", "2")
	_, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status == model.OpSucceeded {
		t.Fatalf("setup: the deploy succeeded: %+v", res)
	}
	if calls := e.logs.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %+v", calls)
	}
	if got, _ := e.logs.Retention(group); got != 0 {
		t.Fatalf("retention = %d", got)
	}
}

// A deploy that fails AFTER the alias moved is rolled back (ROLLED_BACK, the previous version restored) and does not set the
// retention either: the retention is for a deploy that is going to stay (survivor M14 of the DEV-909 review).
func TestExecuteDoesNotApplyLogRetentionWhenTheDeployIsRolledBack(t *testing.T) {
	e, h, group := logRetentionEnv(t, 14)
	e.lam.SetRoller(func() float64 { return 0 }) // the green share gets the invocations
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack {
		t.Fatalf("setup: the deploy was not rolled back: err %v result %+v", err, res)
	}
	if v := e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("setup: the alias is on %q, the move was not undone", v)
	}
	if calls := e.logs.Calls(); len(calls) != 0 {
		t.Fatalf("calls = %+v, a rolled-back deploy set the log retention", calls)
	}
	if got, _ := e.logs.Retention(group); got != 0 {
		t.Fatalf("retention = %d", got)
	}
}

// A resumed deploy that finishes forward applies it too: the cut process may not have reached it.
func TestResumeAppliesLogRetentionWhenItFinishesTheDeploy(t *testing.T) {
	e, h, group := logRetentionEnv(t, 14)
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(h, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	if n := len(e.logs.Calls()); n != 0 {
		t.Fatalf("applied before the deploy finished: %d calls", n)
	}
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	in, _ := e.resumeInput(t, h)
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if got, _ := e.logs.Retention(group); got != 14 {
		t.Fatalf("retention = %d, want 14", got)
	}
}
