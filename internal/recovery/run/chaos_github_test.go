package run

// T1a (DEV-849), chaos annex "1. GitHub Actions", rows CH-01.1 to CH-01.6, driven
// through the whole deploy (Run / Execute / Resume / Deploy) on the fakes of the
// testkit. The command level of CH-01.5 (Takeover against a GitHub that does not
// answer) is in internal/recovery/recover/chaos_github_test.go.
//
// A process that dies is a panic that nothing but the test recovers: nothing after
// it runs (no block is written, no restore is tried), exactly as for a runner that
// is killed. A runner that freezes is a Lambda call that is held at a gate until
// the test releases it. Nothing sleeps: time moves with the virtual clock and the
// processes meet at gates, never at timers.
//
// Every test compares with a control: the same service and package deployed by ONE
// process that is never cut. A recovered deploy must leave the same Lambda
// mutations, the same rows and the same baseline objects as the control.

import (
	"context"
	"fmt"
	"maps"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// cghWait is the watchdog of every rendezvous: a bug fails the test instead of hanging it.
const cghWait = 20 * time.Second

// cghRepo is the repository of the runs of these tests.
const cghRepo = "Drafteame/api"

// cghKilled is the value of the panic that kills the process.
type cghKilled struct{ method string }

// cghLambda is the Lambda client of one process. Its hook sees every call that
// mutates a function or an alias, before it reaches AWS and after AWS answered
// (before the process sees the answer).
type cghLambda struct {
	awsapi.Lambda
	hook func(phase, method string)
	mu   sync.Mutex
	errs map[string][]error // the answer of AWS to every call, per method
}

// answers is what AWS answered to the calls of method, in order (nil: applied).
func (l *cghLambda) answers(method string) []error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]error(nil), l.errs[method]...)
}

// call runs do between the hooks. When the context of the process was canceled
// meanwhile, the answer is lost, as the SDK does: the call may have been applied.
func (l *cghLambda) call(ctx context.Context, method string, do func() error) error {
	l.hook("before", method)
	err := do()
	l.mu.Lock()
	if l.errs == nil {
		l.errs = map[string][]error{}
	}
	l.errs[method] = append(l.errs[method], err)
	l.mu.Unlock()
	l.hook("after", method)
	return ctx.Err()
}

func (l *cghLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (out *lambda.UpdateFunctionCodeOutput, err error) {
	if cerr := l.call(ctx, "UpdateFunctionCode", func() error { out, err = l.Lambda.UpdateFunctionCode(ctx, in, o...); return err }); cerr != nil {
		return nil, cerr
	}
	return out, err
}

func (l *cghLambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (out *lambda.UpdateFunctionConfigurationOutput, err error) {
	if cerr := l.call(ctx, "UpdateFunctionConfiguration", func() error { out, err = l.Lambda.UpdateFunctionConfiguration(ctx, in, o...); return err }); cerr != nil {
		return nil, cerr
	}
	return out, err
}

func (l *cghLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (out *lambda.PublishVersionOutput, err error) {
	if cerr := l.call(ctx, "PublishVersion", func() error { out, err = l.Lambda.PublishVersion(ctx, in, o...); return err }); cerr != nil {
		return nil, cerr
	}
	return out, err
}

func (l *cghLambda) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, o ...func(*lambda.Options)) (out *lambda.PutFunctionConcurrencyOutput, err error) {
	if cerr := l.call(ctx, "PutFunctionConcurrency", func() error { out, err = l.Lambda.PutFunctionConcurrency(ctx, in, o...); return err }); cerr != nil {
		return nil, cerr
	}
	return out, err
}

func (l *cghLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (out *lambda.UpdateAliasOutput, err error) {
	if cerr := l.call(ctx, "UpdateAlias", func() error { out, err = l.Lambda.UpdateAlias(ctx, in, o...); return err }); cerr != nil {
		return nil, cerr
	}
	return out, err
}

// cghDeps is execDeps with the hook in the Lambda client of this process.
func (e *env) cghDeps(hook func(phase, method string)) Deps {
	d, _ := e.cghDepsLambda(hook)
	return d
}

// cghDepsLambda is cghDeps that also returns the client, to read what AWS answered it.
func (e *env) cghDepsLambda(hook func(phase, method string)) (Deps, *cghLambda) {
	d := e.execDeps()
	l := &cghLambda{Lambda: d.Clients.Lambda, hook: hook}
	d.Clients.Lambda = l
	return d, l
}

// cghKillAt returns a hook that kills the process at the nth call (1 based) of
// method, before the call reaches AWS or after AWS applied it and before the
// process saw the answer.
func cghKillAt(phase, method string, nth int) func(string, string) {
	n := 0
	return func(p, m string) {
		if p != phase || m != method {
			return
		}
		if n++; n == nth {
			panic(cghKilled{method: m})
		}
	}
}

// cghRunUntilKilled runs the deploy until the hook kills it and reports the
// session (still holding its renewal goroutine) and whether it was killed.
func cghRunUntilKilled(t *testing.T, e *env, d Deps, in Input) (s *Session, killed bool) {
	t.Helper()
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(cghKilled); !ok {
				panic(r)
			}
			killed = true
		}
	}()
	_, _ = s.Execute()
	return s, false
}

// cghScenario is a migrated service with two functions whose code changes: the plan
// has a code update, a published version and an alias move per function.
func cghScenario(e *env) string {
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	return e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
}

// cghOwner is a process of run runID, attempt attempt.
func cghOwner(t *testing.T, runID int64, attempt int, exec string) store.Owner {
	t.Helper()
	o, err := store.NewOwner(runID, attempt, exec)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// cghInput is a deploy of the package hash by run runID, attempt attempt, from the commit sha.
func (e *env) cghInput(hash string, runID int64, attempt int, sha string) Input {
	in := e.execInput(hash, "unused")
	in.Owner = cghOwner(e.t, runID, attempt, fmt.Sprintf("exec-%d-%d", runID, attempt))
	in.RunAttempt = int64(attempt)
	in.ReleaseSHA = sha
	return in
}

// cghResumeInput is the resume of the package hash by the re-run attempt of run 4821
// (the one that died is 4821/1), from commit sha, with GitHub saying that attempt
// completed.
func (e *env) cghResumeInput(hash string, attempt int, sha string) (ResumeInput, *fakes.GitHub) {
	in := e.cghInput(hash, 4821, attempt, sha)
	gh := fakes.NewGitHub()
	gh.SetRun(cghRepo, 4821, 1, awsapi.RunCompleted)
	return ResumeInput{Input: in, Repo: cghRepo, GitHub: gh, CheckoutSHA: sha}, gh
}

// cghOutcome is what a deploy leaves behind, compared with the control.
type cghOutcome struct {
	mutations map[string]int
	rows      int
	objects   int
	state     model.State
	aliases   map[string]string
	versions  map[string]int
}

func (e *env) cghOutcome(t *testing.T) cghOutcome {
	t.Helper()
	st := e.state(t)
	st.LeaseExpiresAt, st.BaselineRef, st.BaselineSHA256 = 0, "", ""
	o := cghOutcome{mutations: e.lambdaMutationCounts(), rows: e.ddb.Len(), objects: e.s3.ObjectCount(rBucket), state: st,
		aliases: map[string]string{}, versions: map[string]int{}}
	for k, name := range e.names {
		o.aliases[k] = e.aliasVersion(t, k)
		out, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: ptr(name)})
		if err != nil {
			t.Fatal(err)
		}
		o.versions[k] = len(out.Versions)
	}
	return o
}

func (o cghOutcome) require(t *testing.T, what string, want cghOutcome) {
	t.Helper()
	if !maps.Equal(o.mutations, want.mutations) {
		t.Fatalf("%s: Lambda mutations = %v, the control made %v", what, o.mutations, want.mutations)
	}
	// The rows of a recovered deploy are not the control's (the takeover and the steps it closed or repeated), its objects are.
	if o.objects != want.objects {
		t.Fatalf("%s: %d objects, the control left %d", what, o.objects, want.objects)
	}
	if !maps.Equal(o.aliases, want.aliases) || !maps.Equal(o.versions, want.versions) {
		t.Fatalf("%s: aliases %v versions %v, the control left %v and %v", what, o.aliases, o.versions, want.aliases, want.versions)
	}
	if o.state.Availability != want.state.Availability || o.state.Generation != want.state.Generation ||
		o.state.ActiveOperationID != want.state.ActiveOperationID || o.state.LeaseOwner != want.state.LeaseOwner {
		t.Fatalf("%s: STATE = %+v, the control left %+v", what, o.state, want.state)
	}
}

// cghControl deploys the scenario with ONE process that is never cut.
func cghControl(t *testing.T) cghOutcome {
	t.Helper()
	e := newEnv(t)
	h := cghScenario(e)
	rep, err := Deploy(t.Context(), e.execDeps(), e.cghInput(h, 4821, 1, rSHA))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("control deploy: %v (%+v)", err, rep)
	}
	return e.cghOutcome(t)
}

// cghFrozen is a process held inside a Lambda call. started is closed when the
// call arrived; release lets the call go; done is closed when the process ended.
type cghFrozen struct {
	started chan struct{}
	release chan struct{}
	done    chan struct{}
	once    sync.Once
	res     *Result
	err     error
	s       *Session
	lam     *cghLambda
}

func (f *cghFrozen) hold(match func(phase, method string) bool) func(string, string) {
	return func(p, m string) {
		if !match(p, m) {
			return
		}
		f.once.Do(func() {
			close(f.started)
			select {
			case <-f.release:
			case <-time.After(cghWait):
			}
		})
	}
}

func cghRecv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(cghWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// cghMerge is the deploy job of one merge: its own run, commit and package.
type cghMerge struct {
	runID int64
	sha   string
	hash  string
}

// cghRace runs the deploys of two merges at the same time on the same service,
// with their first writes held at a writeGate (see chaos_state_races_test.go) so
// they really collide on the reservation.
func (e *env) cghRace(merges ...cghMerge) ([]Report, []error) {
	gate := newWriteGate(e.flaky, len(merges))
	reps := make([]Report, len(merges))
	errs := make([]error, len(merges))
	var wg sync.WaitGroup
	for i, m := range merges {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := e.execDeps()
			st, err := store.New(gate, rTable, store.WithClock(e.clk.Now)) // one Store per process: each has its own write gate
			if err != nil {
				e.t.Error(err)
				return
			}
			d.Store = st
			reps[i], errs[i] = Deploy(e.t.Context(), d, e.cghInput(m.hash, m.runID, 1, m.sha))
		}()
	}
	wg.Wait()
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if gate.arrived != len(merges) {
		e.t.Fatalf("only %d of %d processes reached their first write: the collision did not happen", gate.arrived, len(merges))
	}
	return reps, errs
}

// cghKilledDeploy is the scenario after the runner of run 4821/1 died in the
// middle of its first PublishVersion (applied, answer never seen) and the
// reservation expired: it returns the environment, the package hash and the
// operation that was left open.
func cghKilledDeploy(t *testing.T) (e *env, hash, opID string) {
	t.Helper()
	e = newEnv(t)
	hash = cghScenario(e)
	s, killed := cghRunUntilKilled(t, e, e.cghDeps(cghKillAt("after", "PublishVersion", 1)), e.cghInput(hash, 4821, 1, rSHA))
	if !killed {
		t.Fatal("the process was never killed")
	}
	e.die(s)
	return e, hash, s.r.opID
}
