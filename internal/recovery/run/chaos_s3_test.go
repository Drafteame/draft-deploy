package run

// T1b (DEV-850), chaos annex "2. S3", rows CH-02.1 to CH-02.3, driven through the whole deploy
// (Deploy / Resume) and through `rollback` on the fakes of the testkit. S3 is the package bucket
// (package and baseline) and also what Lambda reads the code from.
//
// The fake of S3 has no fault switch and the fake of Lambda does not read S3, so each test wraps the
// client it needs (cs3S3, cs3Lambda): S3 answers 503 or "no such key" on demand, and Lambda refuses
// the code update with what it answers when it cannot read the object (InvalidParameterValueException,
// "Error occurred while GetObject. S3 Error Code: ..."). Every test checks what the deploy left in AWS
// (aliases, versions, $LATEST), in STATE and in the bucket, and what a person has to do next.

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// cs3S3 is the S3 client of the engine (package store and baseline) over the fake, with faults:
//   - down: every call answers 503 (the bucket does not respond).
//   - downAfterPuts: the Nth PutObject and the following ones answer 503 (S3 dies half way through an upload).
//   - failPrefix: a PutObject whose key starts with the prefix answers 503 (only that part of the bucket fails).
//   - gone: GetObject and HeadObject of the key answer "no such key" (a lifecycle rule removed it).
//
// It also records the keys read, so a test can tell what a command did NOT need.
type cs3S3 struct {
	inner *fakes.S3

	mu            sync.Mutex
	down          bool
	downAfterPuts int // 0: off
	puts          int
	failPrefix    string
	gone          map[string]bool
	reads         []string
}

var _ awsapi.S3 = (*cs3S3)(nil)

func cs3Unavailable() error {
	return &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "chaos: S3 does not respond", Fault: smithy.FaultServer}
}

func (c *cs3S3) set(f func()) { c.mu.Lock(); defer c.mu.Unlock(); f() }

func (c *cs3S3) PutObject(ctx context.Context, in *s3.PutObjectInput, o ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	c.mu.Lock()
	c.puts++
	fail := c.down || (c.downAfterPuts > 0 && c.puts >= c.downAfterPuts) ||
		(c.failPrefix != "" && strings.HasPrefix(aws.ToString(in.Key), c.failPrefix))
	c.mu.Unlock()
	if fail {
		return nil, cs3Unavailable()
	}
	return c.inner.PutObject(ctx, in, o...)
}

func (c *cs3S3) GetObject(ctx context.Context, in *s3.GetObjectInput, o ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	c.mu.Lock()
	c.reads = append(c.reads, aws.ToString(in.Key))
	down, gone := c.down, c.gone[aws.ToString(in.Key)]
	c.mu.Unlock()
	switch {
	case down:
		return nil, cs3Unavailable()
	case gone:
		return nil, &types.NoSuchKey{Message: aws.String("The specified key does not exist.")}
	}
	return c.inner.GetObject(ctx, in, o...)
}

func (c *cs3S3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, o ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	c.mu.Lock()
	down, gone := c.down, c.gone[aws.ToString(in.Key)]
	c.mu.Unlock()
	switch {
	case down:
		return nil, cs3Unavailable()
	case gone:
		return nil, &types.NotFound{Message: aws.String("Not Found")}
	}
	return c.inner.HeadObject(ctx, in, o...)
}

// readsUnder lists the keys read since the last resetReads that start with prefix.
func (c *cs3S3) readsUnder(prefix string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, k := range c.reads {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	return out
}

func (c *cs3S3) resetReads() { c.set(func() { c.reads = nil }) }

// cs3Lambda is the Lambda client of the engine, refusing the code update of the functions in refuse with
// the given error (what Lambda answers when it cannot read the object from S3).
type cs3Lambda struct {
	awsapi.Lambda
	mu     *sync.Mutex
	refuse map[string]error // by AWS function name
}

func (l cs3Lambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	l.mu.Lock()
	err := l.refuse[aws.ToString(in.FunctionName)]
	l.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return l.Lambda.UpdateFunctionCode(ctx, in, o...)
}

// cs3S3CannotRead is what Lambda answers when the object it must read from S3 cannot be read.
func cs3S3CannotRead() error {
	return &lambdatypes.InvalidParameterValueException{Message: aws.String("Error occurred while GetObject. S3 Error Code: ServiceUnavailable. S3 Error Message: Please reduce your request rate.")}
}

// cs3Env is an env whose package store and baseline go through the faulty S3.
func cs3Env(t *testing.T) (*env, *cs3S3) {
	t.Helper()
	e := newEnv(t)
	w := &cs3S3{inner: e.s3, gone: map[string]bool{}}
	e.pkgs = pkgstore.New(w, rBucket)
	e.bl = baseline.NewS3(w, rBucket)
	return e, w
}

// cs3Deps is the deps of a deploy whose Lambda refuses the code update of the functions in refuse.
func (e *env) cs3Deps(refuse map[string]error) (Deps, *sync.Mutex) {
	d := e.cbvDeps(cs3Traffic())
	mu := &sync.Mutex{}
	d.Clients.Lambda = cs3Lambda{Lambda: d.Clients.Lambda, mu: mu, refuse: refuse}
	return d, mu
}

// cs3Traffic is CloudWatch with real traffic and no errors: the validation decides with data, not blind.
func cs3Traffic() *cbvMetrics { return cbvTraffic(0) }

// cs3Package is what prepare builds for the given functions: the manifest (with its hash and ZIP keys) and the
// ZIPs, not uploaded.
func (e *env) cs3Package(base *int64, fns ...pkgFn) (model.Manifest, map[string][]byte) {
	e.t.Helper()
	m := model.Manifest{Version: model.ManifestVersion, Service: rService, Stage: rStage, Account: rAccount, Region: rRegion,
		Functions: map[string]model.ManifestFunction{}, BaseGeneration: base}
	zips := map[string][]byte{}
	for _, f := range fns {
		zips[f.key] = []byte(f.code)
		m.Functions[f.key] = model.ManifestFunction{Name: rService + "-" + rStage + "-" + f.key, ZipSHA256: pkgstore.SHA256Hex(zips[f.key]), Config: baseConfig()}
	}
	h, err := pkgstore.ComputeHash(m)
	if err != nil {
		e.t.Fatal(err)
	}
	m.Hash = h
	for k, f := range m.Functions {
		f.ZipKey = pkgstore.ZipKey(rService, rStage, h, k)
		m.Functions[k] = f
	}
	return m, zips
}

// cs3Snapshot is what a failed deploy must leave alone.
type cs3Snapshot struct {
	state     model.State
	rows      int
	objects   int
	mutations int
}

func (e *env) cs3Snapshot(t *testing.T) cs3Snapshot {
	t.Helper()
	return cs3Snapshot{state: e.state(t), rows: e.ddb.Len(), objects: e.s3.ObjectCount(rBucket), mutations: e.mutations()}
}

// requireSame checks that nothing changed in AWS, STATE, the ledger or the bucket since the snapshot.
func (s cs3Snapshot) requireSame(t *testing.T, e *env, what string) {
	t.Helper()
	if now := e.cs3Snapshot(t); !reflect.DeepEqual(now.state, s.state) || now.rows != s.rows || now.mutations != s.mutations || now.objects != s.objects {
		t.Fatalf("%s: something changed\n before: %+v\n after:  %+v", what, s, now)
	}
}

// cs3RequireAliases checks the version each function's alias serves, by function key.
func (e *env) cs3RequireAliases(t *testing.T, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got := e.aliasVersion(t, k); got != v {
			t.Fatalf("the alias of %s serves %q, want %q", k, got, v)
		}
	}
}

// cs3LatestCode is the code hash of $LATEST of a function as the fake of Lambda reports it.
func (e *env) cs3LatestCode(t *testing.T, key string) string {
	t.Helper()
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names[key])})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.Configuration.CodeSha256)
}

// cs3RequireFreeAt checks STATE is AVAILABLE with no active operation and no lease at generation gen.
func (e *env) cs3RequireFreeAt(t *testing.T, gen int64) {
	t.Helper()
	st := e.state(t)
	if st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.Generation != gen || st.LeaseOwner != "" {
		t.Fatalf("STATE = %+v, want AVAILABLE with no active operation and no lease at generation %d", st, gen)
	}
}

// CH-02.1: S3 does not respond when `prepare` uploads the package. Nothing is uploaded (an upload that died
// half way leaves ZIPs but never the manifest, which goes last), so the deploy of that package never starts: it
// is refused as an unusable package before any AWS call, row or lease. When S3 is back the same `prepare` goes
// through (the conditional writes make the re-upload idempotent: the ZIP that got there is not written twice)
// and the deploy proceeds.
func TestChaos_CH02_1_S3DownAtPrepareUploadsNothingAndTheDeployNeverStarts(t *testing.T) {
	e, w := cs3Env(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	m, zips := e.cs3Package(i64(1), pkgFn{key: "a", code: "code-a2"})
	before := e.cs3Snapshot(t)
	zipKey, manifestKey := m.Functions["a"].ZipKey, pkgstore.ManifestKey(rService, rStage, m.Hash)

	// S3 does not respond at all: nothing is uploaded.
	w.set(func() { w.down = true })
	if _, err := e.pkgs.Upload(t.Context(), m, zips); err == nil {
		t.Fatal("the upload to a dead S3 succeeded")
	}
	before.requireSame(t, e, "prepare against a dead S3")

	// The deploy of that package never starts: PackageError, no operation, no lease, no AWS call.
	in := e.execInput(m.Hash, "x1")
	in.RequestID = "req-1"
	rep, err := Deploy(t.Context(), e.cs3DepsOK(), in)
	var pe *PackageError
	if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable || rep.Result != string(model.OpFailed) || rep.ExitCode != ExitFailed || rep.OperationID != "" {
		t.Fatalf("err = %v, report = %+v, want a PackageError (ARTIFACT_UNAVAILABLE), FAILED, exit code %d, no operation", err, rep, ExitFailed)
	}
	before.requireSame(t, e, "a deploy of a package that was never uploaded")

	// S3 dies half way through the upload: the ZIP got there, the manifest did not.
	w.set(func() { w.down, w.puts, w.downAfterPuts = false, 0, 2 })
	if _, err := e.pkgs.Upload(t.Context(), m, zips); err == nil {
		t.Fatal("the upload that lost S3 before the manifest succeeded")
	}
	if n := len(e.s3.Versions(rBucket, zipKey)); n != 1 {
		t.Fatalf("ZIP versions = %d, want the one that got there", n)
	}
	if n := len(e.s3.Versions(rBucket, manifestKey)); n != 0 {
		t.Fatalf("a manifest was written (%d): the package would look complete", n)
	}
	_, err = e.pkgs.Verify(t.Context(), rService, rStage, rAccount, rRegion, m.Hash)
	if !errors.Is(err, pkgstore.ErrPackageIncomplete) {
		t.Fatalf("verify of the half uploaded package: %v, want ErrPackageIncomplete", err)
	}
	rep, err = Deploy(t.Context(), e.cs3DepsOK(), in)
	if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable || !errors.Is(err, pkgstore.ErrPackageIncomplete) || rep.OperationID != "" {
		t.Fatalf("deploy of the half uploaded package: err = %v, report = %+v", err, rep)
	}
	if s := e.cs3Snapshot(t); s.state.Generation != before.state.Generation || s.rows != before.rows || s.mutations != before.mutations {
		t.Fatalf("the half uploaded package changed AWS or STATE: %+v -> %+v", before, s)
	}

	// S3 is back: the same prepare completes (the key is content-addressed and the write conditional: the
	// ZIP is not written again) and the deploy that failed before now proceeds.
	w.set(func() { w.downAfterPuts = 0 })
	if _, err := e.pkgs.Upload(t.Context(), m, zips); err != nil {
		t.Fatalf("the upload once S3 is back: %v", err)
	}
	if n := len(e.s3.Versions(rBucket, zipKey)); n != 1 {
		t.Fatalf("ZIP versions = %d after the second upload, want 1 (If-None-Match: *)", n)
	}
	rep, err = Deploy(t.Context(), e.cs3DepsOK(), withRequest(e.execInput(m.Hash, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy once S3 is back: %v, %+v", err, rep)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "2"})
	e.cs3RequireFreeAt(t, 2)
}

// cs3DepsOK is the deps of a deploy that refuses nothing.
func (e *env) cs3DepsOK() Deps {
	d, _ := e.cs3Deps(nil)
	return d
}

// cs3TwoFunctionService is a service of two functions, a and b, at generation 1, and the hash of a package with new
// code for both.
func cs3TwoFunctionService(t *testing.T) (*env, *cs3S3, string) {
	t.Helper()
	e, w := cs3Env(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	return e, w, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
}

// CH-02.2: S3 does not respond in the middle of the deploy. Lambda cannot read the code of the second function and
// refuses the call: that step is FAILED and the traffic goes back to the previous version by itself (ROLLED_BACK,
// exit 3, the service free at generation + 1 with a baseline that serves the previous versions). The code in $LATEST
// of the function that was already updated and its published version are NOT reverted, as the annex says. When S3
// is back, a new run deploys.
func TestChaos_CH02_2_LambdaCannotReadTheCodeMidDeployTrafficGoesBackBySelf(t *testing.T) {
	e, _, h := cs3TwoFunctionService(t)
	before := e.cbvState(t)
	latestBefore := e.cs3LatestCode(t, "a")
	deps, mu := e.cs3Deps(map[string]error{e.names["b"]: cs3S3CannotRead()})
	in := e.execInput(h, "x1")
	in.RequestID = "req-1"

	rep, err := Deploy(t.Context(), deps, in)

	var rb *RolledBackError
	if !errors.As(err, &rb) || rep.Result != string(model.OpRolledBack) || rep.ExitCode != ExitNotDeployed {
		t.Fatalf("err = %v, report = %+v, want ROLLED_BACK with exit code 3", err, rep)
	}
	// The scenario has teeth: a got the new version before b failed.
	if e.lam.CallCount("UpdateAlias") < 3 {
		t.Fatalf("UpdateAlias was called %d times: the first function never got traffic, so the test proves nothing", e.lam.CallCount("UpdateAlias"))
	}
	var failed []model.Step
	for _, r := range e.steps(t, rep.OperationID) {
		if r.Status == model.StepFailed {
			failed = append(failed, r)
		}
	}
	if len(failed) != 1 || failed[0].Kind != model.StepUpdateCode || failed[0].Function != e.names["b"] {
		t.Fatalf("failed steps = %+v, want exactly the UPDATE_CODE of b", failed)
	}
	// The traffic is back on the previous version, for both functions.
	e.cs3RequireAliases(t, map[string]string{"a": "1", "b": "1"})
	for _, k := range []string{"a", "b"} {
		out, gerr := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[k]), Name: aws.String("live")})
		if gerr != nil || (out.RoutingConfig != nil && len(out.RoutingConfig.AdditionalVersionWeights) > 0) {
			t.Fatalf("the alias of %s still splits traffic: %+v (%v)", k, out.RoutingConfig, gerr)
		}
	}
	// Not reverted: the code of $LATEST and the version published for a stay (nobody undoes them).
	if got := e.cs3LatestCode(t, "a"); got == latestBefore {
		t.Fatal("the code of $LATEST of a was reverted; the annex says it is not")
	}
	if vs := e.versionsOf(t, "a"); !reflect.DeepEqual(vs, []string{"1", "2"}) {
		t.Fatalf("versions of a = %v, want [1 2]: the published version stays", vs)
	}
	if vs := e.versionsOf(t, "b"); !reflect.DeepEqual(vs, []string{"1"}) {
		t.Fatalf("versions of b = %v, want [1]: nothing was published for the function whose code could not be read", vs)
	}
	after := e.cbvState(t)
	requireFree(t, after, before.generation+1)
	e.requireBaselineServes(t, after, "1")
	if st := e.state(t); st.LeaseOwner != "" {
		t.Fatalf("the lease is still held: %+v", st)
	}

	// S3 is back. DIVERGES from Annex A CH02.2: the annex says nothing has to be done but re-running when S3 is
	// back. The rollback closed generation 1 -> 2, and the package of the re-run is the same one (prepare gives
	// the same hash for the same code and keeps the base generation of the first upload), so it is refused as
	// stale before anything is touched: the person has to change the code (a new package) or `reauthorize`.
	mu.Lock()
	deps.Clients.Lambda.(cs3Lambda).refuse[e.names["b"]] = nil
	mu.Unlock()
	mutations := e.mutations()
	rep, err = Deploy(t.Context(), deps, withRequest(e.execInput(h, "x2"), "req-2"))
	if !errors.Is(err, planner.ErrStalePackage) || rep.ExitCode == ExitOK {
		t.Fatalf("the re-run of the same package: %v, %+v, want ErrStalePackage and a non-zero exit code", err, rep)
	}
	e.requireNoWrite(t, mutations, "the re-run of a stale package")
	requireFree(t, e.cbvState(t), before.generation+1)
	// A package prepared against the new generation (new code) deploys.
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"}, pkgFn{key: "b", code: "code-b3"})
	rep, err = Deploy(t.Context(), deps, withRequest(e.execInput(h2, "x3"), "req-3"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the deploy of a package prepared after the rollback: %v, %+v", err, rep)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "3", "b": "2"})
}

// CH-02.2, the first function: Lambda cannot read the code of the very first step. Nothing was applied, so the
// operation closes FAILED (VERIFIED_NOT_APPLIED, exit 1) and the service is free with generation, baseline and
// traffic untouched; a plain re-run deploys when S3 is back.
func TestChaos_CH02_2_LambdaCannotReadTheCodeOfTheFirstStepLeavesTheServiceFree(t *testing.T) {
	e, _, h := cs3TwoFunctionService(t)
	before := e.cbvState(t)
	deps, mu := e.cs3Deps(map[string]error{e.names["a"]: cs3S3CannotRead()})

	rep, err := Deploy(t.Context(), deps, withRequest(e.execInput(h, "x1"), "req-1"))

	e.requireFailedFreeWithoutChange(t, before, rep, err)
	if rep.FailedStep != 1 {
		t.Fatalf("failed step = %d, want 1 (the code update)", rep.FailedStep)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "1", "b": "1"})
	if vs := e.versionsOf(t, "a"); !reflect.DeepEqual(vs, []string{"1"}) {
		t.Fatalf("versions of a = %v, want [1]", vs)
	}
	e.requireBaselineServes(t, e.cbvState(t), "1")

	mu.Lock()
	deps.Clients.Lambda.(cs3Lambda).refuse[e.names["a"]] = nil
	mu.Unlock()
	rep, err = Deploy(t.Context(), deps, withRequest(e.execInput(h, "x2"), "req-2"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("the re-run once S3 is back: %v, %+v", err, rep)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "2", "b": "2"})
}

// CH-02.2, a Lambda that answers with a server error instead of a clean refusal (a 5xx while S3 is down). Lambda
// might have applied the call, so the engine asks AWS what is applied; that is the engine's doing and not a person's.
// What is pinned here is where the service ends up in each case.
//
// DIVERGES from Annex A CH02.2: the annex says the traffic goes back by itself and nothing has to be done ("Sola").
// With a clean refusal (the tests above) that is what happens. With a 5xx on the FIRST code update, nothing applied
// and nothing to undo, the operation is BLOCKED (CHECK_FAILED, exit 2) and the service stays blocked until a person
// runs `resume` or `rollback`; with a 5xx on a later function it rolls back by itself, as the annex says.
func TestChaos_CH02_2_LambdaServerErrorOnTheFirstCodeUpdateBlocksTheService(t *testing.T) {
	e, _, h := cs3TwoFunctionService(t)
	deps, _ := e.cs3Deps(map[string]error{e.names["a"]: &lambdatypes.ServiceException{Message: aws.String("Service unavailable")}})

	rep, err := Deploy(t.Context(), deps, withRequest(e.execInput(h, "x1"), "req-1"))

	var blocked *BlockedError
	if !errors.As(err, &blocked) || rep.Result != string(model.OpBlocked) || rep.Reason != string(model.BlockCheckFailed) || rep.ExitCode != ExitBlocked {
		t.Fatalf("err = %v, report = %+v, want BLOCKED (CHECK_FAILED) with exit code %d", err, rep, ExitBlocked)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "1", "b": "1"})
	if st := e.state(t); st.Availability != model.AvailabilityBlocked || st.ActiveOperationID != rep.OperationID {
		t.Fatalf("STATE = %+v, want BLOCKED on the operation", st)
	}
}

// CH-02.2, our own S3 call: the baseline of the new state is written to S3 when the deploy closes, and S3 stops
// responding for it. Nothing is closed without its baseline (the next rollback would have nothing to go back to):
// the operation is BLOCKED (AWS_ERROR, exit 2), STATE keeps its generation and its old baseline, the traffic is what
// the deploy decided, and a `resume` that finds S3 back finishes the close.
//
// The annex has no row for this call (it only says Lambda cannot read the code). It is pinned because it is the other
// way S3 failing mid deploy reaches the service, and it asks for one click, not none.
func TestChaos_CH02_2_S3DownWhenTheDeployWritesItsBaselineBlocksUntilResume(t *testing.T) {
	e, w, h := cs3TwoFunctionService(t)
	before := e.cbvState(t)
	w.set(func() { w.failPrefix = "baselines/" })

	rep, err := Deploy(t.Context(), e.cs3DepsOK(), withRequest(e.execInput(h, "x1"), "req-1"))

	var blocked *BlockedError
	if !errors.As(err, &blocked) || rep.Result != string(model.OpBlocked) || rep.Reason != string(model.BlockAWSError) || rep.ExitCode != ExitBlocked {
		t.Fatalf("err = %v, report = %+v, want BLOCKED (AWS_ERROR) with exit code %d", err, rep, ExitBlocked)
	}
	if !strings.Contains(err.Error(), "write the baseline of generation 2") {
		t.Fatalf("err = %v, want the failure to write the baseline as the cause", err)
	}
	after := e.cbvState(t)
	if after.availability != model.AvailabilityBlocked || after.activeOp != rep.OperationID || after.generation != before.generation ||
		after.baselineRef != before.baselineRef || after.baselineSHA != before.baselineSHA {
		t.Fatalf("STATE = %+v, want BLOCKED on the operation with the generation and baseline of %+v", after, before)
	}
	e.cs3RequireAliases(t, map[string]string{"a": "2", "b": "2"})

	// S3 is back: resume (another run, once the lease of the first one is gone) finishes the close.
	w.set(func() { w.failPrefix = "" })
	e.clk.Advance(store.LeaseDuration + time.Minute)
	in, _ := e.resumeInput(t, h)
	rep, err = Resume(t.Context(), e.cs3DepsOK(), in)
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.ClosedGeneration != before.generation+1 {
		t.Fatalf("resume once S3 is back: %v, %+v", err, rep)
	}
	done := e.cbvState(t)
	requireFree(t, done, before.generation+1)
	e.requireBaselineServes(t, done, "2")
	e.cs3RequireAliases(t, map[string]string{"a": "2", "b": "2"})
}

// CH-02.3: the package disappears or changes after prepare (a lifecycle rule, somebody overwrites it) while a deploy
// is stopped half way. Continuing is not possible: `resume` verifies the package first and refuses it
// (ARTIFACT_UNAVAILABLE) before it takes the turn, writes a row or calls AWS; whatever way the package is broken
// (a ZIP overwritten, a ZIP gone, the manifest gone) the stopped operation stays exactly as it was. Rolling back is
// possible and does not need the package: it reads no key under packages/ and puts the traffic back.
func TestChaos_CH02_3_PackageGoneOrChangedResumeRefusedRollbackDoesNotNeedIt(t *testing.T) {
	e, w, h := cs3TwoFunctionService(t)
	// The deploy stops half way: both functions are on the new version and the close could not write its baseline.
	w.set(func() { w.failPrefix = "baselines/" })
	rep, _ := Deploy(t.Context(), e.cs3DepsOK(), withRequest(e.execInput(h, "x1"), "req-1"))
	w.set(func() { w.failPrefix = "" })
	if rep.Result != string(model.OpBlocked) {
		t.Fatalf("setup: %+v", rep)
	}
	e.clk.Advance(store.LeaseDuration + time.Minute)
	// The scenario has teeth: the traffic is on the new version and a rollback has something to put back.
	e.cs3RequireAliases(t, map[string]string{"a": "2", "b": "2"})
	zipA, zipB := pkgstore.ZipKey(rService, rStage, h, "a"), pkgstore.ZipKey(rService, rStage, h, "b")
	opID := rep.OperationID
	before, steps := e.cs3Snapshot(t), len(e.steps(t, opID))

	for _, tc := range []struct {
		name   string
		break_ func()
		want   error
	}{
		{"a ZIP is overwritten", func() {
			if _, err := e.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: aws.String(rBucket), Key: aws.String(zipB), Body: strings.NewReader("evil")}); err != nil {
				t.Fatal(err)
			}
		}, pkgstore.ErrZipTampered},
		{"a ZIP is gone", func() { w.set(func() { w.gone[zipA] = true }) }, pkgstore.ErrZipMissing},
		{"the manifest is gone", func() { w.set(func() { w.gone[pkgstore.ManifestKey(rService, rStage, h)] = true }) }, pkgstore.ErrPackageIncomplete},
	} {
		tc.break_()
		in, _ := e.resumeInput(t, h)
		rr, err := Resume(t.Context(), e.cs3DepsOK(), in)
		var pe *PackageError
		if !errors.As(err, &pe) || pe.Reason != model.BlockArtifactUnavailable || !errors.Is(err, tc.want) {
			t.Fatalf("%s: err = %v, want a PackageError (ARTIFACT_UNAVAILABLE) caused by %v", tc.name, err, tc.want)
		}
		if rr.Result != string(model.OpFailed) || rr.ExitCode != ExitFailed {
			t.Fatalf("%s: report = %+v", tc.name, rr)
		}
		before.requireSame(t, e, "resume of a broken package ("+tc.name+")")
		if n := len(e.steps(t, opID)); n != steps {
			t.Fatalf("%s: the ledger has %d steps, want %d", tc.name, n, steps)
		}
	}
	// Prevention, as the annex says: the bucket is versioned, so the ZIP that prepare uploaded is still there.
	if vs := e.s3.Versions(rBucket, zipB); len(vs) != 2 || string(vs[0].Body) != "code-b2" {
		t.Fatalf("versions of the overwritten ZIP = %d, want the original and the overwrite", len(vs))
	}

	// Rolling back needs no package: the baseline is enough.
	w.resetReads()
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	rb, err := recover.Rollback(t.Context(), recover.RollbackDeps{
		Store: e.store, Baseline: e.bl, GitHub: gh,
		Clients: recover.RollbackClients{Lambda: e.lam, Invoker: e.lam, Metrics: cs3Traffic(), Aliases: stubAliases{}, Lifecycle: stubLister{}},
		Sleep:   e.clk.Sleep,
	}, recover.RollbackInput{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: resumeOwner(t)})
	if err != nil || rb.Status != model.OpRolledBack {
		t.Fatalf("rollback with a broken package: %v, %+v", err, rb)
	}
	if reads := w.readsUnder("packages/"); len(reads) != 0 {
		t.Fatalf("rollback read the package: %v", reads)
	}
	if len(w.readsUnder("baselines/")) == 0 {
		t.Fatal("rollback read no baseline: the test proves nothing about what it needs")
	}
	e.cs3RequireAliases(t, map[string]string{"a": "1", "b": "1"})
	e.cs3RequireFreeAt(t, before.state.Generation+1)
	e.requireBaselineServes(t, e.cbvState(t), "1")
}
