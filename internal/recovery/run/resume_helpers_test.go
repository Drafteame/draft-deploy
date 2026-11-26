package run

import (
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const resumeRepo = "Drafteame/api"

// resumeOwner is the process that resumes: another run of the same workflow (4822), never the one that died (4821/1).
func resumeOwner(t *testing.T) store.Owner {
	t.Helper()
	o, err := store.NewOwner(4822, 1, "r1")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// testReleaseSHA is the commit the operations of these tests were created from.
const testReleaseSHA = "0123456789abcdef0123456789abcdef01234567"

// stampRelease gives the open operation the commit it was created from when the deploy did not record one, and
// returns the commit a resume must run from (the operation's own). A service with no open operation has none to
// stamp: the sha is only the default.
func (e *env) stampRelease(t *testing.T) string {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil || st.ActiveOperationID == "" {
		return testReleaseSHA
	}
	op, err := e.store.GetOp(t.Context(), rPK, st.ActiveOperationID)
	if err != nil {
		return testReleaseSHA
	}
	if op.ReleaseSHA != "" {
		return op.ReleaseSHA
	}
	if err := e.store.Do(t.Context(), store.UpdateRow(op.Key, op.Revision, []store.Change{store.Set("releaseSha", testReleaseSHA)})); err != nil {
		t.Fatal(err)
	}
	return testReleaseSHA
}

// resumeInput is the input of a resume of the package hash, run from the commit that created the open operation.
// GitHub says the run 4821/1 (the process that died) ended.
func (e *env) resumeInput(t *testing.T, hash string) (ResumeInput, *fakes.GitHub) {
	t.Helper()
	in, gh := e.unstampedResumeInput(t, hash)
	in.CheckoutSHA = e.stampRelease(t)
	return in, gh
}

// unstampedResumeInput is resumeInput without touching the operation and with no commit: the test sets both.
func (e *env) unstampedResumeInput(t *testing.T, hash string) (ResumeInput, *fakes.GitHub) {
	t.Helper()
	in := e.execInput(hash, "x1")
	in.Owner = resumeOwner(t)
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	return ResumeInput{Input: in, Repo: resumeRepo, GitHub: gh}, gh
}

// die ends the process that ran s: the renewal stops (nothing else is written) and the reservation is left to
// expire. The clock moves past it, so a takeover is allowed.
func (e *env) die(s *Session) {
	s.Finish(nil)
	e.clk.Advance(store.LeaseDuration + time.Minute)
}

func (e *env) state(t *testing.T) model.State {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func (e *env) op(t *testing.T, id string) model.Op {
	t.Helper()
	op, err := e.store.GetOp(t.Context(), rPK, id)
	if err != nil {
		t.Fatal(err)
	}
	return op
}
