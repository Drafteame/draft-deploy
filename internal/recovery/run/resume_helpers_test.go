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

// resumeInput is the input of a resume of the package hash. GitHub says the run 4821/1 (the process that
// died) ended.
func (e *env) resumeInput(t *testing.T, hash string) (ResumeInput, *fakes.GitHub) {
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
