package run

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// After a ROLLED_BACK the function's $LATEST (and its RevisionId) stay as the deploy
// left them: the next deploy of the service must not read that as drift. This runs the
// real L1 observation, the real baseline written by the rollback and the real L3.
func TestNextDeployAfterARolledBackOneIsNotBlockedByTheChangedLatest(t *testing.T) {
	for name, cfgChange := range map[string]bool{"code": false, "code and configuration": true} {
		t.Run(name, func(t *testing.T) { nextDeployAfterRollback(t, cfgChange) })
	}
}

func nextDeployAfterRollback(t *testing.T, cfgChange bool) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	if cfgChange {
		cfg["timeout"] = set(30)
	}
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version == "2" {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	var rb *RolledBackError
	if !errors.As(err, &rb) || res.Status != model.OpRolledBack {
		t.Fatalf("setup: err %v result %+v", err, res)
	}
	// $LATEST carries the code of the failed deploy; the next package is another one.
	e.lam.SetInvokeHandler(e.names["a"], "live", nil)
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	s, err := Run(t.Context(), e.execDeps(), e.execInput(h2, "x2"))
	var de *planner.DriftError
	if errors.As(err, &de) {
		t.Fatalf("the next deploy reads the changed $LATEST as drift: %v", err)
	}
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	s.Finish(nil)
}
