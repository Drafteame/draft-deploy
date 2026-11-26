package run

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	dbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// crgOutage stands for the whole AWS region going down (CH-11.1). While it is
// down, every call of the clients wired to it (Lambda, DynamoDB, S3 and the
// observation) fails with 503 ServiceUnavailable and does NOT reach the fake.
// NOTE: in the scenarios below the run stops at its first DynamoDB or Lambda call
// after the outage, so S3 and the observation are wired but never reached; the
// test does not claim they were refused. The other clients of the run (metrics, alias lister, triggers, permissions,
// EventBridge, IAM, API) stay the stubs of the harness and do not fail.
type crgOutage struct {
	mu     sync.Mutex
	code   string // error code AWS answers while the region is down; "" = it is up
	denied []string
	armed  bool // the region dies at the next Lambda mutation
	atStep bool // the region dies at the next write that creates a ledger step (an INTENT)
}

func (c *crgOutage) down() { c.set("ServiceUnavailable") }

func (c *crgOutage) up() { c.set("") }

func (c *crgOutage) set(code string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.armed, c.atStep = code, false, false
}

// dieAtNextLambdaWrite makes the region die just before the next Lambda mutation:
// every ledger write up to that step (its INTENT included) succeeded and that call
// is the first one refused, so it never reaches the fake.
func (c *crgOutage) dieAtNextLambdaWrite() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.armed = true
}

// dieAtNextIntent makes the region die just before the next ledger step is created:
// the previous step is CONFIRMED and the next INTENT is the first write refused.
func (c *crgOutage) dieAtNextIntent() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.atStep = true
}

// crgCreatesStep tells whether the transaction creates a ledger step row.
func crgCreatesStep(in *dynamodb.TransactWriteItemsInput) bool {
	for _, it := range in.TransactItems {
		if it.Put == nil {
			continue
		}
		for _, v := range it.Put.Item {
			if sv, ok := v.(*dbtypes.AttributeValueMemberS); ok && strings.Contains(sv.Value, "#STEP#") {
				return true
			}
		}
	}
	return false
}

// deniedCalls lists the operations AWS refused, in order.
func (c *crgOutage) deniedCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.denied...)
}

func (c *crgOutage) check(op string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == "" && c.armed && slices.Contains(crgLambdaWrites, op) {
		c.code = "ServiceUnavailable"
	}
	if c.code == "" {
		return nil
	}
	c.denied = append(c.denied, op)
	return &smithy.OperationError{ServiceID: "AWS", OperationName: op,
		Err: &smithy.GenericAPIError{Code: c.code, Message: "chaos: the region is down, " + op + " unreachable", Fault: smithy.FaultServer}}
}

// crgDDBOps are the DynamoDB operations, to tell them apart from the Lambda calls in the refused list.
var crgDDBOps = []string{"GetItem", "Query", "PutItem", "UpdateItem", "DeleteItem", "TransactWriteItems"}

type crgLambda struct {
	creds *crgOutage
	in    interface {
		awsapi.Lambda
		awsapi.LambdaInvoker
	}
}

type crgDDB struct {
	creds *crgOutage
	in    awsapi.DynamoDB
}

type crgS3 struct {
	creds *crgOutage
	in    awsapi.S3
}

// crgLambdaWrites are the Lambda calls that change something.
var crgLambdaWrites = []string{
	"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"CreateAlias", "UpdateAlias", "PutFunctionConcurrency", "DeleteFunctionConcurrency",
	"PutProvisionedConcurrencyConfig", "DeleteProvisionedConcurrencyConfig",
	"PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
}

// crgDeps is execDeps() with these clients behind the credentials: the ledger
// and the lease (DynamoDB), the packages and baselines (S3), Lambda, and the
// observation. The other stubbed clients of the harness are left as they are.
// Call it before Run: the store holds the DynamoDB client from the start.
func (e *env) crgDeps(creds *crgOutage) Deps {
	e.flaky.DynamoDB = &crgDDB{creds: creds, in: e.ddb}
	d := e.execDeps()
	lam := &crgLambda{creds: creds, in: d.Clients.Lambda.(interface {
		awsapi.Lambda
		awsapi.LambdaInvoker
	})}
	d.Clients.Lambda, d.Clients.Invoker = lam, lam
	gs3 := &crgS3{creds: creds, in: e.s3}
	d.Packages, d.Baseline = pkgstore.New(gs3, rBucket), baseline.NewS3(gs3, rBucket)
	base := d.Observe
	d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		if err := creds.check("Observe"); err != nil {
			return model.Snapshot{}, err
		}
		return base(ctx, aliasName, targets)
	}
	return d
}

func (g *crgLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if err := g.creds.check("GetFunction"); err != nil {
		return nil, err
	}
	return g.in.GetFunction(ctx, in, opts...)
}

func (g *crgLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if err := g.creds.check("GetAlias"); err != nil {
		return nil, err
	}
	return g.in.GetAlias(ctx, in, opts...)
}

func (g *crgLambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, opts ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	if err := g.creds.check("ListVersionsByFunction"); err != nil {
		return nil, err
	}
	return g.in.ListVersionsByFunction(ctx, in, opts...)
}

func (g *crgLambda) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	if err := g.creds.check("GetFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.GetFunctionConcurrency(ctx, in, opts...)
}

func (g *crgLambda) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("GetProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.GetProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *crgLambda) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("GetFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.GetFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *crgLambda) ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	if err := g.creds.check("ListTags"); err != nil {
		return nil, err
	}
	return g.in.ListTags(ctx, in, opts...)
}

func (g *crgLambda) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, opts ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	if err := g.creds.check("CreateFunction"); err != nil {
		return nil, err
	}
	return g.in.CreateFunction(ctx, in, opts...)
}

func (g *crgLambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := g.creds.check("DeleteFunction"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunction(ctx, in, opts...)
}

func (g *crgLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	if err := g.creds.check("UpdateFunctionCode"); err != nil {
		return nil, err
	}
	return g.in.UpdateFunctionCode(ctx, in, opts...)
}

func (g *crgLambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	if err := g.creds.check("UpdateFunctionConfiguration"); err != nil {
		return nil, err
	}
	return g.in.UpdateFunctionConfiguration(ctx, in, opts...)
}

func (g *crgLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, opts ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	if err := g.creds.check("PublishVersion"); err != nil {
		return nil, err
	}
	return g.in.PublishVersion(ctx, in, opts...)
}

func (g *crgLambda) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, opts ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	if err := g.creds.check("CreateAlias"); err != nil {
		return nil, err
	}
	return g.in.CreateAlias(ctx, in, opts...)
}

func (g *crgLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if err := g.creds.check("UpdateAlias"); err != nil {
		return nil, err
	}
	return g.in.UpdateAlias(ctx, in, opts...)
}

func (g *crgLambda) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	if err := g.creds.check("PutFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.PutFunctionConcurrency(ctx, in, opts...)
}

func (g *crgLambda) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	if err := g.creds.check("DeleteFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunctionConcurrency(ctx, in, opts...)
}

func (g *crgLambda) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("PutProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.PutProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *crgLambda) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("DeleteProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.DeleteProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *crgLambda) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("PutFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.PutFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *crgLambda) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("DeleteFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *crgLambda) TagResource(ctx context.Context, in *lambda.TagResourceInput, opts ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	if err := g.creds.check("TagResource"); err != nil {
		return nil, err
	}
	return g.in.TagResource(ctx, in, opts...)
}

func (g *crgLambda) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, opts ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	if err := g.creds.check("UntagResource"); err != nil {
		return nil, err
	}
	return g.in.UntagResource(ctx, in, opts...)
}

func (g *crgLambda) Invoke(ctx context.Context, in *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	if err := g.creds.check("Invoke"); err != nil {
		return nil, err
	}
	return g.in.Invoke(ctx, in, opts...)
}

func (g *crgDDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if err := g.creds.check("GetItem"); err != nil {
		return nil, err
	}
	return g.in.GetItem(ctx, in, opts...)
}

func (g *crgDDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := g.creds.check("PutItem"); err != nil {
		return nil, err
	}
	return g.in.PutItem(ctx, in, opts...)
}

func (g *crgDDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := g.creds.check("UpdateItem"); err != nil {
		return nil, err
	}
	return g.in.UpdateItem(ctx, in, opts...)
}

func (g *crgDDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if err := g.creds.check("DeleteItem"); err != nil {
		return nil, err
	}
	return g.in.DeleteItem(ctx, in, opts...)
}

func (g *crgDDB) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if err := g.creds.check("Query"); err != nil {
		return nil, err
	}
	return g.in.Query(ctx, in, opts...)
}

func (g *crgDDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	g.creds.mu.Lock()
	if g.creds.atStep && g.creds.code == "" && crgCreatesStep(in) {
		g.creds.code = "ServiceUnavailable"
	}
	g.creds.mu.Unlock()
	if err := g.creds.check("TransactWriteItems"); err != nil {
		return nil, err
	}
	return g.in.TransactWriteItems(ctx, in, opts...)
}

func (g *crgS3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := g.creds.check("GetObject"); err != nil {
		return nil, err
	}
	return g.in.GetObject(ctx, in, opts...)
}

func (g *crgS3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := g.creds.check("PutObject"); err != nil {
		return nil, err
	}
	return g.in.PutObject(ctx, in, opts...)
}

func (g *crgS3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if err := g.creds.check("HeadObject"); err != nil {
		return nil, err
	}
	return g.in.HeadObject(ctx, in, opts...)
}

// The whole region goes down during a deploy of two functions. Four moments:
//
//   - "mid-deploy": a is already on the new version and b is in its preflight; the
//     first thing that fails is a DynamoDB write (the confirm of that preflight);
//   - "before the first step": the region dies right after the session opened,
//     before any step of the ledger;
//   - "right before an intent": b's preflight is CONFIRMED and the INTENT of the
//     next step is the first write refused;
//   - "right before a Lambda call": the INTENT of the next step is written and the
//     Lambda mutation that follows is the first call refused.
//
// From then on every call to DynamoDB and Lambda fails with 503 (S3 and the
// observation are wired but no scenario reaches them).
// Expected (Annex A CH-11.1: "no tool can deploy; out of scope; when it comes
// back: re-run"): the system does not try anything against the dead region (no
// Lambda write after the outage, no AWS mutation), it cannot close or block its
// operation, so it stays RUNNING under the old lease (IN_PROGRESS, exit 4) with the
// ledger at its last write and the traffic as it was. A re-run while the region is
// still down fails without touching AWS. When the region is back, a re-run
// (resume) finishes the deploy: SUCCEEDED, both aliases on the new version, the
// service free.
func TestChaos_CH11_1_WholeRegionDown(t *testing.T) {
	for _, tc := range []struct {
		name         string
		atStart      bool
		atIntent     bool // the outage lands just before the next ledger INTENT is written
		atLambdaCall bool // the outage lands just before the next Lambda mutation, after its INTENT
		wantA, wantB string
		wantStatus   model.OpStatus
		wantReason   model.BlockReason // what the run would have written as the block
		wantLambda   bool              // the first call after the outage is a Lambda one
	}{
		// DynamoDB is the first thing that fails: the CONFIRMED write of b's preflight, which
		// closes a step whose Lambda call (the invoke) already went out. A failed write that
		// closes a step after its call leaves the outcome unknown (AWS may have applied it), so
		// the reason the run would have written is AWS_RESULT_UNKNOWN; AWS_ERROR is only for
		// failed writes with no Lambda call pending (INTENT, reservation, ...).
		{name: "mid-deploy", wantA: "2", wantB: "1", wantStatus: model.OpRunning, wantReason: model.BlockAWSResultUnknown},
		// The operation never got to write RUNNING: it is still PENDING (the outage
		// hits before Execute writes it).
		{name: "before-the-first-step", atStart: true, wantA: "1", wantB: "1", wantStatus: model.OpPending, wantReason: model.BlockAWSError},
		// The outage lands right before the first Lambda mutation after b's preflight,
		// when that step's INTENT is already written: the first call that fails is the
		// Lambda mutation. It is refused and nothing reaches the fake. A 503 on a mutation
		// whose INTENT is written may or may not have been applied, so the reason the run
		// would have written is AWS_RESULT_UNKNOWN (and resume must read AWS to resolve it).
		// The outage lands between two steps: b's preflight is CONFIRMED and the INTENT of
		// the next one is the first write refused, so the run never calls Lambda again.
		{name: "right-before-an-intent", atIntent: true, wantA: "2", wantB: "1", wantStatus: model.OpRunning, wantReason: model.BlockAWSError},
		{name: "right-before-a-lambda-call", atLambdaCall: true, wantA: "2", wantB: "1", wantStatus: model.OpRunning, wantReason: model.BlockAWSResultUnknown, wantLambda: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.serverlessFn("b", "code-b")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
			out := &crgOutage{}
			d := e.crgDeps(out)
			s, err := Run(t.Context(), d, e.execInput(h, "x1"))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { s.Finish(nil) })

			mutationsAtOutage := -1
			if tc.atStart {
				mutationsAtOutage = e.mutations()
				out.down()
			} else {
				// The region dies while b's new version is being preflighted.
				e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) {
					mutationsAtOutage = e.mutations()
					if tc.atIntent {
						out.dieAtNextIntent()
					} else if tc.atLambdaCall {
						out.dieAtNextLambdaWrite()
					} else {
						out.down()
					}
					return fakes.InvokeResult{}, nil
				})
			}
			res, execErr := s.Execute()
			refused := out.deniedCalls()
			out.up() // the test reads the fakes again; the run is over

			if execErr == nil {
				t.Fatal("the deploy went on with the region down")
			}
			if mutationsAtOutage < 0 {
				t.Fatal("the region never went down: the test did not reach b's preflight")
			}
			if len(refused) == 0 {
				t.Fatal("no call was refused after the outage")
			}
			lambdaRefused := slices.ContainsFunc(refused, func(op string) bool { return !slices.Contains(crgDDBOps, op) })
			lambdaWriteRefused := slices.ContainsFunc(refused, func(op string) bool { return slices.Contains(crgLambdaWrites, op) })
			if tc.wantLambda && !lambdaRefused {
				t.Fatalf("the run never got to call Lambda after the outage (refused: %v)", refused)
			}
			if !tc.wantLambda && lambdaWriteRefused {
				t.Fatalf("the run tried a Lambda mutation although DynamoDB failed first (refused: %v)", refused)
			}
			// Whatever it tried, no Lambda mutation reached the fake (the mutation counter
			// below) and the attempts are not counted: DynamoDB retries may change.
			if got := e.mutations(); got != mutationsAtOutage {
				t.Fatalf("AWS was mutated after the outage: %d -> %d (refused: %v)", mutationsAtOutage, got, refused)
			}
			rep := reportOfError(execErr, res, "")
			if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.Reason != string(tc.wantReason) {
				t.Fatalf("report = %+v", rep)
			}
			var blocked *BlockedError
			if errors.As(execErr, &blocked) || !strings.Contains(execErr.Error(), "could not write the block") {
				t.Fatalf("a block that could not be written must not look written: %v", execErr)
			}
			if res.Status != tc.wantStatus || res.BlockReason != tc.wantReason {
				t.Fatalf("result = %+v", res)
			}
			st, op := e.state(t), e.op(t, res.OpID)
			leaseBefore := [2]any{st.LeaseOwner, st.LeaseEpoch}
			opBefore := op.Status
			if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != res.OpID || st.LeaseOwner == "" || op.Status != tc.wantStatus {
				t.Fatalf("a region outage must leave the service BUSY under its operation: state %+v op %+v", st, op)
			}
			rows := e.steps(t, res.OpID)
			for i, r := range rows {
				if r.Status != model.StepConfirmed && !(i == len(rows)-1 && !tc.atStart && !tc.atIntent) {
					t.Fatalf("step %s (%s) is %s, only the last one may be open", r.SK, r.Kind, r.Status)
				}
			}
			if tc.atIntent {
				if last := rows[len(rows)-1]; last.Kind != model.StepPreflight || last.Status != model.StepConfirmed {
					t.Fatalf("ledger tail = %s %s, want b's preflight CONFIRMED and no INTENT after it", last.Kind, last.Status)
				}
			} else if !tc.atStart {
				last := rows[len(rows)-1]
				if last.Status != model.StepIntent {
					t.Fatalf("ledger tail = %s %s, want an INTENT", last.Kind, last.Status)
				}
				if tc.wantLambda == (last.Kind == model.StepPreflight) {
					t.Fatalf("ledger tail is %s, wantLambda=%v", last.Kind, tc.wantLambda)
				}
			}
			if a, b := e.aliasVersion(t, "a"), e.aliasVersion(t, "b"); a != tc.wantA || b != tc.wantB {
				t.Fatalf("aliases a=%s b=%s, want a=%s b=%s", a, b, tc.wantA, tc.wantB)
			}

			// While the region is still down a re-run cannot do anything either: it
			// fails without touching AWS and the operation stays open.
			e.die(s)
			out.down()
			before := e.mutations()
			in, _ := e.resumeInput(t, h)
			rrep, rerr := Resume(t.Context(), d, in)
			out.up()
			if rerr == nil {
				t.Fatalf("a re-run succeeded with the region still down: %+v", rrep)
			}
			var rblocked *BlockedError
			if errors.As(rerr, &rblocked) {
				t.Fatalf("a re-run that could not write its block must not look blocked: %v", rerr)
			}
			if got := e.mutations(); got != before {
				t.Fatalf("a re-run during the outage mutated AWS: %d -> %d", before, got)
			}
			if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != res.OpID ||
				[2]any{st.LeaseOwner, st.LeaseEpoch} != leaseBefore || e.op(t, res.OpID).Status != opBefore {
				t.Fatalf("state after the failed re-run = %+v (lease before %v, op %s)", st, leaseBefore, opBefore)
			}

			// The region is back: re-run.
			e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
			in, _ = e.resumeInput(t, h)
			rrep, err = Resume(t.Context(), d, in)
			if err != nil {
				t.Fatalf("Resume with the region back: %v (%+v)", err, rrep)
			}
			if rrep.Result != "SUCCEEDED" || rrep.ExitCode != ExitOK || rrep.ClosedGeneration != 2 {
				t.Fatalf("resume report = %+v", rrep)
			}
			for _, k := range []string{"a", "b"} {
				if v := e.aliasVersion(t, k); v != "2" {
					t.Fatalf("after the re-run %s is on %q, want the new version", k, v)
				}
			}
			if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
				t.Fatalf("state after the re-run = %+v", st)
			}
		})
	}
}
