package recover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// ErrRecoveryDisabled: the recoverable mode is off (no state table and package
// bucket), so status and cancel have nothing to read and do nothing.
var ErrRecoveryDisabled = errors.New("recoverable mode is not active: set --state-table and --package-bucket (or DRAFT_DEPLOY_STATE_TABLE and DRAFT_DEPLOY_PACKAGE_BUCKET); nothing was done")

// CommandEnv is what the status and cancel commands need from the outside. The
// cobra commands fill it from the flags; tests fill it with fakes.
type CommandEnv struct {
	// Config is the resolved recoverable mode switch (recovery.Resolve).
	Config recovery.Config
	// Factory builds the AWS clients; it is only called when Config.Enabled().
	Factory recovery.ClientFactory
	// Identity returns the account and region of the credentials, used when the
	// command was not given them.
	Identity func(ctx context.Context) (account, region string, err error)
	// Lease is the reservation of S2/G1 for cancel.
	Lease func(st *store.Store) CancelLease
	// CFN builds the CloudFormation client (`exit`).
	CFN awsapi.CloudFormation
	// Now is the clock; defaults to time.Now.
	Now func() time.Time
	// NewID returns a unique id for the lease owner; defaults to random hex.
	NewID func() string
	// Out receives the result (stdout).
	Out io.Writer
}

func (e CommandEnv) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e CommandEnv) newID() string {
	if e.NewID != nil {
		return e.NewID()
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", e.now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// open builds the store of the recoverable mode, or ErrRecoveryDisabled.
func (e CommandEnv) open(ctx context.Context) (*store.Store, *recovery.Clients, error) {
	if !e.Config.Enabled() {
		return nil, nil, ErrRecoveryDisabled
	}
	clients, err := recovery.Activate(ctx, e.Config, e.Factory)
	if err != nil {
		return nil, nil, err
	}
	st, err := store.New(clients.DynamoDB, e.Config.StateTable, store.WithClock(e.now))
	if err != nil {
		return nil, nil, err
	}
	return st, clients, nil
}

// identity fills account and region from the credentials when missing.
func (e CommandEnv) identity(ctx context.Context, account, region string) (string, string, error) {
	if account != "" && region != "" {
		return account, region, nil
	}
	if e.Identity == nil {
		return "", "", errors.New("account and region are unknown: pass --account and --region")
	}
	a, r, err := e.Identity(ctx)
	if err != nil {
		return "", "", err
	}
	return statusOr(account, a), statusOr(region, r), nil
}

// StatusOptions are the flags of `status`.
type StatusOptions struct {
	Service, Stage, Account, Region string
	Blocked, JSON                   bool
}

// RunStatus runs `status` and `status --blocked`. It only reads.
func RunStatus(ctx context.Context, env CommandEnv, opts StatusOptions) error {
	st, clients, err := env.open(ctx)
	if err != nil {
		return err
	}
	if opts.Blocked {
		scanner, ok := clients.DynamoDB.(statusScanner)
		if !ok {
			return errors.New("the DynamoDB client cannot Scan; status --blocked is not available")
		}
		rep, err := NewStatusReader(st, scanner, env.Config.StateTable, env.now).Blocked(ctx)
		if err != nil {
			return err
		}
		write := rep.WriteText
		if opts.JSON {
			write = func(w io.Writer) error { return rep.WriteJSON(w) }
		}
		if err := write(env.Out); err != nil {
			return err
		}
		if len(rep.Unreadable) > 0 {
			return fmt.Errorf("%w: %d row(s), see \"unreadable\"", ErrBlockedUnreadable, len(rep.Unreadable))
		}
		return nil
	}
	if opts.Service == "" || opts.Stage == "" {
		return errors.New("status needs --service-name and --stage (or --blocked)")
	}
	account, region, err := env.identity(ctx, opts.Account, opts.Region)
	if err != nil {
		return err
	}
	rep, err := NewStatusReader(st, nil, "", env.now).Service(ctx, StatusRequest{
		Account: account, Region: region, Service: opts.Service, Stage: opts.Stage,
	})
	if err != nil {
		return err
	}
	if opts.JSON {
		return rep.WriteJSON(env.Out)
	}
	return rep.WriteText(env.Out, env.now())
}

// CancelOptions are the flags of `cancel`.
type CancelOptions struct {
	Service, Stage, Account, Region string
	Reason, RunID                   string
	// Actor signs the cancel (cancelActor); a hash or a role. Zero: not written.
	Actor telemetry.Actor
}

// RunCancel runs `cancel`.
func RunCancel(ctx context.Context, env CommandEnv, opts CancelOptions) error {
	_, err := RunCancelResult(ctx, env, opts)
	return err
}

// RunCancelResult runs `cancel` and returns what it closed (the zero CancelResult when it closed nothing).
func RunCancelResult(ctx context.Context, env CommandEnv, opts CancelOptions) (CancelResult, error) {
	if rerr := validateCancelReason(opts.Reason); rerr != nil {
		// Checked before anything else: a bad reason never reaches AWS.
		if !env.Config.Enabled() {
			return CancelResult{}, ErrRecoveryDisabled
		}
		return CancelResult{}, rerr
	}
	st, _, err := env.open(ctx)
	if err != nil {
		return CancelResult{}, err
	}
	if env.Lease == nil {
		return CancelResult{}, errors.New("cancel needs the reservation of the recoverable mode, which is not wired in this build")
	}
	account, region, err := env.identity(ctx, opts.Account, opts.Region)
	if err != nil {
		return CancelResult{}, err
	}
	runID := statusOr(opts.RunID, "local")
	res, err := NewCanceller(st, env.Lease(st)).Cancel(ctx, CancelRequest{
		Account: account, Region: region, Service: opts.Service, Stage: opts.Stage,
		Owner: "cancel:" + runID + ":" + env.newID(), RunID: runID, Reason: opts.Reason, Actor: opts.Actor,
	})
	if err != nil {
		return CancelResult{}, err
	}
	_, err = fmt.Fprintf(env.Out, "Cancelled operation %s of %s/%s (generation stays %d). Reason: %s\n",
		res.OperationID, opts.Service, opts.Stage, res.Generation, res.Reason)
	return res, err
}
