package recover

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// The history of a service for revert: generation 1 is the onboarding (every function on version 1),
// and each release() is a deploy that publishes a new version of the functions, moves their aliases,
// observes AWS and closes SUCCEEDED, so the ledger, the baselines in S3 and STATE are the real ones.

var (
	rvSHA1 = strings.Repeat("1", 40)
	rvSHA2 = strings.Repeat("2", 40)
)

// rvRelease says what a test release does besides moving the aliases.
type rvRelease struct {
	op, sha string
	keys    []string // functions it publishes (default: all of the fixture)
	// triggers, apiHash and iam add the steps of a trigger synchronization (the digest of the desired events), an HTTP
	// API reconcile (the hash of the compiled API) and an IAM ensure (its desired value), as the step packages write them.
	triggers, apiHash, iam string
	// reserved sets the reserved concurrency of the first function (outside the version).
	reserved *int32
	// newFn creates a function (version 1 and its alias) that the baseline then holds.
	newFn string
}

var rvRuns int64 = 3000

// release runs a deploy-shaped operation to completion and returns the generation it closed.
func (f *rbFx) release(r rvRelease) int64 {
	f.t.Helper()
	ctx := f.t.Context()
	if len(r.keys) == 0 {
		r.keys = f.keys
	}
	st := f.state()
	rvRuns++
	owner, err := store.NewOwner(rvRuns, 1, "rel")
	if err != nil {
		f.t.Fatal(err)
	}
	lease, err := f.st.Acquire(ctx, rbPK, owner, st.Generation, r.op)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := lease.Transact(ctx, store.Create(model.Op{Key: model.Key{PK: rbPK, SK: model.OpSK(r.op)}, Kind: model.OpKindDeploy, Status: model.OpRunning,
		Phase: model.PhaseRollingOut, Direction: model.DirectionForward, Revision: 1, BaseGeneration: st.Generation, ReleaseSHA: r.sha})); err != nil {
		f.t.Fatal(err)
	}
	seq := int64(0)
	step := func(kind model.StepKind, fn string, desired map[string]any) {
		seq++
		row := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(r.op, seq)}, Kind: kind, Status: model.StepConfirmed, Function: fn, Desired: rbDesired(desired), LeaseEpoch: lease.Epoch}
		if err := lease.Transact(ctx, store.Create(row)); err != nil {
			f.t.Fatal(err)
		}
	}
	targets := make([]observe.Target, 0, len(f.keys)+1)
	if r.newFn != "" {
		f.createFn(r.newFn)
		f.keys = append(f.keys, r.newFn)
		step(model.StepCreateFunction, rbName(r.newFn), map[string]any{"function": rbName(r.newFn)})
	}
	for _, k := range r.keys {
		name := rbName(k)
		if _, err := f.lam.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(name), ZipFile: []byte("code-" + k + "-" + r.op)}); err != nil {
			f.t.Fatal(err)
		}
		pub, err := f.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		if err != nil {
			f.t.Fatal(err)
		}
		from := f.aliasVersion(k)
		if _, err := f.lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
			f.t.Fatal(err)
		}
		step(model.StepUpdateAlias, name, map[string]any{"alias": "live", "blue": "", "from": from, "function": name, "greenPercent": 100, "version": aws.ToString(pub.Version)})
		if r.triggers != "" {
			step(model.StepSyncTriggers, name, map[string]any{"mode": "apply", "function": name, "events": 1, "eventsDigest": r.triggers})
		}
	}
	if r.apiHash != "" {
		step(model.StepReconcileHTTPAPI, "", map[string]any{"action": "reconcile", "apiId": "api1", "name": "svc-api", "openapiHash": r.apiHash, "revision": r.sha, "previousDeployment": "dep-" + r.op})
	}
	if r.iam != "" {
		step(model.StepEnsureIAM, "", map[string]any{"role": "svc-role", "policies": map[string]string{"p": r.iam}})
	}
	if r.reserved != nil {
		f.setReserved(f.keys[0], r.reserved)
	}
	for _, k := range f.keys {
		targets = append(targets, observe.Target{Key: k, Name: rbName(k)})
	}
	snap, err := observe.Observe(ctx, f.lam, "live", targets)
	if err != nil {
		f.t.Fatal(err)
	}
	next := st.Generation + 1
	ref, err := f.bl.Put(ctx, "svc", "dev", next, snap)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Close(ctx, store.CloseInput{PK: rbPK, OpID: r.op, OpRevision: 1, Fence: lease.Fence(), BaseGeneration: st.Generation, Baseline: ref, Direction: model.DirectionForward}); err != nil {
		f.t.Fatal(err)
	}
	return next
}

// revertDeps are the deps of a revert on this fixture.
func (f *rbFx) revertDeps() RevertDeps { return RevertDeps{RollbackDeps: f.deps()} }

func (f *rbFx) revertIn(o store.Owner) RevertInput {
	return RevertInput{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", Repo: rbRepo, Owner: o}
}

func (f *rbFx) revert(mod func(*RevertInput)) (RevertResult, error) {
	in := f.revertIn(f.owner("exec-rv"))
	if mod != nil {
		mod(&in)
	}
	return Revert(f.t.Context(), f.revertDeps(), in)
}

// opOf reads an operation of the fixture by id.
func (f *rbFx) opOf(id string) model.Op {
	f.t.Helper()
	o, err := f.st.GetOp(f.t.Context(), rbPK, id)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

// revertOp is the one REVERT operation of the history (the test makes at most one).
func (f *rbFx) revertOp(id string) model.Op {
	f.t.Helper()
	o := f.opOf(id)
	if o.Kind != model.OpKindRevert {
		f.t.Fatalf("operation %s is %s, want REVERT", id, o.Kind)
	}
	return o
}

// baselineAt reads the baseline STATE points at.
func (f *rbFx) currentBaseline() baseline.Doc {
	f.t.Helper()
	s := f.state()
	d, err := f.bl.Get(f.t.Context(), "svc", "dev", baseline.Ref{URI: s.BaselineRef, SHA256: s.BaselineSHA256})
	if err != nil {
		f.t.Fatal(err)
	}
	return d
}

// lambdaWrites counts the calls that change Lambda, so "nothing was written to AWS" is a number.
func (f *rbFx) lambdaWrites() int {
	n := 0
	for _, m := range []string{"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion", "CreateAlias", "UpdateAlias",
		"PutFunctionConcurrency", "DeleteFunctionConcurrency", "PutProvisionedConcurrencyConfig", "DeleteProvisionedConcurrencyConfig",
		"PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource"} {
		n += f.lam.CallCount(m)
	}
	return n
}

func (f *rbFx) alias(key string) string { return f.aliasVersion(key) }

func (f *rbFx) stepsOf(op string) []model.Step {
	f.t.Helper()
	rows, err := f.st.ListSteps(f.t.Context(), rbPK, op)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

// countMoves counts the UPDATE_ALIAS steps of an operation (CONFIRMED ones, optionally of one function).
func countMoves(steps []model.Step, fn string) int {
	n := 0
	for _, s := range steps {
		if s.Kind == model.StepUpdateAlias && s.Status == model.StepConfirmed && (fn == "" || s.Function == fn) {
			n++
		}
	}
	return n
}

func hasWarning(ws []string, parts ...string) bool {
	return slices.ContainsFunc(ws, func(w string) bool {
		for _, p := range parts {
			if !strings.Contains(w, p) {
				return false
			}
		}
		return true
	})
}

// requireReverted checks the close of a revert: SUCCEEDED REVERT, STATE AVAILABLE at the new generation
// with the observed baseline, no lease.
func (f *rbFx) requireReverted(t *testing.T, res RevertResult, opID string, from, to int64) {
	t.Helper()
	op, st := f.revertOp(opID), f.state()
	if op.Status != model.OpSucceeded || op.Direction != model.DirectionForward || op.Phase != model.PhaseDone || op.ClosedGeneration != from+1 || op.RevertToGeneration != to {
		t.Fatalf("OP = %+v, want a SUCCEEDED REVERT to %d closing generation %d", op, to, from+1)
	}
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != from+1 {
		t.Fatalf("STATE = %+v, want AVAILABLE, no operation, no lease, generation %d", st, from+1)
	}
	if res.Status != model.OpSucceeded || res.ClosedGeneration != from+1 || res.ToGeneration != to || res.FromGeneration != from {
		t.Fatalf("result = %+v", res)
	}
}

// rvDie runs Revert in its own goroutine under deps and returns whether it was killed (it ended by
// runtime.Goexit, as a process that dies: nothing after the cut runs, no block is written, the lease
// is left to expire) and what it returned when it was not.
func rvDie(t *testing.T, d RevertDeps, in RevertInput) (died bool, res RevertResult, err error) {
	t.Helper()
	type result struct {
		res RevertResult
		err error
	}
	finished := make(chan result, 1) // written only by a goroutine that was not cut
	done := make(chan struct{})
	go func() {
		defer close(done) // runs on Goexit too
		r, e := Revert(t.Context(), d, in)
		finished <- result{r, e}
	}()
	<-done
	select {
	case r := <-finished:
		return false, r.res, r.err
	default:
		return true, RevertResult{}, nil
	}
}

// rvKillLambda kills the process at the n-th UpdateAlias: before the call reaches Lambda (the INTENT
// is in the ledger, the alias did not move) or after it (the alias moved, the step was never closed).
// A killed process stops everywhere: once the cut happened every later UpdateAlias of the other workers
// dies before it reaches Lambda too (their INTENTs may already be in the ledger).
type rvKillLambda struct {
	*fakes.Lambda
	n     int
	after bool
	mu    sync.Mutex
	calls int
	dead  bool
}

func (k *rvKillLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	k.mu.Lock()
	k.calls++
	cut, dead := k.calls == k.n, k.dead
	if cut {
		k.dead = true
	}
	k.mu.Unlock()
	if dead || (cut && !k.after) {
		runtime.Goexit()
	}
	out, err := k.Lambda.UpdateAlias(ctx, in, o...)
	if cut {
		runtime.Goexit()
	}
	return out, err
}

// rvKillBaseline kills the process when it writes the baseline of the new generation: every alias
// moved and the operation is about to close.
type rvKillBaseline struct {
	*baseline.S3Baseline
}

func (k rvKillBaseline) Put(context.Context, string, string, int64, model.Snapshot) (baseline.Ref, error) {
	runtime.Goexit()
	return baseline.Ref{}, nil
}

// startDeployAt is startDeploy for a service that is at generation gen: it takes the service as run 4821/1
// and opens op-R (RUNNING, FORWARD, base generation gen).
func (f *rbFx) startDeployAt(gen int64, classes map[string]model.Classification) {
	f.t.Helper()
	ctx := f.t.Context()
	owner, err := store.NewOwner(4821, 1, "exec-1")
	if err != nil {
		f.t.Fatal(err)
	}
	if f.old, err = f.st.Acquire(ctx, rbPK, owner, gen, rbOp); err != nil {
		f.t.Fatal(err)
	}
	ws := []store.Write{store.Create(model.Op{Key: model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, Kind: model.OpKindDeploy, Status: model.OpRunning,
		Phase: model.PhaseRollingOut, Direction: model.DirectionForward, Revision: 1, BaseGeneration: gen})}
	for k, c := range classes {
		ws = append(ws, store.Create(model.FunctionRow{Key: model.Key{PK: rbPK, SK: model.FunctionSK(rbOp, k)}, Classification: c, Revision: 1}))
	}
	if err := f.old.Transact(ctx, ws...); err != nil {
		f.t.Fatal(err)
	}
}
