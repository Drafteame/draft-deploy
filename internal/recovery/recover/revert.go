package recover

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Errors of `revert` (DEV-943). Test them with errors.Is / errors.As.
var (
	// ErrRevertInput: the request is incomplete or contradicts itself (both targets, a
	// generation that is not before the current one, a function the target generation did
	// not have, a continuation whose target differs). Nothing was written.
	ErrRevertInput = errors.New("recover: invalid revert request")
	// ErrRevertTarget: the generation to go back to cannot be found or is not unique (a
	// commit with no closed deploy, or with several; a baseline that is missing or
	// ambiguous in S3). Nothing was written.
	ErrRevertTarget = errors.New("recover: the revert target cannot be resolved")
	// ErrRevertBusy: another process holds the service and its lease is live, or its run is
	// not confirmed ended. Nothing was changed; retry later.
	ErrRevertBusy = errors.New("recover: the service is busy")
	// ErrRevertBlocked: the service is BLOCKED (by another operation, which a person decides
	// with rollback or adopt) or this revert blocked it. *RevertBlockedError carries why.
	ErrRevertBlocked = errors.New("recover: revert blocked")
	// ErrRevertRefused: the preflight found a target version that no longer exists or whose
	// code hash differs. No alias moved and the operation ended FAILED. *RevertRefusedError
	// lists every problem.
	ErrRevertRefused = errors.New("recover: revert refused, nothing was changed")
	// ErrRevertUnhealthy: the revert CLOSED (every alias is on its target version) but a
	// function failed its informative healthcheck. Nothing was moved again.
	ErrRevertUnhealthy = errors.New("recover: reverted, but a function is unhealthy")
)

// RevertRefusedError is ErrRevertRefused with what the preflight found.
type RevertRefusedError struct {
	OpID     string
	Target   int64    // the generation the revert would have gone back to
	Problems []string // one per function and version, sorted
}

// Error implements error.
func (e *RevertRefusedError) Error() string {
	if e.OpID == "" { // refused before any operation was created
		return fmt.Sprintf("%v: %s", ErrRevertRefused, strings.Join(e.Problems, "; "))
	}
	return fmt.Sprintf("%v: the revert of operation %s to generation %d was refused before moving anything: %s",
		ErrRevertRefused, e.OpID, e.Target, strings.Join(e.Problems, "; "))
}

// Is makes errors.Is(err, ErrRevertRefused) true.
func (e *RevertRefusedError) Is(t error) bool { return t == ErrRevertRefused }

// RevertBlockedError is the service BLOCKED: by another operation (Cause says which) or by
// this revert after it went as far as it could.
type RevertBlockedError struct {
	OpID   string
	Reason model.BlockReason
	Step   int64
	Cause  error
}

// Error implements error.
func (e *RevertBlockedError) Error() string {
	return fmt.Sprintf("%v: operation %s is BLOCKED (%s, step %d): %v", ErrRevertBlocked, e.OpID, e.Reason, e.Step, e.Cause)
}

// Is makes errors.Is(err, ErrRevertBlocked) true.
func (e *RevertBlockedError) Is(t error) bool { return t == ErrRevertBlocked }

// Unwrap exposes the cause.
func (e *RevertBlockedError) Unwrap() error { return e.Cause }

// RevertUnhealthyError is ErrRevertUnhealthy with the functions that failed their healthcheck.
type RevertUnhealthyError struct {
	OpID      string
	Functions []string // "function: reason"
}

// Error implements error.
func (e *RevertUnhealthyError) Error() string {
	return fmt.Sprintf("%v: operation %s is closed and every alias is on its target version, but the healthcheck failed for %s; nothing was moved again",
		ErrRevertUnhealthy, e.OpID, strings.Join(e.Functions, "; "))
}

// Is makes errors.Is(err, ErrRevertUnhealthy) true.
func (e *RevertUnhealthyError) Is(t error) bool { return t == ErrRevertUnhealthy }

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		switch {
		case errors.Is(err, ErrRevertInput), errors.Is(err, ErrRevertTarget):
			return telemetry.ClassValidation, true
		case errors.Is(err, ErrRevertBusy), errors.Is(err, ErrRevertBlocked), errors.Is(err, ErrRevertRefused), errors.Is(err, ErrRevertUnhealthy):
			return telemetry.ClassConflict, true
		}
		return "", false
	})
}

// RevertDeps are the collaborators of Revert: those of Rollback (the steps, the lease and the
// engine are the same), with a Baseline that can also find a generation by number
// (baseline.Finder; *baseline.S3Baseline is one).
type RevertDeps struct {
	RollbackDeps
}

// RevertInput is one `revert`.
type RevertInput struct {
	Service, Stage, Account, Region string
	// Repo is "owner/name", the GitHub repository of the run that holds a lease this process
	// has to take over (an interrupted revert).
	Repo string
	// Owner is the identity of this process in the lease (store.NewOwner).
	Owner store.Owner
	// Alias is the production alias (default "live").
	Alias string
	// Function limits the revert to one function KEY of the baseline ("" = the whole service).
	Function string
	// ToGeneration is the generation to go back to; ToSHA is a commit whose closed, successful
	// deploy decides it. At most one; with neither the target is the generation before the
	// current one. A revert that is run again after a cut continues the target it recorded:
	// a target given now must name the same one.
	ToGeneration int64
	ToSHA        string
	// FunctionHealth, SkipHealthcheck and Concurrency are those of RollbackInput.
	FunctionHealth  map[string]alias.Health
	SkipHealthcheck bool
	Concurrency     int
	// Actor is who runs the revert (run.DeployActor); it is recorded as the rolledBackBy of the REVERT operation. Optional.
	Actor string
}

func (in RevertInput) validate() error {
	switch {
	case in.Service == "" || in.Stage == "" || in.Account == "" || in.Region == "":
		return fmt.Errorf("%w: service, stage, account and region are required", ErrRevertInput)
	case in.Owner.Name == "" || in.Owner.RunID == "":
		return fmt.Errorf("%w: a lease owner is required (store.NewOwner)", ErrRevertInput)
	case !ValidRepo(in.Repo):
		return fmt.Errorf("%w: the GitHub repository must be owner/name", ErrRevertInput)
	case in.ToGeneration < 0:
		return fmt.Errorf("%w: --to-generation must be a generation number (1 or more)", ErrRevertInput)
	case in.ToGeneration > 0 && in.ToSHA != "":
		return fmt.Errorf("%w: give --to-generation or --to-sha, not both", ErrRevertInput)
	case in.ToSHA != "" && !shaRE.MatchString(in.ToSHA):
		return fmt.Errorf("%w: --to-sha must be the full 40 or 64 hex characters of the commit (it is compared with the commit each deploy recorded)", ErrRevertInput)
	}
	return nil
}

func (in RevertInput) rollbackInput() RollbackInput {
	return RollbackInput{
		Service: in.Service, Stage: in.Stage, Account: in.Account, Region: in.Region, Repo: in.Repo, Owner: in.Owner, Alias: in.Alias,
		FunctionHealth: in.FunctionHealth, SkipHealthcheck: in.SkipHealthcheck, Concurrency: in.Concurrency,
	}
}

// RevertResult says what revert did.
type RevertResult struct {
	OpID string
	// Status is SUCCEEDED when it closed.
	Status model.OpStatus
	// FromGeneration is the generation the service was at; ToGeneration the one whose versions
	// the aliases went back to; ClosedGeneration the new one that holds the observed state.
	FromGeneration, ToGeneration, ClosedGeneration int64
	// Resumed is true when this run finished a revert that had been cut.
	Resumed bool
	// Moved lists the functions whose alias this run moved; AlreadyThere the ones found on the
	// target version already (a cut run moved them, or nothing had to move).
	Moved, AlreadyThere []string
	// Warnings are the differences and limits the operator must read (see runbook-emergency);
	// Notes are what was compared and found equal, or could not be compared.
	Warnings, Notes []string
	// Unhealthy lists, as "function: reason", the functions whose healthcheck failed.
	Unhealthy []string
	// BlockReason and BlockStep are set when the result is a block.
	BlockReason model.BlockReason
	BlockStep   int64
	// Refused is set when the preflight refused (the operation ended FAILED).
	Refused []string
}

// NotReverted is what revert never reverts, in the words the command prints after a success and
// the help and the runbooks repeat (one source, so they cannot drift apart).
var NotReverted = []string{
	"IAM permissions added by the release",
	"triggers (event source mappings, filters, batch sizes) of the release",
	"the HTTP API (routes, integrations, stage) of the release",
	"configuration that lives outside the version (reserved and provisioned concurrency, asynchronous invocation, tags)",
	"data or schema changes",
	"functions created after the target generation",
}

var shaRE = regexp.MustCompile(`^([0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

// target is the baseline revert goes back to and the baseline of the generation the service is
// at (the one the new baseline carries over what was not moved from).
type revertTarget struct {
	Generation int64
	Doc        baseline.Doc
	Current    baseline.Doc
}
