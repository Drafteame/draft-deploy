package recover

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// A service that left draft-deploy (DEV-964) refuses `revert` like every other command: nothing is moved and nothing is written.
func TestRevertRefusesAnExitedService(t *testing.T) {
	f := twoReleases(t)
		st, err := f.st.GetStateRaw(t.Context(), rbPK)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Exit(t.Context(), store.ExitInput{State: st, OpID: "op-exit-1", Actor: "tester", StackID: "arn:aws:cloudformation:us-east-1:123456789012:stack/svc-dev/1"}); err != nil {
		t.Fatalf("exit: %v", err)
	}
	writes := f.lambdaWrites()

	_, err = f.revert(nil)
	var se *store.ServiceExitedError
	if !errors.Is(err, store.ErrServiceExited) || !errors.As(err, &se) || !strings.Contains(err.Error(), "left draft-deploy on") {
		t.Fatalf("revert on an exited service: %v, want the exited refusal", err)
	}
	if got := f.lambdaWrites(); got != writes {
		t.Fatalf("%d Lambda writes during a refused revert", got-writes)
	}
	if v := f.alias("a"); v != "2" {
		t.Fatalf("alias of a = %s, want it untouched at 2", v)
	}
}
