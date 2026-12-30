package recover

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	apiv2 "github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	rbRepo   = "Drafteame/platform-test"
	rbSecret = "S3CR3T-rollback-do-not-leak"
	rbOp     = "op-R"
)

var rbPK = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

// rbClock is a virtual clock shared by the store, the fake Lambda and the engine:
// Sleep advances it and returns at once.
type rbClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *rbClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *rbClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}
func (c *rbClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.Advance(d)
	return nil
}

// rbListers answers the two listings the steps need (aliases of a function, event
// source mappings) from what the test says.
type rbListers struct {
	lam      *fakes.Lambda
	mappings map[string][]lambdatypes.EventSourceMappingConfiguration
	failList bool
}

func (l *rbListers) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, _ ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	out, err := l.lam.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: in.FunctionName, Name: aws.String("live")})
	if err != nil {
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			return &lambda.ListAliasesOutput{}, nil
		}
		return nil, err
	}
	return &lambda.ListAliasesOutput{Aliases: []lambdatypes.AliasConfiguration{{Name: aws.String("live"), FunctionVersion: out.FunctionVersion, RoutingConfig: out.RoutingConfig}}}, nil
}

func (l *rbListers) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	if l.failList {
		return nil, errors.New("list mappings: boom")
	}
	return &lambda.ListEventSourceMappingsOutput{EventSourceMappings: l.mappings[aws.ToString(in.FunctionName)]}, nil
}

type rbMetrics struct{}

func (rbMetrics) GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	return &cloudwatch.GetMetricStatisticsOutput{}, nil
}

// rbAPI is an HTTP API with one stage: the deployment it serves and every promotion.
type rbAPI struct {
	apiv2.APIGatewayV2
	mu       sync.Mutex
	stage    string
	promoted []string
}

func (a *rbAPI) GetStage(context.Context, string, string) (apiv2.Observed, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return apiv2.Observed{APIID: "api1", Stage: "$default", ActiveDeployment: a.stage}, nil
}

func (a *rbAPI) PromoteStage(_ context.Context, _, _, deployment string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stage = deployment
	a.promoted = append(a.promoted, deployment)
	return nil
}

func (a *rbAPI) served() string { a.mu.Lock(); defer a.mu.Unlock(); return a.stage }

// rbFx is a service with functions at baseline generation 1 and one forward
// deploy (op-R) built step by step by the test, then blocked.
type rbFx struct {
	t    *testing.T
	clk  *rbClock
	db   *countingDB
	st   *store.Store
	lam  *fakes.Lambda
	s3   *fakes.S3
	bl   *baseline.S3Baseline
	gh   *fakes.GitHub
	api  *rbAPI
	lst  *rbListers
	old  *store.Lease
	seq  int64
	keys []string
	// order of the functions that moved (the lease writes follow it).
	baseSnap model.Snapshot
	// stale, when set, is the Lambda client the rollback and revert use (see staleReads).
	stale *staleLambda
}

func rbName(key string) string { return "svc-dev-" + key }

func rbDesired(m map[string]any) string {
	b, err := json.Marshal(m)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// newRBFx creates the functions (code, a published version 1 and the live alias on
// it), puts the baseline of generation 1 from the observation, and leaves STATE
// AVAILABLE at generation 1.
func newRBFx(t *testing.T, keys ...string) *rbFx { t.Helper(); return newRBFxWith(t, nil, keys...) }

// newRBFxWith is newRBFx with prep, which changes the functions AFTER they exist and
// BEFORE the baseline is observed (so the baseline holds what prep did).
func newRBFxWith(t *testing.T, prep func(*rbFx), keys ...string) *rbFx {
	t.Helper()
	clk := &rbClock{t: time.UnixMilli(1_700_000_000_000)}
	db := &countingDB{DynamoDB: fault.NewDynamoDB(testTable)}
	st, err := store.New(db, testTable, store.WithClock(clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	lam := fakes.NewLambda(clk.Now)
	lam.SetUpdateSettleReads(0) // seeders update and publish back to back; not about the InProgress window
	s3 := fakes.NewS3(clk.Now)
	s3.CreateBucket("pkg", true)
	f := &rbFx{t: t, clk: clk, db: db, st: st, lam: lam, s3: s3, bl: baseline.NewS3(s3, "pkg"), gh: fakes.NewGitHub(), api: &rbAPI{stage: "dep-1"},
		lst: &rbListers{lam: lam, mappings: map[string][]lambdatypes.EventSourceMappingConfiguration{}}, keys: keys}
	ctx := t.Context()
	var targets []observe.Target
	for _, k := range keys {
		f.createFn(k)
		targets = append(targets, observe.Target{Key: k, Name: rbName(k)})
	}
	if prep != nil {
		prep(f)
	}
	f.baseSnap, err = observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := f.bl.Put(ctx, "svc", "dev", 1, f.baseSnap)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Do(ctx, store.Create(model.State{Key: model.Key{PK: rbPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 1, BaselineRef: ref.URI, BaselineSHA256: ref.SHA256})); err != nil {
		t.Fatal(err)
	}
	return f
}

// createFn creates a function the way the onboarding leaves it: version 1 and the
// live alias on it. Its environment carries a sentinel secret that must never show.
func (f *rbFx) createFn(key string) {
	f.t.Helper()
	ctx, name := f.t.Context(), rbName(key)
	if _, err := f.lam.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123456789012:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Architectures: []lambdatypes.Architecture{lambdatypes.ArchitectureArm64},
		Code:          &lambdatypes.FunctionCode{ZipFile: []byte("code-" + key)},
		Environment:   &lambdatypes.Environment{Variables: map[string]string{"API_KEY": rbSecret}},
	}); err != nil {
		f.t.Fatal(err)
	}
	pub, err := f.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		f.t.Fatal(err)
	}
}

// startDeploy takes the service as run 4821/1 and opens op-R (RUNNING, FORWARD,
// base generation 1) with a FUNCTION row per key given.
func (f *rbFx) startDeploy(classes map[string]model.Classification) {
	f.t.Helper()
	ctx := f.t.Context()
	owner, err := store.NewOwner(4821, 1, "exec-1")
	if err != nil {
		f.t.Fatal(err)
	}
	if f.old, err = f.st.Acquire(ctx, rbPK, owner, 1, rbOp); err != nil {
		f.t.Fatal(err)
	}
	ws := []store.Write{store.Create(model.Op{Key: model.Key{PK: rbPK, SK: model.OpSK(rbOp)}, Kind: model.OpKindDeploy, Status: model.OpRunning,
		Phase: model.PhaseRollingOut, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 1})}
	for k, c := range classes {
		ws = append(ws, store.Create(model.FunctionRow{Key: model.Key{PK: rbPK, SK: model.FunctionSK(rbOp, k)}, Classification: c, Revision: 1}))
	}
	if err := f.old.Transact(ctx, ws...); err != nil {
		f.t.Fatal(err)
	}
}

// step writes a ledger step under the old lease.
// The function of the row is the one the desired value names, when it names one: that is what the
// engine writes (Spec.Function) for the kinds whose Desired carries it.
func (f *rbFx) step(kind model.StepKind, status model.StepStatus, desired map[string]any) int64 {
	f.t.Helper()
	fn, _ := desired["function"].(string)
	return f.stepFn(kind, status, desired, fn)
}

// stepFn writes a ledger step with an explicit Step.Function (empty: a global step, or a row
// written before contract-14).
func (f *rbFx) stepFn(kind model.StepKind, status model.StepStatus, desired map[string]any, function string) int64 {
	f.t.Helper()
	f.seq++
	row := model.Step{Key: model.Key{PK: rbPK, SK: model.StepSK(rbOp, f.seq)}, Kind: kind, Status: status, Function: function, Desired: rbDesired(desired), LeaseEpoch: 1}
	if err := f.old.Transact(f.t.Context(), store.Create(row)); err != nil {
		f.t.Fatal(err)
	}
	return f.seq
}

// recordBaseline writes the alias baseline of a function (what G1-B writes before
// the first move) in its FUNCTION row.
func (f *rbFx) recordBaseline(key, blue string, class model.TrafficClass) {
	f.t.Helper()
	ctx := f.t.Context()
	row, err := f.st.GetFunction(ctx, rbPK, rbOp, key)
	if err != nil {
		f.t.Fatal(err)
	}
	ch := []store.Change{store.Set("blueVersion", blue)}
	if class != "" {
		ch = append(ch, store.Set("trafficClass", class))
	}
	if err := f.old.Transact(ctx, store.UpdateRow(model.Key{PK: rbPK, SK: model.FunctionSK(rbOp, key)}, row.Revision, ch)); err != nil {
		f.t.Fatal(err)
	}
}

// moveToGreen publishes a new version of the function, moves its alias to it in AWS and
// records the UPDATE_ALIAS CONFIRMED step. Returns the version.
func (f *rbFx) moveToGreen(key string, status model.StepStatus) string {
	f.t.Helper()
	return f.green(key, status, status != model.StepFailed)
}

// green publishes a new version and records an UPDATE_ALIAS in the given status; the alias
// is moved in AWS only when moved is true (a step left INTENT whose call never landed).
func (f *rbFx) green(key string, status model.StepStatus, moved bool) string {
	f.t.Helper()
	ctx, name := f.t.Context(), rbName(key)
	// New code in $LATEST first: Lambda publishes no new version for an unchanged $LATEST.
	if _, err := f.lam.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(name), ZipFile: []byte("deployed-" + key + "v2")}); err != nil {
		f.t.Fatal(err)
	}
	pub, err := f.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	if err != nil {
		f.t.Fatal(err)
	}
	v := aws.ToString(pub.Version)
	if moved {
		if _, err := f.lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
			f.t.Fatal(err)
		}
	}
	f.step(model.StepUpdateAlias, status, map[string]any{"alias": "live", "blue": "", "from": "1", "function": name, "greenPercent": 100, "version": v})
	return v
}

// block leaves the service BLOCKED by the old process, whose lease then expires
// while GitHub says its run is over: the state a person runs `rollback` on.
func (f *rbFx) block() {
	f.t.Helper()
	if err := Block(f.t.Context(), f.st, f.old, BlockInput{OpID: rbOp, Reason: model.BlockCheckFailed, Step: f.seq}); err != nil {
		f.t.Fatal(err)
	}
	f.expire(awsapi.RunCompleted)
}

func (f *rbFx) expire(run awsapi.RunStatus) {
	f.clk.Advance(store.LeaseDuration + time.Second)
	f.gh.SetRun(rbRepo, 4821, 1, run)
}

func (f *rbFx) owner(exec string) store.Owner { return f.ownerRun(4900, exec) }

func (f *rbFx) ownerRun(run int64, exec string) store.Owner {
	o, err := store.NewOwner(run, 1, exec)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

// nextTurn lets the lease of the process that ran (run) expire and GitHub say that run
// ended, and returns the owner of the next process.
func (f *rbFx) nextTurn(ended, next int64) store.Owner {
	f.clk.Advance(store.LeaseDuration + time.Second)
	f.gh.SetRun(rbRepo, ended, 1, awsapi.RunCompleted)
	return f.ownerRun(next, "exec-"+strconv.FormatInt(next, 10))
}

// rollbackAs runs rollback as the given owner.
func (f *rbFx) rollbackAs(o store.Owner) (RollbackResult, error) {
	in := RollbackInput{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", Repo: rbRepo, Owner: o}
	return Rollback(f.t.Context(), f.deps(), in)
}

// createLate creates, after the baseline was taken, a function the deploy "created":
// it exists with its alias on version 1 and is not in the baseline.
func (f *rbFx) createLate(key string) {
	f.t.Helper()
	f.createFn(key)
	name := rbName(key)
	f.step(model.StepCreateFunction, model.StepConfirmed, map[string]any{"function": name, "runtime": "provided.al2023"})
	f.step(model.StepUpdateAlias, model.StepConfirmed, map[string]any{"alias": "live", "blue": "", "from": "", "function": name, "greenPercent": 100, "version": "1"})
}

// staleReads makes the next n GetAlias reads after each alias move show the version the alias served before it.
func (f *rbFx) staleReads(n int) { f.stale = newStaleLambda(f.lam, n) }

// lambda is the client the rollback and revert write and read through.
func (f *rbFx) lambda() awsapi.Lambda {
	if f.stale != nil {
		return f.stale
	}
	return f.lam
}

func (f *rbFx) deps() RollbackDeps {
	return RollbackDeps{
		Store: f.st, Baseline: f.bl, GitHub: f.gh, Clock: f.clk,
		Sleep:         f.clk.waitFor,
		TakeoverSleep: func(context.Context, time.Duration) error { return nil },
		Clients: RollbackClients{
			Lambda: f.lambda(), Invoker: f.lam, Metrics: rbMetrics{}, Aliases: f.lst, Lifecycle: f.lst, API: f.api,
		},
		PollEvery: time.Second, WaitMax: 3 * time.Second,
	}
}

func (f *rbFx) input(exec string) RollbackInput {
	return RollbackInput{Service: "svc", Stage: "dev", Account: "123456789012", Region: "us-east-1", Repo: rbRepo, Owner: f.owner(exec)}
}

func (f *rbFx) rollback(exec string) (RollbackResult, error) {
	return Rollback(f.t.Context(), f.deps(), f.input(exec))
}

func (f *rbFx) state() model.State {
	f.t.Helper()
	s, err := f.st.GetState(f.t.Context(), rbPK)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}

func (f *rbFx) op() model.Op {
	f.t.Helper()
	o, err := f.st.GetOp(f.t.Context(), rbPK, rbOp)
	if err != nil {
		f.t.Fatal(err)
	}
	return o
}

func (f *rbFx) steps() []model.Step {
	f.t.Helper()
	rows, err := f.st.ListSteps(f.t.Context(), rbPK, rbOp)
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *rbFx) aliasVersion(key string) string {
	f.t.Helper()
	out, err := f.lam.GetAlias(f.t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(rbName(key)), Name: aws.String("live")})
	if err != nil {
		f.t.Fatal(err)
	}
	return aws.ToString(out.FunctionVersion)
}

func (f *rbFx) exists(key string) bool {
	_, err := f.lam.GetFunction(f.t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(rbName(key))})
	return err == nil
}

// requireUntouched fails if rollback changed anything: no write reached DynamoDB
// since the mark and the lease still belongs to the old owner.
func (f *rbFx) requireUntouched(t *testing.T, writes int64) {
	t.Helper()
	if n := f.db.writes.Load(); n != writes {
		t.Fatalf("DynamoDB writes = %d, want %d: a refusal must not write", n, writes)
	}
	if s := f.state(); s.LeaseOwner != f.old.Owner {
		t.Fatalf("lease owner = %q, want the old one %q", s.LeaseOwner, f.old.Owner)
	}
}

// requireClosed checks a ROLLED_BACK close: OP, STATE and the new baseline.
func (f *rbFx) requireClosed(t *testing.T, res RollbackResult) {
	t.Helper()
	op, st := f.op(), f.state()
	if op.Status != model.OpRolledBack || op.Direction != model.DirectionRollback || op.Phase != model.PhaseDone {
		t.Fatalf("OP = %s/%s/%s, want ROLLED_BACK/ROLLBACK/DONE", op.Status, op.Direction, op.Phase)
	}
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" || st.Generation != 2 {
		t.Fatalf("STATE = %+v, want AVAILABLE, no operation, no lease, generation 2", st)
	}
	if res.Status != model.OpRolledBack || res.ClosedGeneration != 2 {
		t.Fatalf("result = %+v", res)
	}
	if _, err := f.bl.Get(t.Context(), "svc", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256}); err != nil {
		t.Fatalf("baseline of generation 2: %v", err)
	}
}

var _ awsapi.LambdaAliasLister = (*rbListers)(nil)

// waitFor waits until the VIRTUAL clock has advanced d (the renewal's sleep): the lease is
// renewed as the work moves the clock, and never in a busy loop.
func (c *rbClock) waitFor(ctx context.Context, d time.Duration) error {
	start := c.Now()
	for c.Now().Sub(start) < d {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
	return ctx.Err()
}

// latestSHA is the code hash of $LATEST of a function, as Lambda reports it.
func (f *rbFx) latestSHA(key string) string {
	f.t.Helper()
	out, err := f.lam.GetFunction(f.t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(rbName(key))})
	if err != nil {
		f.t.Fatal(err)
	}
	return aws.ToString(out.Configuration.CodeSha256)
}

// setCode changes $LATEST of a function (no version is published) and returns its new hash.
func (f *rbFx) setCode(key, code string) string {
	f.t.Helper()
	if _, err := f.lam.UpdateFunctionCode(f.t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(rbName(key)), ZipFile: []byte(code)}); err != nil {
		f.t.Fatal(err)
	}
	return f.latestSHA(key)
}

func (f *rbFx) stepRow(seq int64) model.Step {
	f.t.Helper()
	s, err := f.st.GetStep(f.t.Context(), rbPK, rbOp, seq)
	if err != nil {
		f.t.Fatal(err)
	}
	return s
}
