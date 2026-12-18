package run

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/runtime"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	rService = "svc"
	rStage   = "dev"
	rAccount = "123456789012"
	rRegion  = "us-east-1"
	rTable   = "recovery"
	rBucket  = "pkg-bucket"
	rSecret  = "S3CR3T-run-do-not-leak"
	// rSHA is a valid GITHUB_SHA for Op.ReleaseSHA (contract-14).
	rSHA = "0123456789abcdef0123456789abcdef01234567"
)

var rPK = model.PartitionKey(rAccount, rRegion, rService, rStage)

// vclock is a virtual clock: Sleep advances it and returns at once, so no test
// waits. The Store uses the same clock.
//
// The lease renewer does NOT sleep through Sleep (Deps.RenewSleep is renewSleep):
// it waits for the virtual time to pass and never moves it. Advance keeps it in
// step: before the clock moves it waits until every renewer it knows is parked
// (one that is in the middle of a renewal finishes it first, so the time that
// passes while it works is not lost to it), and after the clock moves it does not
// return until every renewer that fell due has renewed (or stopped). A virtual
// minute therefore always has its renewal, however loaded the machine is, which
// is what the real renewer guarantees in real time.
type vclock struct {
	mu        sync.Mutex
	t         time.Time
	sleeps    []time.Duration // every Sleep, in order
	renewers  map[context.Context]*renewState
	starting  int           // renewers started (renewerStarting) that have not parked yet
	renewGate time.Duration // bound of every real-time wait for a renewer (0: renewGateTimeout)
}

// renewState is one renewer, known from its first wait on.
type renewState struct {
	parked *renewWait    // nil while it is renewing
	rearm  chan struct{} // closed when it parks again after being woken
	stuck  bool          // it did not answer in time: Advance does not wait for it until it parks again
}

// renewWait is one renewer's wait: due is closed when the clock reaches target.
type renewWait struct {
	target time.Time
	due    chan struct{}
}

// renewGateTimeout bounds the wait of Advance for a renewer that is stuck (a test that hangs
// its renewal on purpose): real time, only paid by such a test.
const renewGateTimeout = 2 * time.Second

func newVClock() *vclock { return &vclock{t: time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)} }

func (c *vclock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *vclock) gate() time.Duration {
	if c.renewGate > 0 {
		return c.renewGate
	}
	return renewGateTimeout
}

// renewerStarting is Deps.RenewerStarting in the tests: a renewer will park soon, and the clock must not move before it has.
func (c *vclock) renewerStarting() { c.mu.Lock(); c.starting++; c.mu.Unlock() }

// settle waits until every live renewer is parked: one that is renewing, or that has not parked for the first time, is let finish.
func (c *vclock) settle() {
	deadline := time.Now().Add(c.gate())
	for {
		c.mu.Lock()
		busy := c.starting > 0
		if busy && time.Now().After(deadline) {
			c.starting = 0 // it never came (the run ended before): stop waiting for it
		}
		for ctx, st := range c.renewers {
			if ctx.Err() != nil {
				delete(c.renewers, ctx)
				continue
			}
			if st.parked == nil && !st.stuck {
				busy = true
				if time.Now().After(deadline) {
					st.stuck = true
				}
			}
		}
		c.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(20 * time.Microsecond)
	}
}

// Advance moves the clock and waits for the renewers that fell due to renew.
func (c *vclock) Advance(d time.Duration) {
	c.settle()
	c.mu.Lock()
	c.t = c.t.Add(d)
	type woken struct {
		ctx   context.Context
		st    *renewState
		rearm chan struct{}
	}
	var ws []woken
	for ctx, st := range c.renewers {
		if st.parked == nil || st.parked.target.After(c.t) {
			continue
		}
		st.rearm = make(chan struct{})
		ws = append(ws, woken{ctx, st, st.rearm})
		close(st.parked.due)
		st.parked = nil
	}
	c.mu.Unlock()
	for _, w := range ws {
		select {
		case <-w.rearm: // it renewed and is waiting again
		case <-w.ctx.Done(): // it was stopped
		case <-time.After(c.gate()):
			c.mu.Lock()
			w.st.stuck = true
			c.mu.Unlock()
		}
	}
}

func (c *vclock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.sleeps = append(c.sleeps, d)
	c.mu.Unlock()
	c.Advance(d)
	return nil
}

// parked reports whether a renewer is waiting for the virtual time to pass.
func (c *vclock) parked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for ctx, st := range c.renewers {
		if st.parked != nil && ctx.Err() == nil {
			return true
		}
	}
	return false
}

// waitParked waits, in real time (bounded), until a renewer is parked in its sleep. The renewer starts in its own goroutine:
// a clock moved before it parked would be moved past the minute it is going to wait for, and it would never fall due.
func (c *vclock) waitParked(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !c.parked(); {
		if time.Now().After(deadline) {
			t.Fatal("no lease renewer is waiting on the virtual clock")
		}
		time.Sleep(50 * time.Microsecond)
	}
}

// advanceUntil moves the clock step by step, each time with the renewer parked (so every step reaches it), until cond holds.
// It is bounded by real time, not by a number of steps; cond also holds when the renewer ended (it canceled the work).
func (c *vclock) advanceUntil(t *testing.T, step time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not happen after the clock moved %s", what, c.Now().Sub(newVClock().t))
		}
		for !c.parked() && !cond() && time.Now().Before(deadline) {
			time.Sleep(50 * time.Microsecond)
		}
		if cond() {
			return
		}
		c.Advance(step)
	}
}

// renewSleep is Deps.RenewSleep in the tests: it returns when the virtual clock has moved d.
func (c *vclock) renewSleep(ctx context.Context, d time.Duration) error {
	w := &renewWait{due: make(chan struct{})}
	c.mu.Lock()
	if c.renewers == nil {
		c.renewers = map[context.Context]*renewState{}
	}
	st := c.renewers[ctx]
	if st == nil {
		if c.starting > 0 {
			c.starting--
		}
		if err := ctx.Err(); err != nil { // the run ended before the renewer parked
			c.mu.Unlock()
			return err
		}
		st = &renewState{}
		c.renewers[ctx] = st
	} else if err := ctx.Err(); err != nil {
		delete(c.renewers, ctx)
		c.mu.Unlock()
		return err
	}
	if st.rearm != nil {
		close(st.rearm)
		st.rearm = nil
	}
	st.stuck = false
	w.target = c.t.Add(d)
	st.parked = w
	c.mu.Unlock()
	select {
	case <-w.due:
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.renewers, ctx)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// slept returns a copy of the durations of every Sleep so far.
func (c *vclock) slept() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.sleeps...)
}

// flakyDDB fails UpdateItem and TransactWriteItems on demand (the renewal).
type flakyDDB struct {
	awsapi.DynamoDB
	mu   sync.Mutex
	fail error
	// barrier: the first GetItem of STATE of n callers waits for all of them.
	barrierN, barrierSeen int
	barrierOpen           chan struct{}
	barrierDone           bool
	// after is called once after the first STATE read returns.
	after func()
	lose  int
	// updates counts the UpdateItem calls that reach the fake: the lease renewals.
	updates atomic.Int64
	// dead is a killed process: no write reaches the table any more (every write answers store.ErrLeaseLost, which nothing retries).
	dead atomic.Bool
	// afterWrite, when set, sees every transaction that was applied (a test that kills the process right after a row changed).
	afterWrite func(*dynamodb.TransactWriteItemsInput)
}

var errKilled = fmt.Errorf("the process was killed: %w", store.ErrLeaseLost)

func (f *flakyDDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if f.dead.Load() {
		return nil, errKilled
	}
	return f.DynamoDB.PutItem(ctx, in, o...)
}

func (f *flakyDDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if f.dead.Load() {
		return nil, errKilled
	}
	return f.DynamoDB.DeleteItem(ctx, in, o...)
}

func (f *flakyDDB) barrier(n int) {
	f.mu.Lock()
	f.barrierN, f.barrierOpen = n, make(chan struct{})
	f.mu.Unlock()
}

func (f *flakyDDB) barrierHit() bool { f.mu.Lock(); defer f.mu.Unlock(); return f.barrierDone }

func (f *flakyDDB) barrierArrivals() int { f.mu.Lock(); defer f.mu.Unlock(); return f.barrierSeen }

// loseTransactAnswers applies the next n transactions and then reports a timeout:
// the write happened and its answer was lost.
func (f *flakyDDB) loseTransactAnswers(n int) { f.mu.Lock(); f.lose = n; f.mu.Unlock() }

func (f *flakyDDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if f.dead.Load() {
		return nil, errKilled
	}
	out, err := f.DynamoDB.TransactWriteItems(ctx, in, o...)
	if err == nil && f.afterWrite != nil {
		f.afterWrite(in)
	}
	f.mu.Lock()
	lose := f.lose > 0 && err == nil
	if lose {
		f.lose--
	}
	f.mu.Unlock()
	if lose {
		return nil, context.DeadlineExceeded
	}
	return out, err
}

func (f *flakyDDB) afterStateRead(fn func()) { f.mu.Lock(); f.after = fn; f.mu.Unlock() }

func (f *flakyDDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	isState := false
	if sk, ok := in.Key["SK"].(*ddbtypes.AttributeValueMemberS); ok && sk.Value == model.SKState {
		isState = true
	}
	// The read happens FIRST and the barrier after it: when the barrier opens every
	// caller already holds the STATE it read, so none can see another one's
	// reservation. (Waiting before the read let the first caller reserve before the
	// second one read, and the second then lost in the pre-check, not in the
	// transaction.)
	out, err := f.DynamoDB.GetItem(ctx, in, o...)
	f.mu.Lock()
	var wait chan struct{}
	if isState && f.barrierOpen != nil && !f.barrierDone {
		f.barrierSeen++
		if f.barrierSeen >= f.barrierN {
			f.barrierDone = true
			close(f.barrierOpen)
		}
		wait = f.barrierOpen
	}
	f.mu.Unlock()
	if wait != nil {
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Second):
			return nil, errors.New("barrier timeout")
		}
	}
	if isState {
		f.mu.Lock()
		after := f.after
		f.after = nil
		f.mu.Unlock()
		if after != nil {
			after()
		}
	}
	return out, err
}

func (f *flakyDDB) setFail(err error) { f.mu.Lock(); f.fail = err; f.mu.Unlock() }
func (f *flakyDDB) failure() error    { f.mu.Lock(); defer f.mu.Unlock(); return f.fail }
func (f *flakyDDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	f.updates.Add(1)
	if f.dead.Load() {
		return nil, errKilled
	}
	if err := f.failure(); err != nil {
		return nil, err
	}
	return f.DynamoDB.UpdateItem(ctx, in, o...)
}

type env struct {
	t     *testing.T
	clk   *vclock
	ddb   *fakeddb.DynamoDB
	flaky *flakyDDB
	store *store.Store
	lam   *fakes.Lambda
	s3    *fakes.S3
	pkgs  *pkgstore.Store
	bl    *baseline.S3Baseline
	// logs is the CloudWatch Logs fake; nil unless a test sets it (then the Clients carry it).
	logs  *fakes.Logs
	names map[string]string // function key -> AWS name
	codes map[string]string // function key -> code deployed by the fixture
	// realSHA makes the observation report the real SHA-256 of the code: the
	// fake Lambda hashes with a toy function, so a function could never be
	// "unchanged" otherwise.
	realSHA bool
	// latestCode, with realSHA, is the code a test says $LATEST of a function holds (key -> code). The fake cannot hash the
	// code it takes from S3, so a test that needs $LATEST to differ from the alias says what it holds.
	latestCode map[string]string
	// published counts the extra versions a test made by hand (publish).
	published int
	// objMark is the number of objects in the bucket when markObjects was called.
	objMark int
}

// refOf is the Ref STATE holds: what every reader passes to baseline.Get (contract-13).
func refOf(st model.State) baseline.Ref {
	return baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256}
}

// markObjects remembers how many objects the bucket holds. The baseline key is content-addressed
// and cannot be computed in advance, so "no baseline was written" is "no new object since the mark".
func (e *env) markObjects() { e.objMark = e.s3.ObjectCount(rBucket) }

// requireNoNewObjects fails when the bucket holds more objects than at markObjects.
func (e *env) requireNoNewObjects(t *testing.T, what string) {
	t.Helper()
	if n := e.s3.ObjectCount(rBucket); n != e.objMark {
		t.Fatalf("%s: the bucket holds %d object(s), want %d (a baseline was written)", what, n, e.objMark)
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, clk: newVClock(), names: map[string]string{}, codes: map[string]string{}}
	e.ddb = fakeddb.NewDynamoDB(rTable)
	e.flaky = &flakyDDB{DynamoDB: e.ddb}
	st, err := store.New(e.flaky, rTable, store.WithClock(e.clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	e.store = st
	e.lam = fakes.NewLambda(e.clk.Now)
	e.lam.SetUpdateSettleReads(0) // seeders update and publish back to back; not about the InProgress window
	e.s3 = fakes.NewS3(e.clk.Now)
	e.s3.CreateBucket(rBucket, true)
	e.pkgs = pkgstore.New(e.s3, rBucket)
	e.bl = baseline.NewS3(e.s3, rBucket)
	return e
}

// serverlessFn creates a function as Serverless left it (code in $LATEST, no
// version, no alias).
func (e *env) serverlessFn(key, code string) {
	e.t.Helper()
	name := rService + "-" + rStage + "-" + key
	e.names[key], e.codes[key] = name, code
	_, err := e.lam.CreateFunction(e.t.Context(), &lambda.CreateFunctionInput{
		Architectures: []lambdatypes.Architecture{lambdatypes.ArchitectureArm64},
		FunctionName:  aws.String(name), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Code:        &lambdatypes.FunctionCode{ZipFile: []byte(code)},
		Environment: &lambdatypes.Environment{Variables: map[string]string{"API_KEY": rSecret}},
	})
	if err != nil {
		e.t.Fatalf("CreateFunction: %v", err)
	}
}

func (e *env) targets() []observe.Target {
	var out []observe.Target
	for k, n := range e.names {
		out = append(out, observe.Target{Key: k, Name: n})
	}
	return out
}

func (e *env) owner(id string) store.Owner {
	o, err := store.NewOwner(4821, 1, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return o
}

// onboard registers the service (STATE, baseline 1) for the functions created so far.
func (e *env) onboard() {
	e.t.Helper()
	_, err := Onboard(e.t.Context(), OnboardDeps{Store: e.store, Lambda: e.lam, CFN: fakes.NewCloudFormation(), Baseline: e.bl}, OnboardInput{
		PK: rPK, Service: rService, Stage: rStage, Alias: "live", Functions: e.targets(), Owner: "onb", RunID: "1/1", ReleaseSHA: rSHA,
	})
	if err != nil {
		e.t.Fatalf("onboard: %v", err)
	}
}

// pkgFn describes one function of a package.
type pkgFn struct {
	key, code string
	config    map[string]model.ManifestField
}

func set(v any) model.ManifestField { return model.ManifestField{Action: model.FieldSet, Value: v} }

// baseConfig is the desired configuration that matches serverlessFn.
func baseConfig() map[string]model.ManifestField {
	return map[string]model.ManifestField{
		"alias": set("live"), "runtime": set("provided.al2023"), "role": set("arn:aws:iam::123:role/r"),
		"timeout": set(10), "memorySize": set(128), "architectures": set([]string{"arm64"}),
	}
}

// uploadPkg prepares a package (what prepare does) and returns its hash.
func (e *env) uploadPkg(base *int64, fns ...pkgFn) string {
	e.t.Helper()
	m := model.Manifest{Version: model.ManifestVersion, Service: rService, Stage: rStage, Account: rAccount, Region: rRegion,
		Functions: map[string]model.ManifestFunction{}, BaseGeneration: base}
	zips := map[string][]byte{}
	for _, f := range fns {
		cfg := f.config
		if cfg == nil {
			cfg = baseConfig()
		}
		zips[f.key] = []byte(f.code)
		m.Functions[f.key] = model.ManifestFunction{Name: rService + "-" + rStage + "-" + f.key, ZipSHA256: pkgstore.SHA256Hex(zips[f.key]), Config: cfg}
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
	if _, err := e.pkgs.Upload(e.t.Context(), m, zips); err != nil {
		e.t.Fatalf("upload: %v", err)
	}
	return h
}

func (e *env) deps() Deps {
	return Deps{
		Store: e.store, Packages: e.pkgs, Bucket: rBucket, Baseline: e.bl, CFN: fakes.NewCloudFormation(),
		Clients: e.allClients(), Sleep: e.clk.Sleep, RenewSleep: e.clk.renewSleep, RenewerStarting: e.clk.renewerStarting, Observe: e.observe,
	}
}

// observe is the real L1 plus the version-level defaults the fake does not
// report. Latest is the REAL $LATEST of the fake (independent of Published), so
// a test can change it with setLatestConfig, as someone in the console would.
func (e *env) observe(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
	return e.observeOn(ctx, e.lam, aliasName, targets)
}

func (e *env) observeOn(ctx context.Context, r awsapi.LambdaReader, aliasName string, targets []observe.Target) (model.Snapshot, error) {
	snap, err := observe.Observe(ctx, r, aliasName, targets)
	for k, fs := range snap.Functions {
		if fs.Exists {
			if e.realSHA {
				sum := sha256.Sum256([]byte(e.codes[k]))
				fs.PublishedCodeSHA256 = base64.StdEncoding.EncodeToString(sum[:])
				fs.CodeSHA256 = fs.PublishedCodeSHA256
				if c, ok := e.latestCode[k]; ok {
					latest := sha256.Sum256([]byte(c))
					fs.CodeSHA256 = base64.StdEncoding.EncodeToString(latest[:])
				}
			}
			fs.Latest.EphemeralStorageMB = 512
			if fs.Latest.Tracing == "" {
				fs.Latest.Tracing = "PassThrough"
			}
			if len(fs.Latest.Architectures) == 0 {
				fs.Latest.Architectures = []string{"arm64"} // the fake does not report it
			}
			snap.Functions[k] = fs
		}
	}
	return snap, err
}

// setLatestConfig changes the configuration of $LATEST of the function behind
// name, as a console edit would (the published versions keep theirs).
func (e *env) setLatestConfig(name string, in lambdaUpdate) {
	e.t.Helper()
	in.FunctionName = ptr(name)
	if _, err := e.lam.UpdateFunctionConfiguration(e.t.Context(), &in); err != nil {
		e.t.Fatalf("set $LATEST config of %s: %v", name, err)
	}
}

func (e *env) input(hash string, owner string) Input {
	return Input{Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, PackageHash: hash, Owner: e.owner(owner), RunAttempt: 1, ReleaseSHA: rSHA}
}

func i64(v int64) *int64 { return &v }

type (
	lambdaUpdate      = lambda.UpdateFunctionConfigurationInput
	lambdaPublish     = lambda.PublishVersionInput
	lambdaAliasUpdate = lambda.UpdateAliasInput
)

func ptr[T any](v T) *T { return &v }

// seedService registers the service without Onboard: version and alias live for
// every function, baseline 1 (with real code hashes) and an AVAILABLE STATE at
// generation 1. It makes "unchanged" possible (see realSHA).
func (e *env) seedService() {
	e.t.Helper()
	e.realSHA = true
	ctx := e.t.Context()
	for _, name := range e.names {
		pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
		if err != nil {
			e.t.Fatal(err)
		}
		if _, err := e.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
			e.t.Fatal(err)
		}
	}
	snap, err := e.observe(ctx, "live", e.targets())
	if err != nil {
		e.t.Fatal(err)
	}
	ref, err := e.bl.Put(ctx, rService, rStage, model.OnboardGeneration, snap)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.Do(ctx, store.Create(model.State{
		Key: model.Key{PK: rPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: model.OnboardGeneration,
		BaselineRef: ref.URI, BaselineSHA256: ref.SHA256,
	})); err != nil {
		e.t.Fatal(err)
	}
}

func pkgstoreSHA(b []byte) string { return pkgstore.SHA256Hex(b) }

func pkgWithZip(key string) *pkgstore.VerifiedPackage {
	return &pkgstore.VerifiedPackage{Zips: map[string]pkgstore.VerifiedZip{key: {Key: "k", VersionID: "v1"}}}
}

func newRuntimeSteps() *runtime.Steps { return &runtime.Steps{} }
