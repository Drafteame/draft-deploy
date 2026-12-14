package run

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	cfntypes "github.com/aws/aws-sdk-go-v2/service/cloudformation/types"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"go.opentelemetry.io/otel/codes"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	onbService = "tracehttp"
	onbStage   = "dev"
	onbTable   = "recovery"
	onbBucket  = "recovery-bucket"
	onbSecret  = "S3CR3T-onboard-do-not-leak"
)

var onbPK = model.PartitionKey("123456789012", "us-east-1", onbService, onbStage)

var onbNow = time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)

type onbEnv struct {
	ddb    *fakeddb.DynamoDB
	store  *store.Store
	lam    *fakes.Lambda
	cfn    awsapi.CloudFormation
	s3     *fakes.S3
	bl     *baseline.S3Baseline
	fnames []string
}

// newOnbEnv builds an env whose functions exist as Serverless left them: code
// in $LATEST, no published version, no live alias.
func newOnbEnv(t *testing.T, fns ...string) *onbEnv {
	t.Helper()
	e := &onbEnv{ddb: fakeddb.NewDynamoDB(onbTable), lam: fakes.NewLambda(func() time.Time { return onbNow }), cfn: fakes.NewCloudFormation(), s3: fakes.NewS3(func() time.Time { return onbNow }), fnames: fns}
	e.lam.SetUpdateSettleReads(0) // seeders update and publish back to back; not about the InProgress window
	st, err := store.New(e.ddb, onbTable, store.WithClock(func() time.Time { return onbNow }))
	if err != nil {
		t.Fatal(err)
	}
	e.store = st
	e.s3.CreateBucket(onbBucket, true)
	e.bl = baseline.NewS3(e.s3, onbBucket)
	for _, fn := range fns {
		e.createFn(t, fn, "v1")
	}
	return e
}

func (e *onbEnv) createFn(t *testing.T, name, code string) {
	t.Helper()
	_, err := e.lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name),
		Runtime:      lambdatypes.RuntimeProvidedal2023,
		Handler:      aws.String("bootstrap"),
		Role:         aws.String("arn:aws:iam::123:role/r"),
		MemorySize:   aws.Int32(128),
		Timeout:      aws.Int32(10),
		Code:         &lambdatypes.FunctionCode{ZipFile: []byte(code)},
		Environment:  &lambdatypes.Environment{Variables: map[string]string{"API_KEY": onbSecret}},
		Tags:         map[string]string{"api-key": onbSecret},
	})
	if err != nil {
		t.Fatalf("CreateFunction: %v", err)
	}
}

func (e *onbEnv) deps() OnboardDeps {
	return OnboardDeps{Store: e.store, Lambda: e.lam, CFN: e.cfn, Baseline: e.bl}
}

func (e *onbEnv) input(owner string) OnboardInput {
	targets := make([]observe.Target, len(e.fnames))
	for i, n := range e.fnames {
		targets[i] = observe.Target{Key: n, Name: n}
	}
	return OnboardInput{PK: onbPK, Service: onbService, Stage: onbStage, Alias: "live", Functions: targets, Owner: owner, RunID: "4821/1", ReleaseSHA: rSHA}
}

func (e *onbEnv) lambdaWrites() int {
	n := 0
	for _, m := range []string{"PublishVersion", "CreateAlias", "UpdateAlias", "UpdateFunctionCode", "CreateFunction"} {
		n += e.lam.CallCount(m)
	}
	return n
}

// gateCFN holds every DescribeStacks until n callers have arrived, so that two
// first deploys really are past the "no STATE" read together.
type gateCFN struct {
	awsapi.CloudFormation
	once    sync.Once
	mu      sync.Mutex
	arrived int
	n       int
	open    chan struct{}
}

func newGate(inner awsapi.CloudFormation, n int) *gateCFN {
	return &gateCFN{CloudFormation: inner, n: n, open: make(chan struct{})}
}

func (g *gateCFN) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	g.mu.Lock()
	g.arrived++
	if g.arrived >= g.n {
		g.once.Do(func() { close(g.open) })
	}
	g.mu.Unlock()
	select {
	case <-g.open:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(10 * time.Second):
		return nil, errors.New("gateCFN: the other first deploy never reached the stack check (barrier timeout)")
	}
	return g.CloudFormation.DescribeStacks(ctx, in, opts...)
}

func TestTwoFirstDeploysOneOnboards(t *testing.T) {
	t.Parallel()
	e := newOnbEnv(t, "fn-a", "fn-b")
	e.cfn = newGate(e.cfn, 2)

	var wg sync.WaitGroup
	results := make([]OnboardResult, 2)
	errs := make([]error, 2)
	for i, owner := range []string{"exec-1", "exec-2"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = Onboard(t.Context(), e.deps(), e.input(owner))
		}()
	}
	wg.Wait()

	winners, losers := 0, 0
	for i := range errs {
		switch {
		case errs[i] == nil && results[i].Onboarded:
			winners++
		case errors.Is(errs[i], ErrOnboardBusy):
			losers++
		default:
			t.Fatalf("run %d: result %+v err %v", i, results[i], errs[i])
		}
	}
	if winners != 1 || losers != 1 {
		t.Fatalf("winners=%d losers=%d, want one of each", winners, losers)
	}
	// AWS was touched once per function: the loser never reached it.
	if got := e.lam.CallCount("PublishVersion"); got != 2 {
		t.Fatalf("PublishVersion calls = %d, want 2", got)
	}
	if got := e.lam.CallCount("CreateAlias"); got != 2 {
		t.Fatalf("CreateAlias calls = %d, want 2", got)
	}
	// The key is content-addressed: the object is the one STATE references.
	st, err := e.store.GetState(t.Context(), onbPK)
	if err != nil {
		t.Fatal(err)
	}
	loc, err := baseline.ParseURI(st.BaselineRef)
	if err != nil {
		t.Fatalf("STATE.baselineRef: %v", err)
	}
	if got := len(e.s3.Versions(onbBucket, loc.Key)); got != 1 || loc.Generation != model.OnboardGeneration || loc.SHA256 != st.BaselineSHA256 {
		t.Fatalf("baseline objects at %s = %d, key %+v, STATE sha %s, want 1 object of generation 1 and the STATE hash", loc.Key, got, loc, st.BaselineSHA256)
	}
	e.requireOnboarded(t)
}

// requireOnboarded checks STATE and OP#op-0 as an onboarding leaves them.
func (e *onbEnv) requireOnboarded(t *testing.T) {
	t.Helper()
	st, err := e.store.GetState(t.Context(), onbPK)
	if err != nil {
		t.Fatalf("GetState: %v", err)
	}
	if st.Generation != model.OnboardGeneration || st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.ActiveOperationID != "" {
		t.Fatalf("STATE = %+v, want AVAILABLE, generation 1, no lease, no active op", st)
	}
	if st.LeaseEpoch != 1 || st.BaselineRef == "" || st.BaselineSHA256 == "" {
		t.Fatalf("STATE = %+v, want epoch 1 and a baseline", st)
	}
	op, err := e.store.GetOp(t.Context(), onbPK, "op-0")
	if err != nil {
		t.Fatalf("GetOp op-0: %v", err)
	}
	if op.Kind != model.OpKindOnboard || op.Status != model.OpAdopted || op.BaseGeneration != model.OnboardGeneration || op.ClosedGeneration != model.OnboardGeneration || op.ObservedRef != st.BaselineRef || op.BaselineRef != st.BaselineRef || op.BaselineSHA256 != st.BaselineSHA256 {
		t.Fatalf("op-0 = %+v", op)
	}
}

// R4 (rollback) does not exist yet. This test only checks the content of
// baseline 1 (read with the hash STATE holds) plus a manual restoration of the
// live alias (or deletion of new functions). It does not restore configuration.
func TestFirstDeployRollbackReturnsToServerlessState(t *testing.T) {
	t.Parallel()
	for name, existing := range map[string]bool{"service already on AWS": true, "brand new service": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var e *onbEnv
			if existing {
				e = newOnbEnv(t, "fn-a", "fn-b")
			} else {
				e = newOnbEnv(t)
				e.fnames = []string{"fn-a", "fn-b"}
			}
			before := e.observe(t)
			res, err := Onboard(t.Context(), e.deps(), e.input("exec-1"))
			if err != nil || !res.Onboarded {
				t.Fatalf("Onboard: %+v %v", res, err)
			}
			e.requireOnboarded(t)

			// The first deploy: code v2 published and live (or functions created).
			for _, fn := range e.fnames {
				if existing {
					e.deploy(t, fn, "v2")
				} else {
					e.createFn(t, fn, "v2")
					e.deploy(t, fn, "v2")
				}
			}
			if got := e.observe(t); got.Functions["fn-a"].PublishedCodeSHA256 == before.Functions["fn-a"].CodeSHA256 && existing {
				t.Fatal("the deploy changed nothing: test is not testing a rollback")
			}

			// Rollback: read baseline 1 as STATE says, with its hash, and put AWS back.
			st, err := e.store.GetState(t.Context(), onbPK)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := e.bl.Get(t.Context(), onbService, onbStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
			if err != nil {
				t.Fatalf("baseline.Get: %v", err)
			}
			for key, want := range doc.Snapshot.Functions {
				switch {
				case !want.Exists:
					if _, err := e.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(key)}); err != nil {
						t.Fatalf("delete %s: %v", key, err)
					}
				default:
					if _, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(key), Name: aws.String("live"), FunctionVersion: aws.String(want.Versions[len(want.Versions)-1])}); err != nil {
						t.Fatalf("restore %s: %v", key, err)
					}
				}
			}

			after := e.observe(t)
			for key, b := range doc.Snapshot.Functions {
				a := after.Functions[key]
				if a.Exists != b.Exists || a.AliasName != b.AliasName || a.PublishedCodeSHA256 != b.PublishedCodeSHA256 {
					t.Fatalf("%s after rollback = %+v, baseline = %+v", key, a, b)
				}
			}
			if !existing {
				for _, fn := range e.fnames {
					if after.Functions[fn].Exists {
						t.Fatalf("%s must be gone after rolling back a brand new service", fn)
					}
				}
				return
			}
			// What runs live is what Serverless left: the code of the photo before the alta.
			for _, fn := range e.fnames {
				if got, want := after.Functions[fn].PublishedCodeSHA256, before.Functions[fn].CodeSHA256; got != want {
					t.Fatalf("%s live code = %s, Serverless code = %s", fn, got, want)
				}
			}
		})
	}
}

func (e *onbEnv) observe(t *testing.T) model.Snapshot {
	t.Helper()
	targets := make([]observe.Target, len(e.fnames))
	for i, n := range e.fnames {
		targets[i] = observe.Target{Key: n, Name: n}
	}
	s, err := observe.Observe(t.Context(), e.lam, "live", targets)
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	return s
}

// deploy publishes new code and moves live to it (what a first real deploy does).
func (e *onbEnv) deploy(t *testing.T, fn, code string) {
	t.Helper()
	ctx := t.Context()
	if _, err := e.lam.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fn), ZipFile: []byte(code)}); err != nil {
		t.Fatalf("UpdateFunctionCode: %v", err)
	}
	pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(fn)})
	if err != nil {
		t.Fatalf("PublishVersion: %v", err)
	}
	if _, err := e.lam.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(fn), Name: aws.String("live")}); err != nil {
		_, err = e.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: pub.Version})
		if err != nil {
			t.Fatalf("CreateAlias: %v", err)
		}
		return
	}
	if _, err := e.lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(fn), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatalf("UpdateAlias: %v", err)
	}
}

// The name is the one the PLAN gives S6. M1 has a test with the same name in
// package run_test (stackcheck_test.go); this one is in package run, so both
// compile and `-run` runs both. Do not rename: the ficha asks for this name.
func TestOnboardRefusesWhenStackExists(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(e *onbEnv){
		"derived stack name": func(e *onbEnv) {
			e.cfn.(*fakes.CloudFormation).AddStack(StackName(onbService, onbStage), cfntypes.StackStatusUpdateComplete)
		},
		"stack in a failed state": func(e *onbEnv) {
			e.cfn.(*fakes.CloudFormation).AddStack(StackName(onbService, onbStage), cfntypes.StackStatusDeleteFailed)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rec, ctx := telemetrytest.NewRecorder(t)
			e := newOnbEnv(t, "fn-a")
			setup(e)
			res, err := Onboard(ctx, e.deps(), e.input("exec-1"))
			if !errors.Is(err, ErrStackExists) || res.Onboarded {
				t.Fatalf("res %+v err %v, want ErrStackExists", res, err)
			}
			e.requireUntouched(t)
			s := rec.One(t, telemetry.SpanOnboard)
			s.RequireError(t, telemetry.ClassConflict)
			s.RequireAttr(t, "onboard.stack.checked", true)
			s.RequireAttr(t, "onboard.stack.state", "present")
			if len(s.EventsNamed(telemetry.EventOnboardStackGone)) != 0 {
				t.Fatal("stack_gone must not be emitted when the stack exists")
			}
		})
	}

	t.Run("custom stack found through the function tag", func(t *testing.T) {
		t.Parallel()
		e := newOnbEnv(t)
		_, err := e.lam.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
			FunctionName: aws.String("fn-a"), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
			Role: aws.String("arn:aws:iam::123:role/r"), Code: &lambdatypes.FunctionCode{ZipFile: []byte("v1")},
			Tags: map[string]string{"aws:cloudformation:stack-name": "custom-name-dev"},
		})
		if err != nil {
			t.Fatal(err)
		}
		e.fnames = []string{"fn-a"}
		e.cfn.(*fakes.CloudFormation).AddStack("custom-name-dev", cfntypes.StackStatusCreateComplete)
		_, err = Onboard(t.Context(), e.deps(), e.input("exec-1"))
		var se *StackExistsError
		if !errors.As(err, &se) || se.Function != "fn-a" {
			t.Fatalf("err = %v, want StackExistsError for fn-a", err)
		}
		e.requireUntouched(t)
	})

	t.Run("cannot verify fails closed", func(t *testing.T) {
		t.Parallel()
		rec, ctx := telemetrytest.NewRecorder(t)
		e := newOnbEnv(t, "fn-a")
		e.cfn = &onbFailCFN{CloudFormation: e.cfn}
		_, err := Onboard(ctx, e.deps(), e.input("exec-1"))
		if !errors.Is(err, ErrStackUnverified) {
			t.Fatalf("err = %v", err)
		}
		e.requireUntouched(t)
		rec.One(t, telemetry.SpanOnboard).RequireAttr(t, "onboard.stack.state", "unverified")
	})
}

// requireUntouched: no STATE, no op, no baseline and no Lambda write.
func (e *onbEnv) requireUntouched(t *testing.T) {
	t.Helper()
	if e.ddb.Len() != 0 {
		t.Fatalf("DynamoDB has %d item(s), want none", e.ddb.Len())
	}
	if n := e.lambdaWrites() - e.created(); n != 0 {
		t.Fatalf("%d Lambda write(s) after the setup", n)
	}
	// The baseline key is content-addressed, so it cannot be computed here: no object at all in the bucket.
	if n := e.s3.ObjectCount(onbBucket); n != 0 {
		t.Fatalf("the bucket holds %d object(s), want none (a baseline was written)", n)
	}
}

// created is how many CreateFunction calls the test setup itself made.
func (e *onbEnv) created() int { return e.lam.CallCount("CreateFunction") }

func TestOnboardOfExistingServiceDoesNothing(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newOnbEnv(t, "fn-a")
	if _, err := Onboard(ctx, e.deps(), e.input("exec-1")); err != nil {
		t.Fatal(err)
	}
	writes := e.lambdaWrites()
	res, err := Onboard(ctx, e.deps(), e.input("exec-2"))
	if err != nil || res.Onboarded {
		t.Fatalf("second Onboard: %+v %v, want Onboarded=false", res, err)
	}
	if e.lambdaWrites() != writes {
		t.Fatal("an existing service must not be touched")
	}
	if n := len(rec.Named(telemetry.SpanOnboard)); n != 1 {
		t.Fatalf("recovery.onboard spans = %d, want 1 (only the real onboarding)", n)
	}
}

func TestOnboardKeepsExistingAlias(t *testing.T) {
	t.Parallel()
	e := newOnbEnv(t, "fn-a")
	pub, err := e.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String("fn-a")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String("fn-a"), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
	if _, err := Onboard(t.Context(), e.deps(), e.input("exec-1")); err != nil {
		t.Fatal(err)
	}
	if got := e.lam.CallCount("PublishVersion"); got != 1 {
		t.Fatalf("PublishVersion calls = %d, want only the setup one", got)
	}
	if got := e.lam.CallCount("CreateAlias"); got != 1 {
		t.Fatalf("CreateAlias calls = %d, want only the setup one", got)
	}
}

func TestOnboardTelemetry(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newOnbEnv(t, "fn-a")
	if _, err := Onboard(ctx, e.deps(), e.input("exec-1")); err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanOnboard)
	if s.StatusCode == codes.Error {
		t.Fatal("a successful onboarding must not mark the span as failed")
	}
	s.RequireNoAttr(t, "error.class")
	s.RequireAttr(t, "onboard.stack.checked", true)
	s.RequireAttr(t, "onboard.stack.state", "absent")
	if len(s.EventsNamed(telemetry.EventOnboardStackGone)) != 1 {
		t.Fatal("want one onboard.stack_gone event")
	}
	s.RequireAttr(t, "db.condition_failed", false)
	s.RequireAttr(t, "db.own_write", false)
	s.RequireAttr(t, "db.transaction.items", 3) // reservation (1) + closing transaction (2)
	telemetrytest.AssertNoValue(t, rec, onbSecret, "exec-1")
}

func TestOnboardLostRaceIsClassifiedAsConflict(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newOnbEnv(t, "fn-a")
	e.cfn = &reserveOnDescribe{CloudFormation: e.cfn, do: func() {
		if _, _, err := e.store.ReserveOnboard(t.Context(), onbPK, "exec-other", "1/1"); err != nil {
			t.Error(err)
		}
	}}
	_, err := Onboard(ctx, e.deps(), e.input("exec-1"))
	var busy *OnboardBusyError
	if !errors.As(err, &busy) || busy.Owner != "exec-other" {
		t.Fatalf("err = %v, want OnboardBusyError held by exec-other", err)
	}
	s := rec.One(t, telemetry.SpanOnboard)
	s.RequireError(t, telemetry.ClassConflict)
	s.RequireAttr(t, "db.condition_failed", true)
	s.RequireAttr(t, "db.own_write", false)
	if e.lambdaWrites()-e.created() != 0 {
		t.Fatal("the loser must not touch AWS")
	}
}

// reserveOnDescribe runs do once, right after the first DescribeStacks, which is
// the window between the "no STATE" read and the reservation.
type reserveOnDescribe struct {
	awsapi.CloudFormation
	once sync.Once
	do   func()
}

func (r *reserveOnDescribe) DescribeStacks(ctx context.Context, in *cloudformation.DescribeStacksInput, opts ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	out, err := r.CloudFormation.DescribeStacks(ctx, in, opts...)
	r.once.Do(r.do)
	return out, err
}

func TestOnboardAwsFailureLeavesStateReserved(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newOnbEnv(t, "fn-a")
	e.lam.RejectNext("CreateAlias", &lambdatypes.TooManyRequestsException{Message: aws.String("slow down")})
	_, err := Onboard(ctx, e.deps(), e.input("exec-1"))
	if err == nil {
		t.Fatal("want an error")
	}
	rec.One(t, telemetry.SpanOnboard).RequireError(t, telemetry.ClassThrottle)
	st, gerr := e.store.GetState(t.Context(), onbPK)
	if gerr != nil || st.Availability != model.AvailabilityBusy || st.ActiveOperationID != "op-0" || st.Generation != 0 {
		t.Fatalf("STATE = %+v %v, want it still reserved (BUSY, op-0, generation 0)", st, gerr)
	}
	if _, gerr := e.store.GetOp(t.Context(), onbPK, "op-0"); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("op-0 must not exist yet: %v", gerr)
	}
	// While the reservation stands another run sees a STATE: it is not a first
	// deploy for it, and it touches nothing (the normal path then reports busy).
	res, err2 := Onboard(t.Context(), e.deps(), e.input("exec-2"))
	if err2 != nil || res.Onboarded {
		t.Fatalf("second run: %+v %v", res, err2)
	}
}

func TestOnboardRejectsBadInput(t *testing.T) {
	t.Parallel()
	e := newOnbEnv(t, "fn-a")
	in := e.input("exec-1")
	in.Functions = nil
	if _, err := Onboard(t.Context(), e.deps(), in); err == nil {
		t.Fatal("no functions must be an error")
	}
	in = e.input("")
	if _, err := Onboard(t.Context(), e.deps(), in); err == nil {
		t.Fatal("no owner must be an error")
	}
	if e.ddb.Len() != 0 {
		t.Fatal("bad input must write nothing")
	}
}

// onbFailCFN fails every DescribeStacks with an error the check cannot read.
type onbFailCFN struct{ awsapi.CloudFormation }

func (onbFailCFN) DescribeStacks(context.Context, *cloudformation.DescribeStacksInput, ...func(*cloudformation.Options)) (*cloudformation.DescribeStacksOutput, error) {
	return nil, errors.New("boom")
}

// Both guards of PublishVersion must be present: with an empty one AWS would
// publish without it.
func TestOnboardFailsClosedWithoutPublishGuard(t *testing.T) {
	t.Parallel()
	for name, strip := range map[string]func(*lambda.GetFunctionOutput){
		"no revision id": func(o *lambda.GetFunctionOutput) { o.Configuration.RevisionId = nil },
		"no code sha":    func(o *lambda.GetFunctionOutput) { o.Configuration.CodeSha256 = aws.String("") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newOnbEnv(t, "fn-a")
			l := &onbStripLambda{Lambda: e.lam, strip: strip}
			d := e.deps()
			d.Lambda = l
			_, err := Onboard(t.Context(), d, e.input("exec-1"))
			if err == nil {
				t.Fatal("want an error")
			}
			if got := e.lam.CallCount("PublishVersion"); got != 0 {
				t.Fatalf("PublishVersion calls = %d, want 0", got)
			}
			if got := e.lam.CallCount("CreateAlias"); got != 0 {
				t.Fatalf("CreateAlias calls = %d, want 0", got)
			}
		})
	}
}

// onbStripLambda edits the GetFunction answer.
type onbStripLambda struct {
	awsapi.Lambda
	strip func(*lambda.GetFunctionOutput)
}

func (l *onbStripLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, opts...)
	if err == nil {
		cp := *out
		c := *out.Configuration
		cp.Configuration = &c
		l.strip(&cp)
		return &cp, nil
	}
	return out, err
}

// The reservation is an own write (lost response, applied) and the closing
// transaction is a plain one: db.own_write from the reservation must survive and
// the items add up (1 + 2).
func TestOnboardDBAttributesAreCombined(t *testing.T) {
	t.Parallel()
	rec, ctx := telemetrytest.NewRecorder(t)
	e := newOnbEnv(t, "fn-a")
	// Apply the reservation's Create but report an unknown result once.
	ddb := &onbLoseFirstPut{DynamoDB: e.ddb}
	st, err := store.New(ddb, onbTable, store.WithClock(func() time.Time { return onbNow }))
	if err != nil {
		t.Fatal(err)
	}
	d := e.deps()
	d.Store = st
	if _, err := Onboard(ctx, d, e.input("exec-1")); err != nil {
		t.Fatal(err)
	}
	s := rec.One(t, telemetry.SpanOnboard)
	s.RequireAttr(t, "db.own_write", true)
	s.RequireAttr(t, "db.condition_failed", true)
	s.RequireAttr(t, "db.transaction.items", 3)
}

// onbLoseFirstPut applies the first PutItem and answers with a timeout.
type onbLoseFirstPut struct {
	*fakeddb.DynamoDB
	done atomic.Bool
}

func (o *onbLoseFirstPut) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	out, err := o.DynamoDB.PutItem(ctx, in, opts...)
	if err == nil && o.done.CompareAndSwap(false, true) {
		return nil, context.DeadlineExceeded
	}
	return out, err
}

// badRefBaseline returns a Ref that is not baseline 1 of this service (a legacy key).
type badRefBaseline struct{ baseline.Baseline }

func (b badRefBaseline) Put(ctx context.Context, service, stage string, generation int64, snap model.Snapshot) (baseline.Ref, error) {
	ref, err := b.Baseline.Put(ctx, service, stage, generation, snap)
	ref.URI = "s3://" + onbBucket + "/baselines/" + service + "/" + stage + "/1.json"
	return ref, err
}

// contract-13: the onboarding does not close with a Ref that fails ValidateBaselineRef:
// the error surfaces, OP#op-0 is not written and STATE keeps the reservation (generation 0).
func TestOnboardRefusesAnInvalidBaselineRef(t *testing.T) {
	t.Parallel()
	e := newOnbEnv(t, "api")
	d := e.deps()
	d.Baseline = badRefBaseline{e.bl}
	_, err := Onboard(t.Context(), d, e.input("exec-1"))
	if !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("Onboard = %v, want store.ErrInvalidInput", err)
	}
	st, gerr := e.store.GetState(t.Context(), onbPK)
	if gerr != nil || st.Generation != 0 || st.Availability != model.AvailabilityBusy || st.BaselineRef != "" {
		t.Fatalf("STATE = %+v, %v: the onboarding must not close", st, gerr)
	}
	if _, oerr := e.store.GetOp(t.Context(), onbPK, store.OnboardOpID); !errors.Is(oerr, store.ErrNotFound) {
		t.Fatalf("OP#op-0 must not exist: %v", oerr)
	}
}
