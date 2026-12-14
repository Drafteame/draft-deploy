package fakes

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// ErrRunNotFound is returned for a run attempt that the fake does not know.
var ErrRunNotFound = errors.New("fakes: run attempt not found")

// RunRef identifies one GitHub Actions run attempt.
type RunRef struct {
	Repo    string
	RunID   int64
	Attempt int
}

// GitHub is a fake of awsapi.GitHub that holds the status of each run attempt.
type GitHub struct {
	mu              sync.Mutex
	runs            map[RunRef]awsapi.RunStatus
	err             error
	cancelCompletes bool
	cancels         []RunRef
}

// NewGitHub returns a fake with no runs. By default a cancel completes the run.
func NewGitHub() *GitHub {
	return &GitHub{runs: map[RunRef]awsapi.RunStatus{}, cancelCompletes: true}
}

// SetRun sets the status of a run attempt, creating it if needed.
func (g *GitHub) SetRun(repo string, runID int64, attempt int, status awsapi.RunStatus) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.runs[RunRef{repo, runID, attempt}] = status
}

// SetError makes every call fail with err ("GitHub cannot answer"); nil clears it.
func (g *GitHub) SetError(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.err = err
}

// SetCancelCompletes chooses whether CancelRunAttempt moves the run to completed
// (true, the default) or only records the request (false).
func (g *GitHub) SetCancelCompletes(v bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cancelCompletes = v
}

// Cancels returns every cancel request received, in order.
func (g *GitHub) Cancels() []RunRef {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]RunRef(nil), g.cancels...)
}

// RunAttemptStatus implements awsapi.GitHub.
func (g *GitHub) RunAttemptStatus(_ context.Context, repo string, runID int64, attempt int) (awsapi.RunStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return "", g.err
	}
	st, ok := g.runs[RunRef{repo, runID, attempt}]
	if !ok {
		return "", fmt.Errorf("%w: %s %d/%d", ErrRunNotFound, repo, runID, attempt)
	}
	return st, nil
}

// CancelRunAttempt implements awsapi.GitHub.
func (g *GitHub) CancelRunAttempt(_ context.Context, repo string, runID int64, attempt int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	ref := RunRef{repo, runID, attempt}
	if _, ok := g.runs[ref]; !ok {
		return fmt.Errorf("%w: %s %d/%d", ErrRunNotFound, repo, runID, attempt)
	}
	g.cancels = append(g.cancels, ref)
	if g.cancelCompletes {
		g.runs[ref] = awsapi.RunCompleted
	}
	return nil
}
