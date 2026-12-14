package recover

import (
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// releaseSHAForTests is the commit an operation under test was created from (40 lowercase hex).
var releaseSHAForTests = strings.Repeat("ab", 20)

// Op.ReleaseSHA is written once, when the OP is created, and never changed: a takeover (R2) writes the OP and the STATE
// but must leave it as it was.
func TestTakeoverPreservesTheReleaseSHAOfTheOp(t *testing.T) {
	t.Parallel()
	f := newTakeoverFixture(t, awsapi.RunCompleted)
	if got := opReleaseSHA(t, f, testOpID); got != releaseSHAForTests {
		t.Fatalf("setup: ReleaseSHA = %q", got)
	}
	if _, err := Takeover(t.Context(), f.st, f.gh, f.in); err != nil {
		t.Fatal(err)
	}
	if s := f.state(t); s.LeaseOwner != f.in.Owner.Name {
		t.Fatalf("setup: the takeover did not happen: %+v", s)
	}
	if got := opReleaseSHA(t, f, testOpID); got != releaseSHAForTests {
		t.Fatalf("ReleaseSHA after the takeover = %q, want %q", got, releaseSHAForTests)
	}
}

func opReleaseSHA(t *testing.T, f *takeoverFixture, id string) string {
	t.Helper()
	op, err := f.st.GetOp(t.Context(), testPK, id)
	if err != nil {
		t.Fatal(err)
	}
	return op.ReleaseSHA
}

// The same for the cancel (R6): the operation ends CANCELLED and keeps the commit it was created from.
func TestCancelPreservesTheReleaseSHAOfTheOp(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := statusTestPK("orders", "prod")
	st := statusTestState(pk, model.AvailabilityBusy, "op1")
	st.LeaseOwner, st.LeaseEpoch, st.LeaseRunID = "run-old", 4, "5/1"
	st.LeaseExpiresAt = statusTestNow.UnixMilli() - 1000 // expired
	op := statusTestOp(pk, "op1", model.OpRunning)
	op.ReleaseSHA = releaseSHAForTests
	e.put(st, op)
	c, _ := cancelOver(e)

	if _, err := c.Cancel(t.Context(), cancelReq("wrong package")); err != nil {
		t.Fatal(err)
	}
	got, err := e.st.GetOp(t.Context(), pk, "op1")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != model.OpCancelled || got.ReleaseSHA != releaseSHAForTests {
		t.Fatalf("op after the cancel = status %s, ReleaseSHA %q; want CANCELLED and %q", got.Status, got.ReleaseSHA, releaseSHAForTests)
	}
}
