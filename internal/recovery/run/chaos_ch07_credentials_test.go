package run

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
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

// chaos07Creds stands for the credentials of the deploy role. While it is
// expired or revoked, every call of the clients wired to it (Lambda, DynamoDB, S3
// and the observation) fails with an access error and does NOT reach the fake, as
// the real AWS does with an expired STS session. The other clients of the run
// (metrics, alias lister, triggers, permissions, EventBridge, IAM, API) stay the
// stubs of the harness and do not fail.
type chaos07Creds struct {
	mu     sync.Mutex
	code   string // error code AWS answers while the credentials do not work; "" = they work
	denied []string
	only   map[string]bool // CH-07.2: only these operations are refused (nil = all of them)
}

func (c *chaos07Creds) expire() { c.set("ExpiredTokenException", nil) }

// deny makes AWS refuse only the given operations, as a role that lacks a permission.
func (c *chaos07Creds) deny(ops ...string) {
	m := map[string]bool{}
	for _, o := range ops {
		m[o] = true
	}
	c.set("AccessDeniedException", m)
}

func (c *chaos07Creds) renew() { c.set("", nil) }

func (c *chaos07Creds) set(code string, only map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.code, c.only = code, only
}

// deniedCalls lists the operations AWS refused, in order.
func (c *chaos07Creds) deniedCalls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.denied...)
}

func (c *chaos07Creds) check(op string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.code == "" || (c.only != nil && !c.only[op]) {
		return nil
	}
	c.denied = append(c.denied, op)
	return &smithy.OperationError{ServiceID: "AWS", OperationName: op,
		Err: &smithy.GenericAPIError{Code: c.code, Message: "chaos: the credentials of the role do not allow " + op, Fault: smithy.FaultClient}}
}

type chaos07Lambda struct {
	creds *chaos07Creds
	in    interface {
		awsapi.Lambda
		awsapi.LambdaInvoker
	}
}

type chaos07DDB struct {
	creds *chaos07Creds
	in    awsapi.DynamoDB
}

type chaos07S3 struct {
	creds *chaos07Creds
	in    awsapi.S3
}

// chaos07LambdaWrites are the Lambda calls that change something.
var chaos07LambdaWrites = []string{
	"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
	"CreateAlias", "UpdateAlias", "PutFunctionConcurrency", "DeleteFunctionConcurrency",
	"PutProvisionedConcurrencyConfig", "DeleteProvisionedConcurrencyConfig",
	"PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
}

// chaos07Deps is execDeps() with these clients behind the credentials: the ledger
// and the lease (DynamoDB), the packages and baselines (S3), Lambda, and the
// observation. The other stubbed clients of the harness are left as they are.
// Call it before Run: the store holds the DynamoDB client from the start.
func (e *env) chaos07Deps(creds *chaos07Creds) Deps {
	e.flaky.DynamoDB = &chaos07DDB{creds: creds, in: e.ddb}
	d := e.execDeps()
	lam := &chaos07Lambda{creds: creds, in: d.Clients.Lambda.(interface {
		awsapi.Lambda
		awsapi.LambdaInvoker
	})}
	d.Clients.Lambda, d.Clients.Invoker = lam, lam
	gs3 := &chaos07S3{creds: creds, in: e.s3}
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

func (g *chaos07Lambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if err := g.creds.check("GetFunction"); err != nil {
		return nil, err
	}
	return g.in.GetFunction(ctx, in, opts...)
}

func (g *chaos07Lambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if err := g.creds.check("GetAlias"); err != nil {
		return nil, err
	}
	return g.in.GetAlias(ctx, in, opts...)
}

func (g *chaos07Lambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, opts ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	if err := g.creds.check("ListVersionsByFunction"); err != nil {
		return nil, err
	}
	return g.in.ListVersionsByFunction(ctx, in, opts...)
}

func (g *chaos07Lambda) GetFunctionConcurrency(ctx context.Context, in *lambda.GetFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	if err := g.creds.check("GetFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.GetFunctionConcurrency(ctx, in, opts...)
}

func (g *chaos07Lambda) GetProvisionedConcurrencyConfig(ctx context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("GetProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.GetProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) GetFunctionEventInvokeConfig(ctx context.Context, in *lambda.GetFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("GetFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.GetFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) ListTags(ctx context.Context, in *lambda.ListTagsInput, opts ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	if err := g.creds.check("ListTags"); err != nil {
		return nil, err
	}
	return g.in.ListTags(ctx, in, opts...)
}

func (g *chaos07Lambda) CreateFunction(ctx context.Context, in *lambda.CreateFunctionInput, opts ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	if err := g.creds.check("CreateFunction"); err != nil {
		return nil, err
	}
	return g.in.CreateFunction(ctx, in, opts...)
}

func (g *chaos07Lambda) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := g.creds.check("DeleteFunction"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunction(ctx, in, opts...)
}

func (g *chaos07Lambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	if err := g.creds.check("UpdateFunctionCode"); err != nil {
		return nil, err
	}
	return g.in.UpdateFunctionCode(ctx, in, opts...)
}

func (g *chaos07Lambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, opts ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	if err := g.creds.check("UpdateFunctionConfiguration"); err != nil {
		return nil, err
	}
	return g.in.UpdateFunctionConfiguration(ctx, in, opts...)
}

func (g *chaos07Lambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, opts ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	if err := g.creds.check("PublishVersion"); err != nil {
		return nil, err
	}
	return g.in.PublishVersion(ctx, in, opts...)
}

func (g *chaos07Lambda) CreateAlias(ctx context.Context, in *lambda.CreateAliasInput, opts ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	if err := g.creds.check("CreateAlias"); err != nil {
		return nil, err
	}
	return g.in.CreateAlias(ctx, in, opts...)
}

func (g *chaos07Lambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	if err := g.creds.check("UpdateAlias"); err != nil {
		return nil, err
	}
	return g.in.UpdateAlias(ctx, in, opts...)
}

func (g *chaos07Lambda) PutFunctionConcurrency(ctx context.Context, in *lambda.PutFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	if err := g.creds.check("PutFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.PutFunctionConcurrency(ctx, in, opts...)
}

func (g *chaos07Lambda) DeleteFunctionConcurrency(ctx context.Context, in *lambda.DeleteFunctionConcurrencyInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	if err := g.creds.check("DeleteFunctionConcurrency"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunctionConcurrency(ctx, in, opts...)
}

func (g *chaos07Lambda) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("PutProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.PutProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) DeleteProvisionedConcurrencyConfig(ctx context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	if err := g.creds.check("DeleteProvisionedConcurrencyConfig"); err != nil {
		return nil, err
	}
	return g.in.DeleteProvisionedConcurrencyConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) PutFunctionEventInvokeConfig(ctx context.Context, in *lambda.PutFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("PutFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.PutFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) DeleteFunctionEventInvokeConfig(ctx context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	if err := g.creds.check("DeleteFunctionEventInvokeConfig"); err != nil {
		return nil, err
	}
	return g.in.DeleteFunctionEventInvokeConfig(ctx, in, opts...)
}

func (g *chaos07Lambda) TagResource(ctx context.Context, in *lambda.TagResourceInput, opts ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	if err := g.creds.check("TagResource"); err != nil {
		return nil, err
	}
	return g.in.TagResource(ctx, in, opts...)
}

func (g *chaos07Lambda) UntagResource(ctx context.Context, in *lambda.UntagResourceInput, opts ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	if err := g.creds.check("UntagResource"); err != nil {
		return nil, err
	}
	return g.in.UntagResource(ctx, in, opts...)
}

func (g *chaos07Lambda) Invoke(ctx context.Context, in *lambda.InvokeInput, opts ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	if err := g.creds.check("Invoke"); err != nil {
		return nil, err
	}
	return g.in.Invoke(ctx, in, opts...)
}

func (g *chaos07DDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if err := g.creds.check("GetItem"); err != nil {
		return nil, err
	}
	return g.in.GetItem(ctx, in, opts...)
}

func (g *chaos07DDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	if err := g.creds.check("PutItem"); err != nil {
		return nil, err
	}
	return g.in.PutItem(ctx, in, opts...)
}

func (g *chaos07DDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	if err := g.creds.check("UpdateItem"); err != nil {
		return nil, err
	}
	return g.in.UpdateItem(ctx, in, opts...)
}

func (g *chaos07DDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	if err := g.creds.check("DeleteItem"); err != nil {
		return nil, err
	}
	return g.in.DeleteItem(ctx, in, opts...)
}

func (g *chaos07DDB) Query(ctx context.Context, in *dynamodb.QueryInput, opts ...func(*dynamodb.Options)) (*dynamodb.QueryOutput, error) {
	if err := g.creds.check("Query"); err != nil {
		return nil, err
	}
	return g.in.Query(ctx, in, opts...)
}

func (g *chaos07DDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, opts ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	if err := g.creds.check("TransactWriteItems"); err != nil {
		return nil, err
	}
	return g.in.TransactWriteItems(ctx, in, opts...)
}

func (g *chaos07S3) GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	if err := g.creds.check("GetObject"); err != nil {
		return nil, err
	}
	return g.in.GetObject(ctx, in, opts...)
}

func (g *chaos07S3) PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	if err := g.creds.check("PutObject"); err != nil {
		return nil, err
	}
	return g.in.PutObject(ctx, in, opts...)
}

func (g *chaos07S3) HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if err := g.creds.check("HeadObject"); err != nil {
		return nil, err
	}
	return g.in.HeadObject(ctx, in, opts...)
}

// The role session expires in the middle of a deploy of two functions: the first
// is already on the new version, the second is in its preflight. From then on
// every call of the wired clients fails with an expired token (Lambda, DynamoDB,
// S3, the observation; the stubbed clients of the harness keep answering).
// Expected (Annex A CH-07.1, "like losing AWS: it stops"): no call mutates AWS
// after the expiry; the run cannot even write its block, so the operation stays
// RUNNING and the service BUSY under the old lease (the report says IN_PROGRESS,
// exit 4); the ledger keeps its last write (the preflight INTENT) and the traffic
// is mixed (a on the new version, b on the old one). A re-run with fresh
// credentials ("one click": resume, once the lease expired) takes the turn,
// resolves the INTENT and finishes the deploy: SUCCEEDED, both aliases on the new
// version, the service free.
func TestChaos_CH07_1_RoleSessionExpiresMidDeploy(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})
	creds := &chaos07Creds{}
	d := e.chaos07Deps(creds)
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })

	// The session dies while b's new version is being preflighted.
	mutationsAtExpiry := -1
	e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) {
		mutationsAtExpiry = e.mutations()
		creds.expire()
		return fakes.InvokeResult{}, nil
	})
	res, execErr := s.Execute()
	denied := creds.deniedCalls()
	creds.renew() // the test reads the fakes again; the run is over

	if execErr == nil {
		t.Fatal("the deploy went on with expired credentials")
	}
	if mutationsAtExpiry < 0 {
		t.Fatal("the credentials never expired: the test did not reach b's preflight")
	}
	if len(denied) == 0 {
		t.Fatal("no call was refused after the expiry")
	}
	// Not even an attempt: once the ledger cannot be written, no change is sent to Lambda
	// (the intent is written before the call), so the refusals are only DynamoDB/S3 writes
	// and reads.
	for _, op := range denied {
		if slices.Contains(chaos07LambdaWrites, op) {
			t.Fatalf("the run tried %s with expired credentials (refused calls: %v)", op, denied)
		}
	}
	if got := e.mutations(); got != mutationsAtExpiry {
		t.Fatalf("AWS was mutated after the credentials expired: %d -> %d (refused: %v)", mutationsAtExpiry, got, denied)
	}
	// It stops: the operation cannot be closed or blocked without DynamoDB.
	rep := reportOfError(execErr, res, "")
	if rep.Result != "IN_PROGRESS" || rep.ExitCode != ExitInProgress || rep.Reason != string(model.BlockAWSError) {
		t.Fatalf("report = %+v", rep)
	}
	if res.Status != model.OpRunning || res.BlockReason != model.BlockAWSError {
		t.Fatalf("result = %+v", res)
	}
	st, op := e.state(t), e.op(t, res.OpID)
	if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != res.OpID || st.LeaseOwner == "" || op.Status != model.OpRunning {
		t.Fatalf("a dead session must leave the service BUSY under its operation: state %+v op %+v", st, op)
	}
	rows := e.steps(t, res.OpID)
	last := rows[len(rows)-1]
	if last.Kind != model.StepPreflight || last.Status != model.StepIntent {
		t.Fatalf("ledger tail = %s %s, want the preflight of b left as INTENT", last.Kind, last.Status)
	}
	for _, r := range rows[:len(rows)-1] {
		if r.Status != model.StepConfirmed {
			t.Fatalf("step %s (%s) is %s, only the last one may be open", r.SK, r.Kind, r.Status)
		}
	}
	// The traffic is mixed between functions, each one on a single whole version.
	if a, b := e.aliasVersion(t, "a"), e.aliasVersion(t, "b"); a != "2" || b != "1" {
		t.Fatalf("aliases a=%s b=%s, want a on the new version and b on the old one", a, b)
	}

	// Re-run with new credentials, once the reservation of the dead session expired.
	e.die(s)
	e.lam.SetInvokeHandler(e.names["b"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	in, _ := e.resumeInput(t, h)
	rrep, err := Resume(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Resume with valid credentials: %v (%+v)", err, rrep)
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
}

// The role lacks the permission of one call. AWS refuses exactly that call with
// AccessDenied; the step is FAILED and it is not retried (a permission does not
// appear by waiting). Each case is where the missing permission bites:
//
//   - after the alias moved (provisioned concurrency): the traffic goes back to
//     the previous version by itself, the operation closes ROLLED_BACK (exit 3)
//     and the service is free; the code and the configuration of $LATEST are NOT
//     reverted, as the Annex says;
//   - before the alias moved (publish): the traffic never left the previous
//     version and nothing else is changed. As the Annex says ("Sola") the operation
//     closes FAILED (exit 1), the service is free (AVAILABLE, generation and baseline
//     unchanged) and, with the permission back, a plain new deploy proceeds. The code of
//     $LATEST that UPDATE_CODE already applied is NOT reverted.
func TestChaos_CH07_2_RoleLacksAPermission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		denied   string
		failedAt model.StepKind
		moved    bool // the alias had moved when the call was refused
	}{
		{"after the alias moved", "PutProvisionedConcurrencyConfig", model.StepUpdateUnpublishedField, true},
		{"before the alias moved", "PublishVersion", model.StepPublishVersion, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.seedService()
			cfg := baseConfig()
			cfg["provisionedConcurrency"] = set(2)
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
			before := e.state(t)
			creds := &chaos07Creds{}
			creds.deny(tc.denied)
			s, err := Run(t.Context(), e.chaos07Deps(creds), e.execInput(h, "x1"))
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			res, execErr := s.Execute()

			if execErr == nil {
				t.Fatal("the deploy ended well without the permission")
			}
			if got := creds.deniedCalls(); !slices.Equal(got, []string{tc.denied}) {
				t.Fatalf("refused calls = %v, want %s exactly once (a permission is not retried)", got, tc.denied)
			}
			var failed []model.Step
			for _, r := range e.steps(t, res.OpID) {
				if r.Status == model.StepFailed {
					failed = append(failed, r)
				}
				if r.Status == model.StepIntent || r.Status == model.StepUnknown {
					t.Fatalf("step %s (%s) is %s: AccessDenied is a definite answer", r.SK, r.Kind, r.Status)
				}
			}
			if len(failed) != 1 || failed[0].Kind != tc.failedAt {
				t.Fatalf("failed steps = %+v, want only %s", failed, tc.failedAt)
			}
			// The traffic is on the previous version, never on the new one.
			if v := e.aliasVersion(t, "a"); v != "1" {
				t.Fatalf("alias on %q, want the previous version 1", v)
			}
			rep := reportOfError(execErr, res, "")
			if tc.moved {
				var rb *RolledBackError
				if !errors.As(execErr, &rb) || res.Status != model.OpRolledBack || rep.Result != "ROLLED_BACK" || rep.ExitCode != ExitNotDeployed {
					t.Fatalf("err = %v result %+v report %+v", execErr, res, rep)
				}
				if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" {
					t.Fatalf("the service must be free after the rollback: %+v", st)
				}
			} else {
				var of *OperationFailedError
				if !errors.As(execErr, &of) || res.Status != model.OpFailed || res.FailReason != model.FailVerifiedNotApplied || res.FailedStep != stepSeq(failed[0]) ||
					rep.Result != "FAILED" || rep.FailReason != string(model.FailVerifiedNotApplied) || rep.FailedStep != stepSeq(failed[0]) || rep.ExitCode != ExitFailed {
					t.Fatalf("err = %v result %+v report %+v", execErr, res, rep)
				}
				if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.ActiveOperationID != "" || st.LeaseOwner != "" ||
					st.Generation != 1 || st.BaselineRef != before.BaselineRef || st.BaselineSHA256 != before.BaselineSHA256 {
					t.Fatalf("state = %+v, want the service free with generation and baseline unchanged (before %+v)", st, before)
				}
			}
			// $LATEST keeps the new code: the rollback moves traffic, it does not revert it.
			out, err := e.execDeps().Clients.Lambda.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names["a"])})
			if err != nil {
				t.Fatal(err)
			}
			sum := sha256.Sum256([]byte("code-a2"))
			if got := aws.ToString(out.Configuration.CodeSha256); got != base64.StdEncoding.EncodeToString(sum[:]) {
				t.Fatalf("$LATEST code hash = %s: the new code was reverted", got)
			}
			if tc.moved {
				return
			}
			// The permission is back: a plain new deploy of the same package proceeds (the $LATEST
			// that was left changed does not block it).
			creds.renew()
			rep2, err := Deploy(t.Context(), e.chaos07Deps(creds), withRequest(e.execInput(h, "x2"), "req-2"))
			if err != nil || rep2.ExitCode != ExitOK || rep2.Result != "SUCCEEDED" {
				t.Fatalf("the deploy after the permission came back: %v, report %+v", err, rep2)
			}
			if v := e.aliasVersion(t, "a"); v == "1" {
				t.Fatal("the alias did not move to the new version")
			}
		})
	}
}
