package run

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	lambdasteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/lambda"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

var verifyNotApplied = func(context.Context) (bool, string, error) { return false, "", nil }

// notMoved: an executor that asked "a" to move (so the operation is past its first alias)
// while nothing moved: the aliases are all verified unmoved.
func notMoved(t *testing.T) (*env, *Session, *executor) {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1"))
	x := newExecutor(s)
	if err := x.start(); err != nil {
		t.Fatal(err)
	}
	for _, ps := range s.Plan.Steps { // up to the publish: the version exists, the alias has not moved
		if ps.Kind == model.StepPreflight {
			break
		}
		if err := x.step(ps); err != nil {
			t.Fatal(err)
		}
	}
	x.markAttempt("a")
	return e, s, x
}

func assertBlocked(t *testing.T, err error) {
	t.Helper()
	if !errors.As(err, new(*BlockedError)) || errors.As(err, new(*OperationFailedError)) {
		t.Fatalf("must block, not end FAILED: %v", err)
	}
}

// A FAILED UPDATE_ALIAS from a DEFINITE rejection (the call was refused, nothing is pending,
// and every alias of the run was read and found unmoved) ends the operation FAILED, like a
// move that a verify proved not applied.
func TestFailedCloseOfADefinitelyRejectedAliasMove(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepUpdateAlias, &lambdatypes.InvalidParameterValueException{Message: ptr("no")}, nil)
	_, err := x.failStep(serr)
	if !errors.As(err, new(*OperationFailedError)) || errors.As(err, new(*BlockedError)) {
		t.Fatalf("a definitely rejected move with the alias unmoved must end FAILED: %v", err)
	}
}

// A FAILED UPDATE_ALIAS that is NOT a definite rejection (a busy function that ran out of retries: it
// says nothing about the call) has no proof: it blocks.
func TestFailedCloseNeedsTheVerifyProof(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepUpdateAlias, errors.Join(engine.ErrRetriesExhausted, &lambdatypes.ResourceConflictException{Message: ptr("busy")}), nil)
	_, err := x.failStep(serr)
	assertBlocked(t, err)
}

// Only an UPDATE_ALIAS can end the operation FAILED: another kind of step verified not
// applied, with no alias moved, still blocks.
func TestFailedCloseIsOnlyForAnAliasMove(t *testing.T) {
	_, s, x := notMoved(t)
	serr := inject(t, s, model.StepSyncTriggers, errors.New("connection reset by peer"), verifyNotApplied)
	_, err := x.failStep(serr)
	assertBlocked(t, err)
}

// The renewal stops before the failed close releases the lease: a renewal after the
// release would be refused by the fence and cancel the context of a finished run.
func TestFailedCloseStopsTheRenewalFirst(t *testing.T) {
	_, x, _, serr := failCloseSetup(t, nil)
	if _, err := x.closeFailed(serr); !errors.As(err, new(*OperationFailedError)) {
		t.Fatalf("err = %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if cause := context.Cause(x.s.Ctx); cause != nil {
		t.Fatalf("the work context was canceled after the close: %v", cause)
	}
}

// The close carries the status the OP really has (PENDING here): without it the
// condition (RUNNING by default) would refuse the write.
func TestFailedCloseCarriesTheStatusOfTheOperation(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRunExec(t, e, e.execInput(h, "x1")) // the OP is PENDING: start() never ran
	x := newExecutor(s)
	serr := inject(t, s, model.StepUpdateAlias, errors.New("connection reset by peer"), verifyNotApplied)
	x.noteFailed()
	res, err := x.closeFailed(serr)
	if !errors.As(err, new(*OperationFailedError)) || res.Status != model.OpFailed {
		t.Fatalf("err = %v result %+v", err, res)
	}
}

// A request class this code does not know never starts an operation.
func TestOnlyNewAndOrphanRequestsStartAnOperation(t *testing.T) {
	for c, ok := range map[store.RequestClass]bool{
		store.RequestNew: true, store.RequestOrphan: true, store.RequestDone: false, store.RequestFailed: false,
		store.RequestResume: false, store.RequestInProgress: false, store.RequestPackageMismatch: false, store.RequestClass(99): false,
	} {
		if err := checkProceedClass(c); (err == nil) != ok {
			t.Errorf("class %d: err = %v, want ok=%v", c, err, ok)
		}
	}
}

// A mapping on $LATEST means the operation is NOT closed FAILED either.
func TestFailedCloseBlocksWhenAMappingDeliversToLatest(t *testing.T) {
	for name, lister := range map[string]esmLister{
		"mapping on $LATEST": {arns: []string{arnLatest}}, "unreadable": {err: errors.New("throttled")},
	} {
		t.Run(name, func(t *testing.T) {
			_, x, _, serr := failCloseSetup(t, nil)
			x.r.d.Clients.Lifecycle = lister
			_, err := x.closeFailed(serr)
			assertBlocked(t, err)
		})
	}
}

// No lister at all: nothing can be known about the mappings, so it blocks.
func TestNoMappingListerBlocksAnAppliedUpdate(t *testing.T) {
	_, s, x := movedA(t)
	s.r.d.Clients.Lifecycle = nil
	serr := inject(t, s, model.StepUpdateCode, fmt.Errorf("%w: x", lambdasteps.ErrLatestMismatch), nil)
	_, err := x.failStep(serr)
	assertBlocked(t, err)
}

// pagedLister serves the mappings of a function in pages.
type pagedLister struct{ pages map[string][][]string }

func (l pagedLister) ListEventSourceMappings(_ context.Context, in *lambda.ListEventSourceMappingsInput, _ ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	pages := l.pages[ptrVal(in.FunctionName)]
	i := 0
	if in.Marker != nil {
		for j := range pages {
			if marker(j) == *in.Marker {
				i = j
			}
		}
	}
	out := &lambda.ListEventSourceMappingsOutput{}
	if i < len(pages) {
		for _, a := range pages[i] {
			out.EventSourceMappings = append(out.EventSourceMappings, lambdatypes.EventSourceMappingConfiguration{FunctionArn: ptr(a)})
		}
		if i+1 < len(pages) {
			out.NextMarker = ptr(marker(i + 1))
		}
	}
	return out, nil
}

func marker(i int) string { return "page-" + string(rune('0'+i)) }

// The mappings are read in full (every page) and for every function that remains.
func TestMappingCheckReadsEveryPageAndEveryFunction(t *testing.T) {
	for name, tc := range map[string]map[string][][]string{
		"unqualified on the second page":     {"svc-dev-a": {{arnAlias}, {arnLatest}}},
		"unqualified on the second function": {"svc-dev-a": {{arnAlias}}, "svc-dev-b": {{"arn:aws:lambda:us-east-1:123456789012:function:svc-dev-b"}}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.serverlessFn("a", "code-a")
			e.serverlessFn("b", "code-b")
			e.seedService()
			h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b"})
			s := mustRunExec(t, e, e.execInput(h, "x1"))
			x := newExecutor(s)
			s.r.d.Clients.Lifecycle = pagedLister{pages: tc}
			if !x.latestIsReferenced() {
				t.Fatal("the unqualified mapping was missed")
			}
		})
	}
}
