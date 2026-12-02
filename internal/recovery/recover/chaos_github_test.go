package recover

// T1a (DEV-849), chaos annex "1. GitHub Actions", row CH-01.5 at the command level
// (Takeover). The deploy-level half of the same row, and every other CH-01 row, is
// internal/recovery/run/chaos_github_rows_test.go.

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// CH-01.5: GitHub does not answer, so nobody can confirm that the previous attempt
// ended. An expired reservation does not prove the previous process died: the
// turn is not taken, nothing is written and GitHub is not asked to cancel anything.
// When GitHub answers again, the same takeover goes through.
func TestChaos_CH01_5_takeover_needs_github_to_confirm(t *testing.T) {
	t.Parallel()
	f := chaosBusyFixture(t)
	f.gh.SetError(errors.New("github: 503 service unavailable"))

	for range 3 { // GitHub stays down: every try refuses the same way
		res, err := Takeover(t.Context(), f.st, f.gh, f.in)
		if !errors.Is(err, ErrCannotConfirm) || res.Lease != nil {
			t.Fatalf("Takeover = %+v, %v; want ErrCannotConfirm and no lease", res, err)
		}
	}
	if n := f.db.writes.Load(); n != 0 {
		t.Fatalf("%d write(s) reached DynamoDB while GitHub was down, want none", n)
	}
	if n := f.gh.cancel.Load(); n != 0 {
		t.Fatalf("GitHub was asked to cancel %d time(s), want none: it could not even say whether the run is alive", n)
	}
	st := f.state(t)
	if st.Availability == model.AvailabilityAvailable || st.LeaseOwner != f.old.Owner || st.LeaseEpoch != f.old.Epoch {
		t.Fatalf("STATE = %+v, want the service still held by the previous process at epoch %d", st, f.old.Epoch)
	}

	f.gh.SetError(nil)
	f.gh.SetRun(takeoverRepo, 4900, 1, awsapi.RunCompleted)
	res, err := Takeover(t.Context(), f.st, f.gh, f.in)
	if err != nil || res.Lease == nil || res.Lease.Epoch != 2 {
		t.Fatalf("Takeover after GitHub came back = %+v, %v; want epoch 2", res, err)
	}
	if got := countKind(chaosSteps(t, f), model.StepTakeover); got != 1 {
		t.Fatalf("%d TAKEOVER steps, want 1", got)
	}
}
