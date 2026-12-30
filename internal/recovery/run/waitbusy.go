package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Defaults of --wait-busy.
const (
	// DefaultWaitBusy is the cap of --wait-busy without a value.
	DefaultWaitBusy = 15 * time.Minute
	// DefaultWaitPoll is how often a wait reads the state of the service.
	DefaultWaitPoll = 15 * time.Second
	// waitNotifyEvery is how often a wait repeats its notice.
	waitNotifyEvery = time.Minute
)

// EnvDeployCommit is the commit CHECKED OUT for the deploy (the CI action exports it from `git rev-parse HEAD`). GITHUB_SHA is the
// commit the workflow was launched from, which is another one when a run deploys an explicit version.
const EnvDeployCommit = "DEPLOY_COMMIT"

// CheckoutSHA is the commit this process deploys: DEPLOY_COMMIT (the checkout) and, when the CI did not export it, GITHUB_SHA. The
// result is not validated here: the callers refuse what is not a commit SHA. A set but malformed DEPLOY_COMMIT is NOT replaced
// by GITHUB_SHA, which would record the wrong commit without a word.
func CheckoutSHA(getenv func(string) string) string {
	if s := strings.TrimSpace(getenv(EnvDeployCommit)); s != "" {
		return s
	}
	return strings.TrimSpace(getenv("GITHUB_SHA"))
}

// EnvWaitBusy is the environment variable behind --wait-busy: a duration (`10m`), or `true` for DefaultWaitBusy.
const EnvWaitBusy = "DRAFT_DEPLOY_WAIT_BUSY"

// EnvAllowOlder is the environment variable behind --allow-older.
const EnvAllowOlder = "DRAFT_DEPLOY_ALLOW_OLDER"

// WaitBusyFromEnv reads EnvWaitBusy through getenv: empty and `false` are off (0); `true` is DefaultWaitBusy; anything else
// must be a positive duration.
func WaitBusyFromEnv(getenv func(string) string) (time.Duration, error) {
	v := strings.TrimSpace(getenv(EnvWaitBusy))
	switch strings.ToLower(v) {
	case "", "false", "0":
		return 0, nil
	case "true", "1":
		return DefaultWaitBusy, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration such as 10m, or true; got %q", EnvWaitBusy, v)
	}
	return d, nil
}

// StateReader is the part of the store a wait reads.
type StateReader interface {
	GetState(ctx context.Context, pk string) (model.State, error)
}

// opCommit is the commit an open operation deploys, read from its OP row when the state reader can read operations (the
// store can). Empty when it cannot: the busy error then names the run only.
func opCommit(ctx context.Context, st StateReader, pk, opID string) string {
	r, ok := st.(interface {
		GetOp(ctx context.Context, pk, opID string) (model.Op, error)
	})
	if !ok {
		return ""
	}
	op, err := r.GetOp(ctx, pk, opID)
	if err != nil {
		return ""
	}
	return op.ReleaseSHA
}

// WaitOptions configure WaitIdle. Zero values take the defaults; Now and Sleep are injectable so tests do not wait.
type WaitOptions struct {
	Cap, Poll time.Duration
	Now       func() time.Time
	Sleep     func(ctx context.Context, d time.Duration) error
	// Notify is called when the wait starts and every minute after, with what to tell the developer.
	Notify func(f outcome.Facts)
	// Tick is called at every poll while the service is still BUSY (every Poll, 15 s by default), with how long the wait has
	// lasted, its cap and the operation that holds the service: the deploy log says what it waits for between two notices.
	Tick func(waited, cap time.Duration, holderOp string)
}

func (o WaitOptions) withDefaults() WaitOptions {
	if o.Cap <= 0 {
		o.Cap = DefaultWaitBusy
	}
	if o.Poll <= 0 {
		o.Poll = DefaultWaitPoll
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return o
}

// WaitIdle waits while the service is BUSY (another run holds the lease) and returns how long it waited. It returns nil as
// soon as the service is not BUSY: AVAILABLE, never registered, or BLOCKED (BLOCKED needs a person, so it is not waited for:
// the deploy reports it). It returns a *BusyError when the cap passes, or when the lease of the holder ran out while its
// operation stayed open (nobody is running it: only `resume` or `takeover` frees it, and a wait cannot). It never takes over.
func WaitIdle(ctx context.Context, st StateReader, pk string, opts WaitOptions) (time.Duration, error) {
	o := opts.withDefaults()
	start := o.Now()
	ctx, end := telemetry.Start(ctx, telemetry.SpanBusyWait)
	var waited time.Duration
	var err error
	defer func() {
		telemetry.Annotate(ctx, telemetry.BusyWaitInfo{Waited: waited})
		end(err)
	}()
	lastNotice := time.Time{}
	for {
		state, rerr := st.GetState(ctx, pk)
		if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
			err = rerr
			return waited, err
		}
		if rerr != nil || state.Availability != model.AvailabilityBusy {
			waited = o.Now().Sub(start)
			return waited, nil
		}
		now := o.Now()
		waited = now.Sub(start)
		busy := &BusyError{OpID: state.ActiveOperationID, RunID: state.LeaseRunID, LeaseExpiresAt: state.LeaseExpiresAt, Waited: waited}
		// A BUSY service with an open operation and no leaseOwner was given up by a run that stopped at a clean cut
		// (YieldWrite, DEV-1521). Nothing runs it and no lease will expire, so waiting cannot free it: resume or takeover
		// does, and this wait fails at once. A live holder never looks like this: acquire and take-turn write the owner,
		// the expiry and BUSY in one conditional write, and the state is read with a consistent read, so there is no
		// window in which a live operation has no owner.
		if state.LeaseOwner == "" && state.ActiveOperationID != "" {
			busy.Interrupted = true
			busy.RunID = state.YieldedRunID
			busy.Commit = opCommit(ctx, st, pk, state.ActiveOperationID)
			err = busy
			return waited, err
		}
		expires := time.UnixMilli(state.LeaseExpiresAt)
		// A live holder renews its lease constantly. A lease that ended more than one poll ago with the state still BUSY
		// belongs to a run that died with its operation open.
		if state.LeaseExpiresAt > 0 && now.After(expires.Add(o.Poll)) {
			busy.LeaseExpired = true
			err = busy
			return waited, err
		}
		if waited >= o.Cap {
			err = busy
			return waited, err
		}
		if o.Tick != nil {
			o.Tick(waited, o.Cap, busy.OpID)
		}
		if o.Notify != nil && (lastNotice.IsZero() || now.Sub(lastNotice) >= waitNotifyEvery) {
			lastNotice = now
			f := outcome.Facts{HolderOp: busy.OpID, HolderRun: busy.RunID, Waited: waited, WaitCap: o.Cap}
			if state.LeaseExpiresAt > 0 {
				f.LeaseExpiresAt = expires
			}
			o.Notify(f)
		}
		if err = o.Sleep(ctx, min(o.Poll, o.Cap-waited)); err != nil {
			return time.Since(start), err
		}
	}
}
