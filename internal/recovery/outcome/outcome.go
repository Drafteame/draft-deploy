// Package outcome is the catalog of how a deploy can end, written for the developer whose deploy it was: a title, why it
// ended that way (with the number that decided), the one thing to do, and links. The CLI emits it as outcome.json; backend-ci
// only renders it (GitHub annotation, job summary, Slack), so the text is the same everywhere. All text is English.
//
// The package is pure: it knows nothing about AWS or the run. internal/recovery/run classifies an error into an ID and Facts.
package outcome

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// SchemaVersion of outcome.json.
const SchemaVersion = 1

// ID names an outcome of the catalog.
type ID string

// Outcomes of the catalog.
const (
	RolledBackHealthcheck ID = "rolled_back.healthcheck"
	RolledBackErrors      ID = "rolled_back.errors"
	RolledBackNoData      ID = "rolled_back.no_data"
	RolledBackOther       ID = "rolled_back.other"
	// Outcomes of the recovery commands, written by rollback, revert, adopt, takeover and cancel.
	RolledBackByCommand   ID = "rolled_back.by_command"
	RolledBackUnhealthy   ID = "rolled_back.unhealthy"
	Reverted              ID = "reverted"
	Adopted               ID = "adopted"
	TookOver              ID = "took_over"
	Cancelled             ID = "cancelled"
	BlockedDrift          ID = "blocked.drift"
	BlockedRollbackFailed ID = "blocked.rollback_failed"
	BlockedOther          ID = "blocked.other"
	StalePackage          ID = "stale_package"
	Superseded            ID = "superseded"
	Busy                  ID = "busy"
	BusyWaiting           ID = "busy_waiting"
	Interrupted           ID = "interrupted"
	Resumed               ID = "resumed"
	AWSError              ID = "aws_error"
	AWSThrottled          ID = "aws_throttled"
	PreflightFailed       ID = "preflight_failed"
	ConfigError           ID = "config_error"
	NoOp                  ID = "noop"
	Failed                ID = "failed"
	Succeeded             ID = "succeeded"
)

// Severity is the GitHub annotation level of an outcome.
type Severity string

// Severities.
const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
	SeverityNotice  Severity = "notice"
)

// Facts are what the run knows about the outcome; the catalog turns them into text. Every field is optional.
type Facts struct {
	Service, Stage, Function, Operation string
	// Version is the new version of Function.
	Version string
	// LiveVersion is the version that keeps serving when the new one never got traffic (preflight_failed).
	LiveVersion string
	// Detail is the number or the line that decided (for example "error rate 3.2% > threshold 0.75%").
	Detail string
	// Base and Current are the generations of a stale package.
	Base, Current int64
	// HolderOp and HolderRun name who holds the service (busy); LeaseExpiresAt is when its lease ends (zero: unknown).
	HolderOp, HolderRun string
	LeaseExpiresAt      time.Time
	// HolderRunURL links the run that holds the service, when known.
	HolderRunURL string
	// LeaseExpired: the lease of the holder ran out but its operation is still open (the run is probably dead).
	LeaseExpired bool
	// Interrupted: the holder's operation was left open by a run that stopped at a clean cut (DEV-1521); HolderCommit is the
	// commit it was deploying, empty when unknown.
	Interrupted  bool
	HolderCommit string
	// Waited and WaitCap are how long a busy wait has lasted and its cap.
	Waited, WaitCap time.Duration
	// LiveSHA is the commit that is live (superseded).
	LiveSHA string
	// Reason is the short reason Function failed ("HTTP 500", "too many errors"). Also are the other functions that failed in the
	// same run with theirs; with any, the title and the why of a rollback or a failed preflight name all of them.
	Reason string
	Also   []FailedFunction
	// Percent is the share of traffic the new version had when it failed (0: unknown or none); ErrorRate and Threshold the
	// measured error rate and the policy it exceeded, as fractions (0: the rate did not decide).
	Hold                 time.Duration
	HoldKind             string
	Percent              int
	ErrorRate, Threshold float64
	// State is where each function stands when the deploy stopped with an operation open (interrupted, busy, blocked.other): From is
	// the live version before the deploy, To the new one and Percent the share of traffic the new one has (0: not moved, 100: moved
	// whole). Names are short. See stateLine.
	State []Function
	// Generation is the generation the command left the service at (reverted: the one it went back to; adopted: the one that records
	// what AWS holds). Actor and Given are who ran adopt or cancel (a hash or a role, never a name) and the reason they gave.
	Generation int64
	Actor      string
	Given      string
}

// FailedFunction is a function that failed with its short reason.
type FailedFunction struct{ Function, Reason string }

// maxListed is how many failed functions the why lists before "and N more".
const maxListed = 5

// multi tells the outcomes that name every function that failed (a rollback, a failed preflight) and the failure of more than one.
func (f Facts) multi(id ID) bool {
	if len(f.Also) == 0 || f.Function == "" {
		return false
	}
	switch id {
	case RolledBackHealthcheck, RolledBackErrors, RolledBackNoData, PreflightFailed:
		return true
	}
	return false
}

// failedList is "a (HTTP 500); b (too many errors); and 3 more", at most maxListed functions.
func (f Facts) failedList() string {
	all := append([]FailedFunction{{f.Function, f.Reason}}, f.Also...)
	var parts []string
	for i, x := range all {
		if i == maxListed {
			parts = append(parts, fmt.Sprintf("and %d more", len(all)-maxListed))
			break
		}
		if x.Reason != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", x.Function, x.Reason))
		} else {
			parts = append(parts, x.Function)
		}
	}
	return "Failed: " + strings.Join(parts, "; ") + "."
}

// multiTitleWhy is the title and the why of an outcome in which several functions failed.
func multiTitleWhy(id ID, f Facts) (title, why string) {
	n := len(f.Also)
	noun := "function"
	if n > 1 {
		noun = "functions"
	}
	who := fmt.Sprintf("%s and %d more %s", f.Function, n, noun)
	why = f.failedList()
	switch id {
	case RolledBackHealthcheck:
		title = who + " were rolled back: the new versions failed their healthcheck"
	case RolledBackErrors:
		title = who + " were rolled back: the new versions had too many errors"
	case RolledBackNoData:
		title = who + " were rolled back: the new versions could not be validated"
	default: // PreflightFailed
		title = who + " failed the healthcheck before receiving traffic"
		if f.Reason != "" {
			title += " (" + f.Reason + ")"
		}
		why += " Nothing changed for users; the live versions are unchanged."
	}
	return title, why
}

func (f Facts) subject() string {
	if f.Function != "" {
		return f.Function
	}
	if f.Service != "" {
		return f.Service
	}
	return "The service"
}

// movedState splits State into what a stopped deploy moved: the functions split between two versions and the ones moved whole.
func (f Facts) movedState() (split, whole []Function) {
	for _, s := range f.State {
		switch {
		case s.To == "" || s.Percent <= 0:
		case s.Percent >= 100:
			whole = append(whole, s)
		default:
			split = append(split, s)
		}
	}
	return split, whole
}

// stateLine says where each function that moved stands, or that nothing changed: the sentence of interrupted, and of busy and
// blocked.other when an alias is split. Empty when the state is unknown.
func (f Facts) stateLine() string {
	split, whole := f.movedState()
	var parts []string
	for _, s := range split {
		parts = append(parts, fmt.Sprintf("%s %d%% on v%s (new) \u00b7 %d%% on v%s (previous)", s.Name, s.Percent, s.To, 100-s.Percent, s.From))
	}
	for _, s := range whole {
		parts = append(parts, fmt.Sprintf("%s 100%% on v%s (new)", s.Name, s.To))
	}
	if len(parts) > 0 {
		lead := "Live traffic moved: "
		if len(split) > 0 {
			lead = "Live traffic is split: "
		}
		line := lead + strings.Join(parts, "; ") + "."
		if len(parts) < len(f.State) {
			line += " Other functions unchanged."
		}
		return line
	}
	var live []string
	same := true
	for _, s := range f.State {
		if s.From == "" {
			continue
		}
		same = same && s.From == f.State[0].From
		live = append(live, s.Name+" v"+s.From)
	}
	switch {
	case len(live) == 0:
		return ""
	case same:
		return "Nothing changed, still on v" + f.State[0].From + "."
	}
	// Several previous versions: a line per function is unreadable at 35 functions, and nothing moved, so say how many stand still.
	// Only the function the deploy stopped on is named.
	line := "Nothing changed: " + unchanged(len(live))
	for _, s := range f.State {
		if f.Function != "" && s.Name == f.Function && s.From != "" {
			line = "Nothing changed: " + unchanged(len(live)-1) + ", " + f.Function + " interrupted"
			break
		}
	}
	return line + "."
}

// unchanged is "35 functions unchanged", "1 function unchanged".
func unchanged(n int) string {
	if n == 1 {
		return "1 function unchanged"
	}
	return fmt.Sprintf("%d functions unchanged", n)
}

// stateAction is what to do with an open operation whose state is known: finish it or go back, and that deploys wait. Empty when the
// state is unknown (the callers then name the commands).
func (f Facts) stateAction() string {
	if f.stateLine() == "" {
		return ""
	}
	split, whole := f.movedState()
	if moved := append(split, whole...); len(moved) > 0 {
		return "Resume to finish the rollout, or roll back to " + versionsOf(moved, "the previous versions") + ". New deploys wait until then."
	}
	if f.Operation == "" {
		return "Nothing to recover: deploy again."
	}
	return "Resume to finish the deploy, or roll back to stay on " + versionsOf(f.State, "the live versions") + ". New deploys wait until then."
}

// versionsOf is "v411" when every function was on the same version before, else the fallback words.
func versionsOf(fns []Function, several string) string {
	for _, s := range fns {
		if s.From != fns[0].From {
			return several
		}
	}
	return "v" + fns[0].From
}

func (f Facts) status() string {
	return fmt.Sprintf("`draft-deploy status --service-name %s --stage %s`", orDots(f.Service), orDots(f.Stage))
}

// resume and rollback are the commands that close an operation an earlier run left open. Neither needs a takeover first: they
// take the reservation themselves once it has expired.
func (f Facts) resume() string {
	return fmt.Sprintf("`draft-deploy resume --service-name %s --stage %s`", orDots(f.Service), orDots(f.Stage))
}

func (f Facts) rollback() string {
	return fmt.Sprintf("`draft-deploy rollback --service-name %s --stage %s`", orDots(f.Service), orDots(f.Stage))
}

func orDots(s string) string {
	if s == "" {
		return "<service>"
	}
	return s
}

// strict is the stage that must not be re-deployed blindly: prod, and any stage that is not dev or feature.
func (f Facts) strict() bool { return f.Stage != "" && f.Stage != "dev" && f.Stage != "feature" }

type entry struct {
	severity Severity
	title    func(Facts) string
	why      func(Facts) string
	action   func(Facts) string
	runbook  string
}

func text(s string) func(Facts) string { return func(Facts) string { return s } }

func detailOr(def string) func(Facts) string {
	return func(f Facts) string {
		if f.Detail != "" {
			return f.Detail
		}
		return def
	}
}

const (
	fixAndPush = "Check the logs of the new version, fix the function and push again. The previous version is live."
	callPlat   = "Run the deploy again. If it fails again, call platform with the link to the trace."
)

var catalog = map[ID]entry{
	RolledBackHealthcheck: {SeverityError,
		func(f Facts) string { return f.subject() + " was rolled back: the new version failed its healthcheck" },
		detailOr("The healthcheck of the new version did not pass."), text(fixAndPush), "STRATEGIES.md"},
	RolledBackErrors: {SeverityError,
		func(f Facts) string { return f.subject() + " was rolled back: the new version had too many errors" },
		detailOr("The new version had errors above the policy."), text(fixAndPush), "STRATEGIES.md"},
	RolledBackNoData: {SeverityError,
		func(f Facts) string { return f.subject() + " was rolled back: the new version could not be validated" },
		func(f Facts) string {
			if f.Detail != "" {
				return "CloudWatch had no invocation data for the new version: " + f.Detail
			}
			return "CloudWatch had no invocation data for the new version, and its traffic cannot be approved blind."
		},
		func(f Facts) string {
			if f.strict() {
				return "Check the logs and metrics of the green version, then re-deploy or call platform."
			}
			return "Run the deploy again. If it repeats, check the logs and metrics of the new version."
		}, "STRATEGIES.md"},
	RolledBackOther: {SeverityError,
		func(f Facts) string { return f.subject() + " was rolled back" },
		detailOr("A step failed after traffic moved and the previous version was restored."),
		text("Open the trace to see which step failed, fix the cause and push again. The previous version is live."), "STRATEGIES.md"},
	RolledBackByCommand: {SeverityNotice,
		func(f Facts) string { return f.subject() + " rolled back" },
		func(f Facts) string {
			return withDetail("The operation was rolled back by a person with `rollback`. The previous version is live again.", f)
		},
		text("No action needed for the rollback. Before the next deploy, check why the interrupted deploy failed (Trace)."), "runbook-emergency.md"},
	RolledBackUnhealthy: {SeverityWarning,
		func(f Facts) string {
			return f.subject() + " was rolled back, but the previous version is not healthy"
		},
		func(f Facts) string {
			return withDetail("The aliases are back, and the healthcheck of the restored version failed.", f)
		},
		text("Open the logs of the restored version now. If it keeps failing, call platform."), "runbook-emergency.md"},
	Reverted: {SeverityNotice,
		func(f Facts) string {
			if f.Generation > 0 {
				return fmt.Sprintf("%s was reverted to generation %d", f.subject(), f.Generation)
			}
			return f.subject() + " was reverted to an earlier generation"
		},
		func(f Facts) string {
			return withDetail("A person moved the live aliases back to an earlier generation. Not reverted: IAM, triggers, HTTP API, concurrency, tags and data.", f)
		},
		text("Fix forward and deploy again. The Warnings list what the revert did not undo."), "runbook-emergency.md"},
	Adopted: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": the change made by hand was adopted" },
		func(f Facts) string {
			s := "A person changed AWS by hand and recorded it as the new baseline"
			if f.Generation > 0 {
				s += fmt.Sprintf(" (generation %d)", f.Generation)
			}
			return s + "." + f.givenNote()
		},
		text("Nothing. The next deploy starts from that baseline."), "runbook-emergency.md"},
	TookOver: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": the reservation was taken over" },
		text("The run that held the service ended, and this command took its reservation."),
		func(f Facts) string {
			return "Once the new reservation has expired (5 minutes), run " + f.resume() + " or " + f.rollback() + ". They take the reservation themselves, so a takeover is not needed first."
		}, "runbook-emergency.md"},
	Cancelled: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": the stuck deploy was cancelled" },
		func(f Facts) string {
			return "The operation never touched AWS (only PREFLIGHT) and was closed." + f.givenNote()
		},
		text("Nothing. Deploy again."), "runbook-emergency.md"},
	BlockedDrift: {SeverityError,
		func(f Facts) string { return f.subject() + " is blocked: AWS changed outside draft-deploy" },
		detailOr("A resource changed in AWS since the last good deploy."),
		func(f Facts) string {
			return "Run " + f.status() + " to see the change, then run `adopt` with a reason and deploy again (`deploy --adopt-drift --reason` adopts it in the same run only while the service is not blocked). Resume and rollback do not apply to a drift. Ask platform if you are unsure."
		}, "runbook-emergency.md"},
	BlockedRollbackFailed: {SeverityError,
		func(f Facts) string {
			return f.subject() + " is blocked: the deploy stopped midway and could not be restored"
		},
		detailOr("A step failed and the previous state could not be confirmed."),
		func(f Facts) string {
			return "Call platform now, with the link to the trace. Run " + f.status() + " to see the command that continues."
		}, "runbook-emergency.md"},
	BlockedOther: {SeverityError,
		func(f Facts) string { return f.subject() + " is blocked" },
		detailOr("An operation left the service blocked and it needs a person."),
		func(f Facts) string {
			if split, _ := f.movedState(); len(split) > 0 {
				return f.stateAction()
			}
			return "Run " + f.status() + " to see why. If an operation is open, finish it with " + f.resume() + " or go back with " + f.rollback() + "."
		}, "runbook-emergency.md"},
	StalePackage: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed: another deploy closed first" },
		func(f Facts) string {
			return fmt.Sprintf("This package was prepared against generation %d and the service is at generation %d. Nothing changed in AWS.", f.Base, f.Current)
		},
		text("Deploy the latest commit: push again or start a new deploy run. Re-running this run does not refresh the package."), "CONTRACTS.md"},
	Superseded: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": a newer commit is already live" },
		func(f Facts) string {
			return fmt.Sprintf("A newer commit (%s) is already live; this deploy would have replaced it with an older one. Nothing changed in AWS.", short(f.LiveSHA))
		},
		text("To deploy this older commit on purpose, start a manual redeploy with an explicit version (it passes --allow-older)."), "CONTRACTS.md"},
	Busy: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed: another deploy is running" },
		func(f Facts) string { return busyWhy(f) + waitedNote(f) },
		func(f Facts) string {
			return "Wait for that run to finish and deploy again. If it is dead, its lease ends but the operation stays open: run " + f.status() + ", then finish it with " + f.resume() + " or go back with " + f.rollback() + "."
		}, "runbook-emergency.md"},
	BusyWaiting: {SeverityNotice,
		func(f Facts) string { return f.subject() + " is waiting for another deploy" },
		waitingWhy,
		func(f Facts) string {
			if f.WaitCap > 0 {
				return fmt.Sprintf("Nothing to do: this deploy continues when the service is free (it waits up to %s).", f.WaitCap)
			}
			return "Nothing to do: this deploy continues when the service is free."
		}, "runbook-emergency.md"},
	Interrupted: {SeverityWarning,
		func(f Facts) string { return f.subject() + ": the deploy was interrupted" },
		detailOr("The run was canceled or lost its lease while an operation was open."),
		func(f Facts) string {
			if a := f.stateAction(); a != "" {
				return a
			}
			return "Run " + f.status() + ". If the operation is open, finish it with " + f.resume() + " or go back with " + f.rollback() + ". Deploying again is refused while it is open."
		}, "runbook-emergency.md"},
	Resumed: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": the interrupted deploy was resumed" },
		detailOr("An operation left open by an earlier run was finished by this one."),
		text(""), "runbook-emergency.md"},
	AWSError: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed: AWS returned an error" },
		detailOr("An AWS call failed."), text(callPlat), "runbook-emergency.md"},
	AWSThrottled: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed: AWS throttled the deploy" },
		detailOr("AWS rejected calls because of rate limits."),
		text("Run the deploy again in a few minutes. There is nothing to fix in the code."), "RATE-LIMIT.md"},
	PreflightFailed: {SeverityError,
		func(f Facts) string {
			if f.Version != "" { // the healthcheck of the new version before it got traffic
				title := fmt.Sprintf("%s v%s failed its healthcheck before receiving traffic", f.subject(), f.Version)
				if f.Detail != "" {
					title += " (" + f.Detail + ")"
				}
				return title
			}
			return f.subject() + " was not deployed: the new version failed the preflight check"
		},
		func(f Facts) string {
			if f.Version == "" {
				return detailOr("The new version failed its healthcheck before receiving any traffic.")(f)
			}
			if f.LiveVersion != "" {
				return "Nothing changed for users; the live version is still v" + f.LiveVersion + "."
			}
			return "Nothing changed for users; the live version is unchanged."
		},
		func(f Facts) string {
			if f.Version == "" {
				return "Check the logs of the new version, fix the function and push again. No traffic moved."
			}
			return "Fix the healthcheck or the code and push again."
		}, "STRATEGIES.md"},
	ConfigError: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed: the configuration is invalid" },
		detailOr("The service configuration or the rollout settings are not valid."),
		text("Fix the configuration named above (service.pkl or the rollout settings) and push again."), "STRATEGIES.md"},
	Succeeded: {SeverityNotice,
		func(f Facts) string { return f.subject() + " was deployed" },
		text("Every function is on the new version."), text(""), "CONTRACTS.md"},
	NoOp: {SeverityNotice,
		func(f Facts) string { return f.subject() + ": nothing to deploy" },
		text("This package is already what runs in AWS."), text(""), "CONTRACTS.md"},
	Failed: {SeverityError,
		func(f Facts) string { return f.subject() + " was not deployed" },
		detailOr("The deploy stopped before it changed any traffic."),
		text("Open the trace to see why. If the cause is not in your change, call platform."), "runbook-emergency.md"},
}

// withDetail appends the line a command adds (the functions it restored, the ones that failed their healthcheck) to a fixed why.
func withDetail(why string, f Facts) string {
	if f.Detail == "" {
		return why
	}
	return why + " " + f.Detail
}

// givenNote is who ran the command and the reason they gave, when known.
func (f Facts) givenNote() string {
	switch {
	case f.Given != "" && f.Actor != "":
		return fmt.Sprintf(" Reason: %s (by %s)", f.Given, f.Actor)
	case f.Given != "":
		return " Reason: " + f.Given
	}
	return ""
}

// interruptedWhy names the operation that was left open, the commit it deployed and the run that stopped, and says how to
// finish it. The deploy does not resume it on its own.
func interruptedWhy(f Facts) string {
	s := fmt.Sprintf("Operation %s was interrupted and nobody is running it", f.HolderOp)
	if f.HolderCommit != "" {
		s += fmt.Sprintf(" (it was deploying commit %s", f.HolderCommit)
		if f.HolderRun != "" {
			s += fmt.Sprintf(", run %s", runRef(f))
		}
		s += ")"
	} else if f.HolderRun != "" {
		s += fmt.Sprintf(" (run %s)", runRef(f))
	}
	return s + ". Run resume with recover_service.yml (action resume, this service and stage) to finish it."
}

func busyWhy(f Facts) string {
	if f.Interrupted {
		return interruptedWhy(f)
	}
	s := "Another deploy holds the service"
	switch {
	case f.HolderOp != "" && f.HolderRun != "":
		s += fmt.Sprintf(" (operation %s in run %s)", f.HolderOp, runRef(f))
	case f.HolderOp != "":
		s += fmt.Sprintf(" (operation %s)", f.HolderOp)
	}
	switch {
	case f.LeaseExpired && !f.LeaseExpiresAt.IsZero():
		s += fmt.Sprintf(": its lease ended at %s but the operation is still open, so nobody seems to be running it", f.LeaseExpiresAt.UTC().Format("15:04:05Z"))
	case !f.LeaseExpiresAt.IsZero():
		s += ", with the lease ending at " + f.LeaseExpiresAt.UTC().Format("15:04:05Z")
	}
	return s + "."
}

func runRef(f Facts) string {
	if f.HolderRunURL != "" {
		return f.HolderRunURL
	}
	return f.HolderRun
}

// waitingWhy is the text of the annotation while --wait-busy waits.
func waitingWhy(f Facts) string {
	s := "Waiting for operation " + orDots2(f.HolderOp) + " in run " + orDots2(runRef(f))
	if !f.LeaseExpiresAt.IsZero() {
		s += ", lease expires at " + f.LeaseExpiresAt.UTC().Format("15:04:05Z")
	}
	return s + "."
}

func orDots2(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

func waitedNote(f Facts) string {
	if f.Waited <= 0 {
		return ""
	}
	return fmt.Sprintf(" This deploy waited %s for it.", f.Waited.Round(time.Second))
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// IDs lists every outcome of the catalog.
func IDs() []ID {
	out := make([]ID, 0, len(catalog))
	for id := range catalog {
		out = append(out, id)
	}
	return out
}

// Results of a function (functions[].result) that only a recovery command has: the alias was put back on the version it had before
// the deploy (rollback keeps ROLLED_BACK), moved to the version of an earlier generation (revert) or recorded as it is (adopt).
const (
	ResultReverted = "REVERTED"
	ResultAdopted  = "ADOPTED"
)

// Results of a function (functions[].result) that only a deploy stopped midway can have, besides SUCCEEDED, ROLLED_BACK, BLOCKED and
// NOT_DEPLOYED: the alias is split between the previous and the new version (0 < percent < 100), or whole on the new version
// without the deploy having finished (percent 100).
const (
	ResultSplit = "SPLIT"
	ResultMoved = "MOVED"
)

// Function is one row of the per-function table.
type Function struct {
	Name   string `json:"name"`
	Class  string `json:"class,omitempty"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
	Result string `json:"result,omitempty"`
	// Percent is the share of live traffic that To has while the deploy is stopped midway (interrupted, busy, blocked.other only).
	Percent int `json:"percent,omitempty"`
}

// Links of an outcome. Empty ones are omitted.
type Links struct {
	Run     string `json:"run,omitempty"`
	Trace   string `json:"trace,omitempty"`
	Logs    string `json:"logs,omitempty"`
	Runbook string `json:"runbook,omitempty"`
}

// Outcome is outcome.json.
type Outcome struct {
	SchemaVersion int        `json:"schemaVersion"`
	ID            ID         `json:"id"`
	Severity      Severity   `json:"severity"`
	Title         string     `json:"title"`
	Why           string     `json:"why"`
	Action        string     `json:"action"`
	Service       string     `json:"service,omitempty"`
	Stage         string     `json:"stage,omitempty"`
	Function      string     `json:"function,omitempty"`
	Operation     string     `json:"operation,omitempty"`
	ExitCode      int        `json:"exitCode"`
	Functions     []Function `json:"functions,omitempty"`
	// Warnings are the things that did not stop the deploy; always present, possibly empty.
	Warnings []string `json:"warnings"`
	Links    Links    `json:"links"`
	// Impact answers "were users affected?" in one line and ImpactKind says which answer it is (none, rolled_back, paused,
	// interrupted, live), so a renderer picks the icon. What is the one line of what failed, with **bold** for the function and
	// the number that decided. DurationSeconds is how long the deploy ran (0: unknown). All additive and omitted when empty.
	Impact          string `json:"impact,omitempty"`
	ImpactKind      string `json:"impactKind,omitempty"`
	What            string `json:"what,omitempty"`
	DurationSeconds int    `json:"durationSeconds,omitempty"`
	// PreviousCommit, PreviousVersion, RollbackStartedAt and RollbackFinishedAt are written only by a deploy that rolled itself
	// back (rolled_back.*), and each only when known: the full 40 character commit SHA of the code the functions went back to and
	// its release version, and when the first alias went back and the last one finished (Unix seconds UTC). Additive.
	PreviousCommit     string `json:"previousCommit,omitempty"`
	PreviousVersion    string `json:"previousVersion,omitempty"`
	RollbackStartedAt  int64  `json:"rollbackStartedAt,omitempty"`
	RollbackFinishedAt int64  `json:"rollbackFinishedAt,omitempty"`
}

// Env is where the links point to.
type Env struct {
	// RunURL is the CI run (GITHUB_SERVER_URL/GITHUB_REPOSITORY/actions/runs/GITHUB_RUN_ID).
	RunURL string
	// TraceID is the trace of the operation; empty when tracing is off. It is not linked: the spans go to CI Visibility.
	TraceID string
	// RunID and Attempt are the GitHub run of this process; the trace link is the pipeline execution of that run, so without
	// a run (a laptop) there is no trace link.
	RunID, Attempt string
	// DDSite is the Datadog site (default datadoghq.com).
	DDSite string
	// Version is the release version of the deploy (the Datadog `version` tag), for the logs link.
	Version string
	// Duration is how long the deploy ran (zero: unknown).
	Duration time.Duration
	// RunbookBase, when set, is the URL the runbook files of the catalog hang from. Empty (the default): the Runbook link is the
	// section of the published docs page that explains the outcome (DocsBase + resultsPage + "#" + the anchor of the outcome).
	RunbookBase string
	// DocsBase is the published docs site (default DefaultDocsBase).
	DocsBase string
}

// DefaultDocsBase is the root of the published developer docs. It is the only place the host appears.
const DefaultDocsBase = "https://draftea.mintlify.io"

// resultsPage is the page of the docs that has one heading per outcome.
const resultsPage = "/platform-engineering/services/draft-deploy/read-a-result"

// anchors maps each outcome id to the anchor of its heading in the results page. They are the ids the docs site generates from
// the headings (a heading titled like the message, without the service name), checked in the rendered page. A heading that is
// renamed in the docs must be renamed here: TestEveryOutcomeHasAnAnchor keeps the map complete.
var anchors = map[ID]string{
	Succeeded:             "deployed",
	NoOp:                  "nothing-to-deploy",
	RolledBackHealthcheck: "rolled-back-the-new-version-failed-its-healthcheck",
	RolledBackErrors:      "rolled-back-the-new-version-had-too-many-errors",
	RolledBackNoData:      "rolled-back-the-new-version-could-not-be-validated",
	RolledBackOther:       "rolled-back",
	PreflightFailed:       "not-deployed-the-new-version-failed-the-preflight-check",
	BlockedDrift:          "blocked-aws-changed-outside-draft-deploy",
	BlockedRollbackFailed: "blocked-the-deploy-stopped-midway-and-could-not-be-restored",
	BlockedOther:          "blocked",
	Interrupted:           "the-deploy-was-interrupted",
	Resumed:               "the-interrupted-deploy-was-resumed",
	Busy:                  "not-deployed-another-deploy-is-running",
	BusyWaiting:           "waiting-for-another-deploy",
	Superseded:            "a-newer-commit-is-already-live",
	StalePackage:          "not-deployed-another-deploy-closed-first",
	ConfigError:           "not-deployed-the-configuration-is-invalid",
	AWSError:              "not-deployed-aws-returned-an-error",
	AWSThrottled:          "not-deployed-aws-throttled-the-deploy",
	Failed:                "not-deployed",
	RolledBackByCommand:   "rolled-back-by-a-person",
	RolledBackUnhealthy:   "rolled-back-but-the-previous-version-is-not-healthy",
	Reverted:              "reverted-to-generation-n",
	Adopted:               "the-change-made-by-hand-was-adopted",
	TookOver:              "the-reservation-was-taken-over",
	Cancelled:             "the-stuck-deploy-was-cancelled",
}

// Build renders the outcome id with facts into the document backend-ci reads.
func Build(id ID, f Facts, exit int, warnings []string, fns []Function, env Env) Outcome {
	e, ok := catalog[id]
	if !ok {
		id, e = Failed, catalog[Failed]
	}
	if warnings == nil {
		warnings = []string{}
	}
	title, why := e.title(f), e.why(f)
	if f.multi(id) {
		title, why = multiTitleWhy(id, f)
	}
	o := Outcome{
		SchemaVersion: SchemaVersion, ID: id, Severity: e.severity,
		Title: title, Why: why, Action: e.action(f),
		Service: f.Service, Stage: f.Stage, Function: f.Function, Operation: f.Operation,
		ExitCode: exit, Functions: fns, Warnings: warnings,
	}
	site := env.DDSite
	if site == "" {
		site = "datadoghq.com"
	}
	o.Impact, o.ImpactKind = impactOf(id, f)
	o.What = whatOf(id, f, title)
	o.DurationSeconds = int(env.Duration.Round(time.Second) / time.Second)
	o.Links.Run = env.RunURL
	if env.RunID != "" {
		attempt := env.Attempt
		if attempt == "" {
			attempt = "1"
		}
		o.Links.Trace = "https://app." + site + "/ci/pipeline-executions?query=@ci.pipeline.id:" + env.RunID + "-" + attempt
	}
	if f.Service != "" && f.Stage != "" {
		q := fmt.Sprintf("service:%s env:%s", f.Service, f.Stage)
		if env.Version != "" {
			q += " version:" + env.Version
		}
		o.Links.Logs = "https://app." + site + "/logs?query=" + url.QueryEscape(q)
	}
	if env.RunbookBase != "" {
		o.Links.Runbook = strings.TrimRight(env.RunbookBase, "/") + "/" + e.runbook
		return o
	}
	docs := env.DocsBase
	if docs == "" {
		docs = DefaultDocsBase
	}
	o.Links.Runbook = strings.TrimRight(docs, "/") + resultsPage + "#" + anchors[id]
	return o
}

// impactOf is the answer to "were users affected?" and its kind. Only the outcomes that end without changing anything for users
// say so; a deploy that stopped midway (interrupted) does not know.
func impactOf(id ID, f Facts) (text, kind string) {
	live := func(suffix string) string {
		if f.LiveVersion == "" {
			return ""
		}
		return " \u00b7 v" + f.LiveVersion + suffix
	}
	// A split alias is what users get right now: busy and blocked.other say it with the same sentence as interrupted.
	if split, _ := f.movedState(); len(split) > 0 && (id == Busy || id == BlockedOther) {
		return f.stateLine(), "live"
	}
	switch id {
	case RolledBackHealthcheck, RolledBackErrors, RolledBackNoData, RolledBackOther:
		return "Rolled back automatically" + live(" is live again"), "rolled_back"
	case BlockedDrift, BlockedRollbackFailed, BlockedOther:
		return "New deploys are paused until someone recovers it", "paused"
	case RolledBackByCommand:
		return "Previous version is live", "rolled_back"
	case RolledBackUnhealthy:
		return "Rolled back, but the restored version failed its healthcheck", "rolled_back"
	case Reverted:
		if f.Generation > 0 {
			return fmt.Sprintf("Reverted to generation %d by a person", f.Generation), "rolled_back"
		}
		return "Reverted by a person", "rolled_back"
	case Adopted, Cancelled:
		return "No users affected", "none"
	case TookOver:
		return "New deploys are paused until someone recovers it", "paused"
	case Interrupted:
		if line := f.stateLine(); line != "" {
			return line, "interrupted"
		}
		return "The deploy stopped before it finished; check its state", "interrupted"
	case PreflightFailed:
		return "No users affected" + live(" is still live"), "none"
	case StalePackage, Busy, AWSError, AWSThrottled, ConfigError, Failed:
		return "No users affected", "none"
	}
	return "", ""
}

// whatOf is the line of what failed: the function and the number that decided in **bold**, or the title when there is no more to say.
func whatOf(id ID, f Facts, title string) string {
	if id == RolledBackByCommand {
		if f.Operation == "" {
			return "The previous version is back"
		}
		return "Operation " + f.Operation + " put the previous version back"
	}
	if id == BlockedDrift && f.Detail != "" {
		// "2 field(s) changed outside draft-deploy: launchgame alias.routing 1331=1 → 1332=1; ..." with the count in bold.
		if head, rest, ok := strings.Cut(f.Detail, ": "); ok {
			return "**" + head + ":** " + rest
		}
		return f.Detail
	}
	if f.Function == "" {
		return title
	}
	fn := "**" + f.Function + "**"
	if f.Version != "" {
		fn += " v" + f.Version
	}
	more := ""
	if n := len(f.Also); n > 0 && f.multi(id) {
		more = fmt.Sprintf(" and %d more", n)
	}
	at := ""
	if f.Percent > 0 {
		at = fmt.Sprintf(" at %d%% traffic", f.Percent)
	}
	switch id {
	case PreflightFailed, RolledBackHealthcheck:
		if f.Version == "" {
			return title
		}
		if strings.HasPrefix(f.Detail, "HTTP ") || strings.HasPrefix(f.Reason, "HTTP ") {
			code := f.Detail
			if id == RolledBackHealthcheck {
				code = f.Reason
			}
			return fn + more + " returned **" + code + "** to its healthcheck" + at
		}
		why := f.Detail
		if id == RolledBackHealthcheck {
			why = f.Reason
		}
		if why == "" {
			return fn + more + " failed its healthcheck" + at
		}
		return fn + more + " failed its healthcheck: **" + why + "**" + at
	case RolledBackErrors:
		if f.Threshold > 0 {
			return fmt.Sprintf("%s%s had **errors %.1f%% > %.2f%%**%s", fn, more, f.ErrorRate*100, f.Threshold*100, at)
		}
		return fn + more + " had **too many errors**" + at
	case RolledBackNoData:
		if f.Hold > 0 && f.HoldKind != "" {
			return fmt.Sprintf("%s%s had **no data after a %d s %s**", fn, more, int(f.Hold.Seconds()), f.HoldKind)
		}
		return fn + more + " had **no invocation data**" + at
	}
	return title
}

// Of returns the catalog text of an outcome without a document (the span attributes use it).
func Of(id ID, f Facts) (title, why, action string) {
	e, ok := catalog[id]
	if !ok {
		e = catalog[Failed]
	}
	if f.multi(id) {
		title, why = multiTitleWhy(id, f)
		return title, why, e.action(f)
	}
	return e.title(f), e.why(f), e.action(f)
}

// Write writes the outcome to path atomically with mode 0600. An empty path writes nothing.
func Write(path string, o Outcome) error {
	if path == "" {
		return nil
	}
	b, err := json.MarshalIndent(o, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".deploy-outcome-*")
	if err != nil {
		return fmt.Errorf("outcome file: %w", err)
	}
	name := tmp.Name()
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Close()
	} else {
		_ = tmp.Close()
	}
	if err == nil {
		err = os.Chmod(name, 0o600)
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("outcome file: %w", err)
	}
	return nil
}

// EscapeData escapes the message of a GitHub workflow command (`::notice ...::message`).
func EscapeData(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A").Replace(s)
}

// EscapeProperty escapes a property (the title) of a GitHub workflow command.
func EscapeProperty(s string) string {
	return strings.NewReplacer("%", "%25", "\r", "%0D", "\n", "%0A", ":", "%3A", ",", "%2C").Replace(s)
}
