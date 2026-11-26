package run

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// writeCounter counts the writes that reach DynamoDB.
type writeCounter struct {
	awsapi.DynamoDB
	n atomic.Int64
}

func (w *writeCounter) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (*dynamodb.PutItemOutput, error) {
	w.n.Add(1)
	return w.DynamoDB.PutItem(ctx, in, o...)
}

func (w *writeCounter) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (*dynamodb.UpdateItemOutput, error) {
	w.n.Add(1)
	return w.DynamoDB.UpdateItem(ctx, in, o...)
}

func (w *writeCounter) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (*dynamodb.DeleteItemOutput, error) {
	w.n.Add(1)
	return w.DynamoDB.DeleteItem(ctx, in, o...)
}

func (w *writeCounter) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (*dynamodb.TransactWriteItemsOutput, error) {
	w.n.Add(1)
	return w.DynamoDB.TransactWriteItems(ctx, in, o...)
}

// lambdaCalls is every call the Lambda fake has seen, reads included.
func (e *env) lambdaCalls() int {
	n := e.mutations()
	for _, m := range []string{"GetFunction", "GetFunctionConfiguration", "GetAlias", "ListVersionsByFunction", "ListAliases", "Invoke",
		"GetFunctionConcurrency", "GetProvisionedConcurrencyConfig", "GetFunctionEventInvokeConfig", "ListTags", "PutFunctionConcurrency"} {
		n += e.lam.CallCount(m)
	}
	return n
}

// blockedOp leaves a deploy blocked by a failed preflight whose process died, as the resume tests do, and returns the package hash
// and the operation.
func (e *env) blockedOp(t *testing.T) (hash, opID string) {
	t.Helper()
	e.serverlessFn("a", "code-a")
	e.seedService()
	hash = e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	e.blockHealth("a", "2")
	s, res, _ := execute(t, e, e.execInput(hash, "x1"))
	if res.Status != model.OpBlocked {
		t.Fatalf("setup: %+v", res)
	}
	e.die(s)
	e.lam.SetInvokeHandler(e.names["a"], "2", func(string, []byte) (fakes.InvokeResult, error) { return fakes.InvokeResult{}, nil })
	return hash, res.OpID
}

// setReleaseSHA writes (or, with "", removes) the commit the operation was created from.
func (e *env) setReleaseSHA(t *testing.T, opID, sha string) {
	t.Helper()
	op := e.op(t, opID)
	changes := []store.Change{store.Set("releaseSha", sha)}
	if sha == "" {
		changes = []store.Change{store.Set("status", op.Status), store.Remove("releaseSha")} // UpdateRow needs a Set
	}
	if err := e.store.Do(t.Context(), store.UpdateRow(op.Key, op.Revision, changes)); err != nil {
		t.Fatal(err)
	}
}

// refusedWithoutTouchingAnything runs a resume that must be refused for its release commit and proves it did nothing: no DynamoDB
// write of any kind, no call to Lambda or S3, no GitHub question, and no row changed. The package is tampered with and GitHub is
// down, so a resume that got past the commit check would fail with another error: the refusal comes BEFORE the package is verified and
// BEFORE the turn is taken.
func (e *env) refusedWithoutTouchingAnything(t *testing.T, opID, hash, checkout string) (Report, error) {
	t.Helper()
	if _, err := e.s3.PutObject(t.Context(), &s3.PutObjectInput{Bucket: ptr(rBucket), Key: ptr(pkgstore.ZipKey(rService, rStage, hash, "a")), Body: strings.NewReader("evil")}); err != nil {
		t.Fatal(err)
	}
	counter := &writeCounter{DynamoDB: e.flaky}
	st, err := store.New(counter, rTable, store.WithClock(e.clk.Now))
	if err != nil {
		t.Fatal(err)
	}
	d := e.execDeps()
	d.Store = st
	beforeState, beforeOp, beforeSteps := e.state(t), e.op(t, opID), e.steps(t, opID)
	calls, objects := e.lambdaCalls(), e.s3.ObjectCount(rBucket)

	in, gh := e.resumeInputWithoutCommit(t, hash)
	gh.SetError(errors.New("down"))
	in.CheckoutSHA = checkout
	rep, rerr := Resume(t.Context(), d, in)

	if n := counter.n.Load(); n != 0 {
		t.Fatalf("a refused resume wrote %d time(s) to DynamoDB", n)
	}
	if after := e.state(t); !reflect.DeepEqual(beforeState, after) {
		t.Fatalf("STATE changed: %+v -> %+v", beforeState, after)
	}
	if after := e.op(t, opID); !reflect.DeepEqual(beforeOp, after) {
		t.Fatalf("the operation changed: %+v -> %+v", beforeOp, after)
	}
	if after := e.steps(t, opID); !reflect.DeepEqual(beforeSteps, after) {
		t.Fatalf("the ledger changed: %d -> %d rows", len(beforeSteps), len(after))
	}
	if got := e.lambdaCalls(); got != calls {
		t.Fatalf("a refused resume called Lambda %d time(s)", got-calls)
	}
	if got := e.s3.ObjectCount(rBucket); got != objects {
		t.Fatalf("a refused resume wrote to S3: %d -> %d objects", objects, got)
	}
	if len(gh.Cancels()) != 0 {
		t.Fatalf("a refused resume asked GitHub to cancel a run: %v", gh.Cancels())
	}
	return rep, rerr
}

// Resume from another commit than the one that created the operation is refused with nothing written and no AWS call, and the message
// says from WHICH commit to run it: the operation's.
func TestResumeFromAnotherCommitIsRefusedWritingNothing(t *testing.T) {
	e := newEnv(t)
	hash, opID := e.blockedOp(t)
	if got := e.op(t, opID).ReleaseSHA; got != rSHA {
		t.Fatalf("setup: the deploy recorded commit %q, want %q", got, rSHA)
	}
	other := "fedcba9876543210fedcba9876543210fedcba98"

	rep, err := e.refusedWithoutTouchingAnything(t, opID, hash, other)
	if !errors.Is(err, recover.ErrResumeWrongRelease) {
		t.Fatalf("err = %v, want ErrResumeWrongRelease", err)
	}
	if rep.Result != "FAILED" || rep.ExitCode != ExitFailed {
		t.Fatalf("report = %+v", rep)
	}
	for _, want := range []string{"created from commit " + rSHA, "run resume from commit " + rSHA, "Nothing was written", other} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("the message lacks %q: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), rSecret) {
		t.Fatalf("the message carries a secret: %v", err)
	}
}

// A process with no GITHUB_SHA cannot show it runs from the commit of the operation: refused the same way.
func TestResumeWithoutACommitIsRefusedWritingNothing(t *testing.T) {
	e := newEnv(t)
	hash, opID := e.blockedOp(t)

	_, err := e.refusedWithoutTouchingAnything(t, opID, hash, "")
	if !errors.Is(err, recover.ErrResumeWrongRelease) || !strings.Contains(err.Error(), rSHA) || !strings.Contains(err.Error(), "GITHUB_SHA is not set") {
		t.Fatalf("err = %v", err)
	}
}

// An operation with no recorded commit (created before the field existed) has no commit to run from: no fallback, refused, whatever
// commit this process runs from; the way out is rollback or adopt.
func TestResumeOfAnOperationWithoutARecordedCommitIsRefusedWritingNothing(t *testing.T) {
	e := newEnv(t)
	hash, opID := e.blockedOp(t)
	e.setReleaseSHA(t, opID, "")
	if got := e.op(t, opID).ReleaseSHA; got != "" {
		t.Fatalf("setup: releaseSha = %q", got)
	}
	for name, checkout := range map[string]string{"a commit": rSHA, "no commit": ""} {
		t.Run(name, func(t *testing.T) {
			_, err := e.refusedWithoutTouchingAnything(t, opID, hash, checkout)
			if !errors.Is(err, recover.ErrResumeWrongRelease) {
				t.Fatalf("err = %v, want ErrResumeWrongRelease", err)
			}
			for _, want := range []string{"no recorded commit", "rollback", "adopt"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("the message lacks %q: %v", want, err)
				}
			}
		})
	}
}

// From the commit that created the operation the resume goes on, and the commit of the operation is never rewritten.
func TestResumeFromTheCommitOfTheOperationProceeds(t *testing.T) {
	e := newEnv(t)
	hash, opID := e.blockedOp(t)

	in, _ := e.resumeInput(t, hash)
	if in.CheckoutSHA != rSHA {
		t.Fatalf("setup: the resume runs from %q", in.CheckoutSHA)
	}
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if got := e.op(t, opID).ReleaseSHA; got != rSHA {
		t.Fatalf("the resume rewrote the commit of the operation: %q", got)
	}
}

// An interrupted onboarding has no OP row, so there is no commit to compare with; the OP#op-0 it creates records the commit of the process that
// finishes it (any valid commit, not necessarily the one that died).
func TestResumeOfAnInterruptedOnboardingRecordsTheCommitOfTheProcessThatFinishesIt(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"})
	e.onboardingDiedAfter(t, 0)
	in, _ := e.resumeInput(t, h)
	in.CheckoutSHA = "fedcba9876543210fedcba9876543210fedcba98"
	rep, err := Resume(t.Context(), e.execDeps(), in)
	if err != nil || rep.Result != "ADOPTED" {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if got := e.op(t, store.OnboardOpID).ReleaseSHA; got != in.CheckoutSHA {
		t.Fatalf("OP#op-0 records %q, want the commit of the process that finished it", got)
	}
}

// With no valid commit of its own the interrupted onboarding cannot create OP#op-0: refused at once, before any write, Lambda call,
// baseline or change of STATE (not late, in the closing write, after all that was done).
func TestResumeOfAnInterruptedOnboardingWithoutAValidCommitIsRefusedWritingNothing(t *testing.T) {
	for name, sha := range map[string]string{"empty": "", "short": "abc123", "uppercase": "0123456789ABCDEF0123456789ABCDEF01234567", "not hex": "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"})
			e.onboardingDiedAfter(t, 0)
			counter := &writeCounter{DynamoDB: e.flaky}
			st, err := store.New(counter, rTable, store.WithClock(e.clk.Now))
			if err != nil {
				t.Fatal(err)
			}
			d := e.execDeps()
			d.Store = st
			before, calls := e.state(t), e.lambdaCalls()
			e.markObjects()
			in, gh := e.resumeInputWithoutCommit(t, h)
			in.CheckoutSHA = sha
			_, err = Resume(t.Context(), d, in)
			if !errors.Is(err, ErrInvalidInput) || !errors.Is(err, store.ErrInvalidInput) || !strings.Contains(err.Error(), "GITHUB_SHA") {
				t.Fatalf("err = %v", err)
			}
			if n := counter.n.Load(); n != 0 {
				t.Fatalf("%d DynamoDB write(s)", n)
			}
			if after := e.state(t); after != before {
				t.Fatalf("STATE changed: %+v -> %+v", before, after)
			}
			if got := e.lambdaCalls(); got != calls {
				t.Fatalf("%d Lambda call(s)", got-calls)
			}
			e.requireNoNewObjects(t, "a refused onboarding resume")
			if len(gh.Cancels()) != 0 {
				t.Fatal("GitHub was asked to cancel a run")
			}
		})
	}
}
