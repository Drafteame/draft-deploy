package deploy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/heartbeat"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// gitAncestry runs `git merge-base --is-ancestor` in the current checkout.
type gitAncestry struct{}

// IsAncestor implements run.Git. Exit 0 is yes, exit 1 is no; anything else (no git, a commit the clone does not have) is "cannot tell".
func (gitAncestry) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	out, err := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", ancestor, descendant).CombinedOutput()
	if err == nil {
		return true, nil
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %v: %s", err, strings.TrimSpace(string(out)))
}

func (r *Recovery) git() run.Git {
	if r.Git != nil {
		return r.Git
	}
	return gitAncestry{}
}

func (r *Recovery) out() io.Writer {
	if r.Out != nil {
		return r.Out
	}
	return os.Stdout
}

// notice prints a GitHub notice annotation (and logs the same text).
func (r *Recovery) notice(title, msg string) {
	log.Infof("%s: %s", title, msg)
	fmt.Fprintf(r.out(), "::notice title=%s::%s\n", outcome.EscapeProperty(title), outcome.EscapeData(msg))
}

// holderRunURL links the run named by a lease run id ("<github run>/<attempt>").
func (r *Recovery) holderRunURL(leaseRun string) string {
	id, _, _ := strings.Cut(leaseRun, "/")
	server, repo := strings.TrimRight(r.env("GITHUB_SERVER_URL"), "/"), r.env("GITHUB_REPOSITORY")
	if id == "" || server == "" || repo == "" {
		return ""
	}
	return server + "/" + repo + "/actions/runs/" + id
}

// waitIdle is run.WaitIdle for this deploy: the notice annotation names who holds the service and until when.
func (r *Recovery) waitIdle(ctx context.Context, st run.StateReader, pk string, in run.Input, wait time.Duration) (time.Duration, error) {
	return run.WaitIdle(ctx, st, pk, run.WaitOptions{
		Cap: wait, Now: r.WaitNow, Sleep: r.WaitSleep,
		Tick: func(waited, limit time.Duration, holderOp string) {
			line := fmt.Sprintf("waiting for deploy %s of this service, %s of %s", holderOp, waited.Round(time.Second), limit.Round(time.Second))
			heartbeat.SetStatus(func() string { return line })
			log.Info(line)
		},
		Notify: func(f outcome.Facts) {
			f.Service, f.Stage = in.Service, in.Stage
			f.HolderRunURL = r.holderRunURL(f.HolderRun)
			title, why, action := outcome.Of(outcome.BusyWaiting, f)
			r.notice(title, why+" "+action)
		},
	})
}

// ordering applies the rule "the newest commit ends live" for this deploy's commit.
func (r *Recovery) ordering(ctx context.Context, st run.LedgerReader, pk string, in run.Input, onStale, allowOlder bool) run.Decision {
	dec, err := run.Supersede(ctx, st, r.git(), pk, in.ReleaseSHA, onStale, allowOlder)
	if err != nil {
		log.Warnf("recoverable deploy: the ordering of commits could not be checked: %v", err)
		return run.Decision{Warning: fmt.Sprintf("the ordering of commits could not be checked: %v", err)}
	}
	return dec
}

// early is the end of a deploy decided before the package is prepared.
type early struct{ err error }

// beforePackage is what --wait-busy does before `prepare` reads the generation: wait while another run holds the service, then
// skip the deploy when a newer commit is already live. A non-nil early means "end here with this Report".
func (r *Recovery) beforePackage(ctx context.Context, st run.LedgerReader, pk string, in run.Input, wait time.Duration, allowOlder bool) (run.Report, *early, []string) {
	if _, err := r.waitIdle(ctx, st, pk, in, wait); err != nil {
		return run.ReportOfError(err, nil, ""), &early{err: err}, nil
	}
	dec := r.ordering(ctx, st, pk, in, false, allowOlder)
	if dec.Verdict == run.VerdictSuperseded {
		return run.SupersededReport(dec.LiveSHA), &early{}, nil
	}
	if dec.Warning != "" {
		return run.Report{}, nil, []string{dec.Warning}
	}
	return run.Report{}, nil, nil
}

// maxOrderedTries bounds the loop of orderedDeploy: a wait, a refresh and one more try.
const maxOrderedTries = 4

// orderedDeploy finishes a deploy that already ran once (rep, err) under --wait-busy and keeps the newest commit live:
//   - BUSY is the race between the wait and the lease: wait again and deploy again;
//   - a stale package means another deploy closed first. If the live commit is this one or built on it, there is nothing left to do
//     (superseded, exit 0). If this commit is newer than the live one, ONE more try with the generation read now: the package does not
//     depend on it. When the history cannot decide, the stale error stands and a warning says why.
func (r *Recovery) orderedDeploy(ctx context.Context, st run.LedgerReader, pk string, in run.Input, wait time.Duration, allowOlder bool,
	rep run.Report, err error, deploy func(context.Context, run.Input) (run.Report, error)) (run.Report, []string, error) {
	var notes []string
	refreshed := false
	for tries := 0; tries < maxOrderedTries; tries++ {
		var busy *run.BusyError
		switch {
		case errors.As(err, &busy):
			if _, werr := r.waitIdle(ctx, st, pk, in, wait); werr != nil {
				return run.ReportOfError(werr, nil, ""), notes, werr
			}
			// Whoever held the service may have put a newer commit live: the same rule as before the first try.
			if dec := r.ordering(ctx, st, pk, in, false, allowOlder); dec.Verdict == run.VerdictSuperseded {
				return run.SupersededReport(dec.LiveSHA), notes, nil
			}
		case errors.Is(err, planner.ErrStalePackage):
			dec := r.ordering(ctx, st, pk, in, true, allowOlder)
			if dec.Verdict == run.VerdictSuperseded {
				return run.SupersededReport(dec.LiveSHA), notes, nil
			}
			if dec.Verdict != run.VerdictNewer || refreshed {
				if dec.Warning != "" {
					notes = append(notes, dec.Warning)
				}
				return rep, notes, err
			}
			refreshed = true
			in.PreparedBase = &dec.Current
			log.Infof("recoverable deploy: another deploy closed first and this commit is newer than the live one: deploying again against generation %d", dec.Current)
		default:
			return rep, notes, err
		}
		rep, err = deploy(ctx, in)
	}
	return rep, notes, err
}
