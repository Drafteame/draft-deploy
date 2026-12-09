package run

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// The real-SIGINT test runs in a SUBPROCESS: the test binary re-executes itself (the standard Go pattern), so the signal never
// reaches the process that runs the other tests, and it is only sent after the child says that signal.NotifyContext is registered and
// the rollout is in the hold. The child builds its context exactly like main.go does; the cause of that context is
// "interrupt signal received", not context.Canceled, which a plain cancel() in a test does not model.
const (
	sigintChildEnv     = "DD_TEST_SIGINT_CHILD"
	sigintFunctionsEnv = "DD_TEST_SIGINT_FUNCTIONS"
	sigintReady        = "DD-SIGINT-READY"
	sigintResult       = "DD-SIGINT-RESULT "
)

// sigintObserved is what the child tells the parent about the run it left.
type sigintObserved struct {
	Err          string   `json:"err"`
	Result       string   `json:"result"`
	ExitCode     int      `json:"exitCode"`
	Outcome      string   `json:"outcome"`
	LeaseOwner   string   `json:"leaseOwner"`
	Availability string   `json:"availability"`
	OpStatus     string   `json:"opStatus"`
	OpDirection  string   `json:"opDirection"`
	NewPercent   int      `json:"newPercent"`
	SpanError    bool     `json:"spanError"`
	SpanOutcome  string   `json:"spanOutcome"`
	Cause        string   `json:"cause"`
	OpenSteps    int      `json:"openSteps"`
	ErrorSpans   []string `json:"errorSpans"`
}

// TestSIGINTChild is the child of TestRealSIGINTInTheHoldIsACleanCut: it does nothing unless the parent started it.
func TestSIGINTChild(t *testing.T) {
	if os.Getenv(sigintChildEnv) != "1" {
		t.Skip("child of TestRealSIGINTInTheHoldIsACleanCut")
	}
	n, err := strconv.Atoi(os.Getenv(sigintFunctionsEnv))
	if err != nil {
		t.Fatal(err)
	}
	e, in, _, d := pollService(t, n, "dev", healthy(30*time.Second))
	rec, rctx := telemetrytest.NewRecorder(t)
	ctx, stop := signal.NotifyContext(rctx, os.Interrupt, syscall.SIGTERM) // as main.go
	defer stop()
	sleep := d.Sleep
	ready := false
	d.Sleep = func(c context.Context, dur time.Duration) error {
		if !ready { // the first sleep of the run is the hold of the 10 percent stage
			ready = true
			fmt.Println(sigintReady)
			select {
			case <-c.Done():
			case <-time.After(30 * time.Second):
			}
		}
		return sleep(c, dur)
	}
	rep, derr := Deploy(ctx, d, in)
	obs := sigintObserved{Result: rep.Result, ExitCode: rep.ExitCode, Cause: fmt.Sprint(context.Cause(ctx))}
	if derr != nil {
		obs.Err = derr.Error()
	}
	id, _ := ClassifyOutcome(derr, rep, "svc", "dev")
	obs.Outcome = string(id)
	st, gerr := e.store.GetState(t.Context(), rPK)
	if gerr != nil {
		t.Fatal(gerr)
	}
	op, _ := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	obs.LeaseOwner, obs.Availability, obs.OpStatus, obs.OpDirection = st.LeaseOwner, string(st.Availability), string(op.Status), string(op.Direction)
	obs.NewPercent = e.newVersionPercent(t)
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Status != model.StepConfirmed && r.Kind != model.StepValidateStage && r.Kind != model.StepValidateService {
			obs.OpenSteps++
		}
	}
	span := rec.One(t, telemetry.SpanRun)
	obs.SpanError = span.StatusCode == codes.Error
	obs.SpanOutcome = span.String("deploy.outcome")
	for _, sp := range rec.Spans() {
		if sp.StatusCode == codes.Error {
			obs.ErrorSpans = append(obs.ErrorSpans, sp.Name)
		}
	}
	b, _ := json.Marshal(obs)
	fmt.Println(sigintResult + string(b))
}

// A real SIGINT delivered to a child process that runs the rollout and holds ends clean: the alias stays at 10 percent, the operation
// RUNNING forward, the reservation released, the outcome interrupted and the deploy span without error. Not parallel: it signals a pid.
func TestRealSIGINTInTheHoldIsACleanCut(t *testing.T) {
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d functions", n), func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestSIGINTChild$", "-test.count=1")
			cmd.Env = append(os.Environ(), sigintChildEnv+"=1", sigintFunctionsEnv+"="+strconv.Itoa(n))
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			lines := make(chan string)
			go func() {
				sc := bufio.NewScanner(stdout)
				for sc.Scan() {
					lines <- sc.Text()
				}
				close(lines)
			}()
			var obs *sigintObserved
			var out []string
			deadline := time.After(60 * time.Second)
			signaled := false
		loop:
			for {
				select {
				case line, ok := <-lines:
					if !ok {
						break loop
					}
					out = append(out, line)
					switch {
					case line == sigintReady && !signaled:
						signaled = true
						if err := cmd.Process.Signal(os.Interrupt); err != nil {
							t.Fatal(err)
						}
					case strings.HasPrefix(line, sigintResult):
						obs = &sigintObserved{}
						if err := json.Unmarshal([]byte(strings.TrimPrefix(line, sigintResult)), obs); err != nil {
							t.Fatal(err)
						}
					}
				case <-deadline:
					_ = cmd.Process.Kill()
					t.Fatalf("the child did not finish: %v\n%s", out, stderr.String())
				}
			}
			if err := cmd.Wait(); err != nil {
				t.Fatalf("child: %v\n%v\n%s", err, out, stderr.String())
			}
			if !signaled || obs == nil {
				t.Fatalf("child output has no ready marker or result: %v\n%s", out, stderr.String())
			}
			if obs.Cause == "context canceled" {
				t.Fatalf("the cause of the signal context is %q: the child does not model main.go", obs.Cause)
			}
			if obs.Outcome != "interrupted" || obs.Result != "IN_PROGRESS" || obs.LeaseOwner != "" || obs.Availability != "BUSY" ||
				obs.OpStatus != "RUNNING" || obs.OpDirection != "FORWARD" || obs.NewPercent != 10 || obs.OpenSteps != 0 {
				t.Fatalf("not a clean cut: %+v", *obs)
			}
			if len(obs.ErrorSpans) > 0 {
				t.Fatalf("spans with error status after a clean interrupt: %v", obs.ErrorSpans)
			}
			if obs.SpanError || obs.SpanOutcome != "interrupted" {
				t.Fatalf("deploy span: error %v, outcome %q, want no error and interrupted: %+v", obs.SpanError, obs.SpanOutcome, *obs)
			}
		})
	}
}

// A lease that cannot be renewed also cancels the work context, but its cause is ours: that is not an interruption, the operation
// blocks and the reservation is kept.
func TestCancelBecauseTheLeaseCannotBeRenewedIsNotAnInterruption(t *testing.T) {
	e, in, _, d := pollService(t, 1, "dev", healthy(30*time.Second))
	ctx, cancel := context.WithCancelCause(t.Context())
	sleep := d.Sleep
	d.Sleep = func(c context.Context, dur time.Duration) error {
		cancel(ErrRenewalFailed)
		return sleep(c, dur)
	}
	_, err := Deploy(ctx, d, in)
	st, _ := e.store.GetState(t.Context(), rPK)
	if st.LeaseOwner == "" || st.Availability == "BUSY" {
		t.Fatalf("state = %+v, want the reservation kept (err %v)", st, err)
	}
}
