package alias_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

// Healthcheck is the invocation of the steps without the ledger: same judgement, no step.
func TestHealthcheckWithoutAStep(t *testing.T) {
	t.Parallel()
	e := newEnv(t, false)
	before := len(e.steps())
	p := e.params(true)

	if err := e.ctl.Healthcheck(t.Context(), p, live); err != nil {
		t.Fatalf("healthy alias: %v", err)
	}
	if e.invokedWith(live) != 1 {
		t.Fatalf("invocations of the alias = %d, want 1", e.invokedWith(live))
	}

	e.failing(e.blue) // the alias serves blue
	err := e.ctl.Healthcheck(t.Context(), p, live)
	if !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("function error: err = %v, want ErrHealthcheck", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("the body of the answer leaked into the error")
	}

	e.returns500(e.blue)
	p.Health.RequireHTTPStatus = true
	if err := e.ctl.Healthcheck(t.Context(), p, live); !errors.Is(err, alias.ErrHealthcheck) {
		t.Fatalf("HTTP 500: err = %v, want ErrHealthcheck", err)
	}
	if got := len(e.steps()); got != before {
		t.Fatalf("the ledger has %d steps, want %d: Healthcheck must write none", got, before)
	}
}
