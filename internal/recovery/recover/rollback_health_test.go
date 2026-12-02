package recover

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// rbLog records, in order, what the rollback does to AWS (moves and invocations) and the time
// of each on the virtual clock.
type rbLog struct {
	mu     sync.Mutex
	events []string
	times  []time.Time
	clk    *rbClock
}

func (l *rbLog) add(e string) {
	l.mu.Lock()
	l.events = append(l.events, e)
	l.times = append(l.times, l.clk.Now())
	l.mu.Unlock()
}

type rbLogLambda struct {
	*fakes.Lambda
	log *rbLog
}

func (h *rbLogLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	h.log.add("move:" + aws.ToString(in.FunctionName))
	return h.Lambda.UpdateAlias(ctx, in, o...)
}

type rbLogInvoker struct {
	*fakes.Lambda
	log *rbLog
}

func (h *rbLogInvoker) Invoke(ctx context.Context, in *lambda.InvokeInput, o ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	h.log.add("invoke:" + aws.ToString(in.FunctionName))
	return h.Lambda.Invoke(ctx, in, o...)
}

// noSleepClock fails the test if anything waits.
type noSleepClock struct {
	*rbClock
	t *testing.T
}

func (c *noSleepClock) Sleep(ctx context.Context, d time.Duration) error {
	c.t.Errorf("rollback slept %s: nothing may wait", d)
	return c.rbClock.Sleep(ctx, d)
}

func healthOn(names ...string) map[string]alias.Health {
	m := map[string]alias.Health{}
	for _, n := range names {
		m[rbName(n)] = alias.Health{Enabled: true}
	}
	return m
}

func (f *rbFx) withLog(d *RollbackDeps) *rbLog {
	log := &rbLog{clk: f.clk}
	d.Clients.Lambda = &rbLogLambda{Lambda: f.lam, log: log}
	d.Clients.Invoker = &rbLogInvoker{Lambda: f.lam, log: log}
	return log
}

func TestRollbackHealthcheckIsInformativeAndComesAfterItsOwnAlias(t *testing.T) {
	f := blockedDeploy(t)
	d := f.deps()
	log := f.withLog(&d)
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a", "b")
	res, err := Rollback(t.Context(), d, in)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	// Restores run in the pool and each worker validates its own function: the order across functions is free,
	// but a function is invoked only after its own alias is back.
	got := slices.Clone(log.events)
	slices.Sort(got)
	if want := []string{"invoke:svc-dev-a", "invoke:svc-dev-b", "move:svc-dev-a", "move:svc-dev-b"}; !slices.Equal(got, want) {
		t.Fatalf("events = %v, want %v", log.events, want)
	}
	for _, n := range []string{"svc-dev-a", "svc-dev-b"} {
		if slices.Index(log.events, "move:"+n) > slices.Index(log.events, "invoke:"+n) {
			t.Fatalf("%s was invoked before its alias came back: %v", n, log.events)
		}
	}
	if len(res.Unhealthy) != 0 || containsAny(res.Warnings, "healthcheck") {
		t.Fatalf("result = %+v", res)
	}
}

func TestRollbackHealthcheckFailureClosesRolledBackNamesTheFunctionAndMovesNothing(t *testing.T) {
	f := blockedDeploy(t)
	// The previous version of b is broken: it answers with a function error.
	f.lam.SetInvokeHandler(rbName("b"), "1", func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"` + rbSecret + `"}`)}, nil
	})
	d := f.deps()
	log := f.withLog(&d)
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a", "b")
	res, err := Rollback(t.Context(), d, in)
	var ue *UnhealthyError
	if !errors.Is(err, ErrRollbackUnhealthy) || !errors.As(err, &ue) {
		t.Fatalf("err = %v, want ErrRollbackUnhealthy", err)
	}
	f.requireClosed(t, res) // ROLLED_BACK, generation 2, lease released
	if len(res.Unhealthy) != 1 || !strings.HasPrefix(res.Unhealthy[0], rbName("b")+": function error Unhandled") {
		t.Fatalf("Unhealthy = %v, want exactly b", res.Unhealthy)
	}
	if strings.Contains(err.Error(), rbSecret) || strings.Contains(strings.Join(res.Unhealthy, ""), rbSecret) {
		t.Fatal("the body of the answer leaked into the report")
	}
	moves := 0
	for _, e := range log.events {
		if strings.HasPrefix(e, "move:") {
			moves++
		}
	}
	if moves != 2 || f.aliasVersion("a") != "1" || f.aliasVersion("b") != "1" {
		t.Fatalf("moves = %d, aliases %s/%s: an unhealthy function must not make rollback touch an alias again", moves, f.aliasVersion("a"), f.aliasVersion("b"))
	}
}

func TestRollbackSkipHealthcheckInvokesNothing(t *testing.T) {
	f := blockedDeploy(t)
	d := f.deps()
	log := f.withLog(&d)
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a", "b")
	in.SkipHealthcheck = true
	res, err := Rollback(t.Context(), d, in)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, e := range log.events {
		if strings.HasPrefix(e, "invoke:") {
			t.Fatalf("--skip-healthcheck invoked %s", e)
		}
	}
	if !containsAny(res.Warnings, "healthcheck was skipped") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestRollbackFunctionWithoutAHealthcheckIsRestoredAndReported(t *testing.T) {
	f := blockedDeploy(t)
	d := f.deps()
	log := f.withLog(&d)
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a") // b has none
	res, err := Rollback(t.Context(), d, in)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if !containsAny(res.Warnings, "no healthcheck is configured for "+rbName("b")) || containsAny(res.Warnings, "for "+rbName("a")) {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	if !slices.Contains(log.events, "invoke:"+rbName("a")) || slices.Contains(log.events, "invoke:"+rbName("b")) {
		t.Fatalf("events = %v", log.events)
	}
	if f.aliasVersion("b") != "1" {
		t.Fatal("b must be restored all the same")
	}
}

// NOTHING waits before the aliases move: no Sleep at all, and no time passes between the
// decision (the first read of the first move) and the last move.
func TestRollbackMovesTheAliasesImmediately(t *testing.T) {
	f := blockedDeploy(t)
	d := f.deps()
	d.Clock = &noSleepClock{rbClock: f.clk, t: t}
	log := f.withLog(&d)
	in := f.input("exec-2")
	in.FunctionHealth = healthOn("a", "b")
	res, err := Rollback(t.Context(), d, in)
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if len(log.times) != 4 || !log.times[0].Equal(log.times[1]) {
		t.Fatalf("times = %v: the second move came after a wait", log.times)
	}
	// And no CloudWatch window: the rollback has no metrics reader to call.
	_ = model.StepUpdateAlias
}
