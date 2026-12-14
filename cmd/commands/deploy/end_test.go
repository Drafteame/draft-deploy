package deploy

import (
	"errors"
	"fmt"
	"testing"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// The last line of a deploy: a clean interrupt is a warning "deploy interrupted: ...", every other end is "deploy failed: ..." at error
// level, and the exit code is the one the deploy decided (4 for an operation still open).
func TestEndOfDeployLine(t *testing.T) {
	interrupted := &deployaction.ExitError{Code: 4, Err: &runpkg.InterruptedError{OpID: "op-1"}}
	blocked := &deployaction.ExitError{Code: 2, Err: fmt.Errorf("%w (MANUAL_INTERVENTION, op op-1): context canceled", runpkg.ErrBlocked)}
	for _, tc := range []struct {
		name string
		err  error
		warn bool
		line string
		code int
	}{
		{"clean interrupt", interrupted, true,
			"deploy interrupted: run: interrupted between steps, operation op-1 is still RUNNING and the reservation was released: context canceled", 4},
		{"blocked", blocked, false, "deploy failed: " + blocked.Error(), 2},
		{"plain error", errors.New("boom"), false, "deploy failed: boom", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			warn, line, code := endOfDeploy(tc.err)
			if warn != tc.warn || line != tc.line || code != tc.code {
				t.Fatalf("got (%v, %q, %d), want (%v, %q, %d)", warn, line, code, tc.warn, tc.line, tc.code)
			}
		})
	}
}
