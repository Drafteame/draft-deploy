package run

// T1c (DEV-851): helpers of the DynamoDB chaos tests (Annex A, "3. DynamoDB").
// Every identifier starts with cdb so that parallel T1 branches never clash.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// cdbFault is how a DynamoDB call fails.
type cdbFault int

const (
	// cdbThrottle: ProvisionedThroughputExceededException. The call is NOT applied.
	cdbThrottle cdbFault = iota + 1
	// cdbThrottleTx: a transaction canceled with a ThrottlingError reason per item, which is how
	// DynamoDB throttles TransactWriteItems. NOT applied. For non-transactional calls it behaves
	// as cdbThrottle.
	cdbThrottleTx
	// cdbTimeout: a client-side timeout. The call is NOT applied, but the caller cannot know.
	cdbTimeout
	// cdbUnavailable: HTTP 503 from the service. NOT applied.
	cdbUnavailable
	// cdbLostResponse: the call IS applied and the answer is lost (a timeout is returned).
	cdbLostResponse
)

// cdbWrite is one write of a DynamoDB call, reduced to what the rules look at.
type cdbWrite struct {
	kind     string // put, update, delete, check
	sk       string
	status   string         // put: the status of the row; update: the step status the write sets ("" if none)
	stepKind model.StepKind // put of a STEP row: its kind
	strs     []string       // update: the string values of the expression
}

func (w cdbWrite) has(s string) bool { return slices.Contains(w.strs, s) }

func (w cdbWrite) hasPrefix(p string) bool {
	return slices.ContainsFunc(w.strs, func(s string) bool { return strings.HasPrefix(s, p) })
}

func (w cdbWrite) isStep() bool { return strings.Contains(w.sk, "#STEP#") }

// cdbCall is one call to the DynamoDB client.
type cdbCall struct {
	op     string // GetItem, PutItem, UpdateItem, DeleteItem, Query, TransactWriteItems
	writes []cdbWrite
}

func (c cdbCall) isWrite() bool { return len(c.writes) > 0 }

// anyWrite: some write of the call satisfies f.
func (c cdbCall) anyWrite(f func(cdbWrite) bool) bool { return slices.ContainsFunc(c.writes, f) }

// cdbStepIntent matches the creation of the STEP row (the INTENT) of a kind ("" = any kind).
func cdbStepIntent(kind model.StepKind) func(cdbCall) bool {
	return func(c cdbCall) bool {
		return c.anyWrite(func(w cdbWrite) bool {
			return w.kind == "put" && w.isStep() && w.status == string(model.StepIntent) && (kind == "" || w.stepKind == kind)
		})
	}
}

// cdbStepClose matches the write that moves a STEP row to status. The write does not carry the
// kind of the step: cdbDDB remembers it from the INTENT, so kind "" means any.
func cdbStepClose(status model.StepStatus, kind model.StepKind) func(cdbCall) bool {
	return func(c cdbCall) bool {
		return c.anyWrite(func(w cdbWrite) bool {
			return w.kind == "update" && w.isStep() && w.status == string(status) && (kind == "" || w.stepKind == kind)
		})
	}
}

// cdbReservation matches the transaction that reserves the service: STATE + a new OP row.
func cdbReservation(c cdbCall) bool {
	return c.op == "TransactWriteItems" && c.anyWrite(func(w cdbWrite) bool {
		return w.kind == "put" && strings.HasPrefix(w.sk, "OP#") && !strings.Contains(w.sk[len("OP#"):], "#")
	})
}

// cdbPutStep matches the creation of a STEP row of a kind, whatever its status (a TAKEOVER row is
// born CONFIRMED).
func cdbPutStep(kind model.StepKind) func(cdbCall) bool {
	return func(c cdbCall) bool {
		return c.anyWrite(func(w cdbWrite) bool { return w.kind == "put" && w.isStep() && w.stepKind == kind })
	}
}

// cdbAnyStepWrite matches every write of the ledger: the INTENT and the closing of a step.
func cdbAnyStepWrite(c cdbCall) bool { return c.anyWrite(func(w cdbWrite) bool { return w.isStep() }) }

// cdbOpWrite matches the update of the OP row that changes its status and phase while the deploy runs (not the
// close, which also writes STATE).
func cdbOpWrite(c cdbCall) bool {
	return c.anyWrite(func(w cdbWrite) bool {
		return w.kind == "update" && strings.HasPrefix(w.sk, "OP#") && !w.isStep() && !strings.Contains(w.sk[len("OP#"):], "#") && w.has(string(model.OpRunning))
	}) && !c.anyWrite(func(w cdbWrite) bool { return w.kind == "update" && w.sk == model.SKState })
}

// cdbFunctionRows matches the creation of the FUNCTION rows (the classification of the plan).
func cdbFunctionRows(c cdbCall) bool {
	return c.anyWrite(func(w cdbWrite) bool { return w.kind == "put" && strings.Contains(w.sk, "#FUNCTION#") })
}

// cdbBaselineRows matches the update of a FUNCTION row (the alias baseline persisted before the first move).
func cdbBaselineRows(c cdbCall) bool {
	return c.anyWrite(func(w cdbWrite) bool { return w.kind == "update" && strings.Contains(w.sk, "#FUNCTION#") })
}

// cdbClose matches the transaction that closes the operation and releases the service: it writes the
// reference of the new baseline in STATE.
func cdbClose(c cdbCall) bool {
	return c.anyWrite(func(w cdbWrite) bool { return w.kind == "update" && w.sk == model.SKState && w.hasPrefix("s3://") })
}

// cdbEvent is a step write seen by cdbDDB, with the number of Lambda mutations at that instant.
type cdbEvent struct {
	what    string // "intent" or "close"
	sk      string
	status  string
	kind    model.StepKind
	applied bool
	lambda  int
}

type cdbRule struct {
	name  string
	match func(cdbCall) bool
	fault cdbFault
	skip  int // matching calls let through before the rule starts
	times int // calls that fail (0: every one from then on)
	// period, when > 0, makes the rule fail the first period-1 matching calls of every group of
	// period and let the last one through: a write that is retried gets through on its period-th try.
	period int
	seen   int
	hits   int
}

// cdbDDB wraps the DynamoDB of the environment with scripted failures. It also keeps the step
// writes it saw (cdbEvent) so a test can check the order between the ledger and Lambda.
type cdbDDB struct {
	awsapi.DynamoDB
	lambdaCount func() int // Lambda mutations so far (calls, including rejected ones)

	mu     sync.Mutex
	rules  []*cdbRule
	down   bool          // every call fails with a 503 while true
	onWrit func(cdbCall) // runs after a write that was applied, outside the lock
	kinds  map[string]model.StepKind
	events []cdbEvent
	calls  []cdbCall
}

func newCdbDDB(e *env) *cdbDDB {
	d := &cdbDDB{DynamoDB: e.ddb, lambdaCount: func() int {
		n := 0
		for _, c := range e.lambdaMutationCounts() {
			n += c
		}
		return n
	}, kinds: map[string]model.StepKind{}}
	e.flaky.DynamoDB = d
	return d
}

// add registers a rule and returns it (so the test can read how many calls it hit).
func (d *cdbDDB) add(name string, match func(cdbCall) bool, fault cdbFault, skip, times int) *cdbRule {
	d.mu.Lock()
	defer d.mu.Unlock()
	r := &cdbRule{name: name, match: match, fault: fault, skip: skip, times: times}
	d.rules = append(d.rules, r)
	return r
}

func (d *cdbDDB) setDown(down bool) { d.mu.Lock(); d.down = down; d.mu.Unlock() }

func (d *cdbDDB) clear() {
	d.mu.Lock()
	d.rules, d.down = nil, false
	d.mu.Unlock()
}

func (r *cdbRule) hitCount(d *cdbDDB) int { d.mu.Lock(); defer d.mu.Unlock(); return r.hits }

// afterWrite registers f to run after every call that wrote (and was applied).
func (d *cdbDDB) afterWrite(f func(cdbCall)) { d.mu.Lock(); d.onWrit = f; d.mu.Unlock() }

// callsOf counts the calls the client received that satisfy match.
func (d *cdbDDB) callsOf(match func(cdbCall) bool) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, c := range d.calls {
		if match(c) {
			n++
		}
	}
	return n
}

func cdbWritesOfItems(items []ddbtypes.TransactWriteItem) []cdbWrite {
	var out []cdbWrite
	for _, it := range items {
		switch {
		case it.Put != nil:
			out = append(out, cdbPut(it.Put.Item))
		case it.Update != nil:
			out = append(out, cdbUpdate(it.Update.Key, it.Update.ExpressionAttributeValues))
		case it.Delete != nil:
			out = append(out, cdbWrite{kind: "delete", sk: cdbS(it.Delete.Key["SK"])})
		case it.ConditionCheck != nil:
			out = append(out, cdbWrite{kind: "check", sk: cdbS(it.ConditionCheck.Key["SK"])})
		}
	}
	return out
}

func cdbS(v ddbtypes.AttributeValue) string {
	if s, ok := v.(*ddbtypes.AttributeValueMemberS); ok {
		return s.Value
	}
	return ""
}

func cdbPut(item map[string]ddbtypes.AttributeValue) cdbWrite {
	return cdbWrite{kind: "put", sk: cdbS(item["SK"]), status: cdbS(item["status"]), stepKind: model.StepKind(cdbS(item["kind"]))}
}

// cdbUpdate reads the step status an update sets: the values of the expression carry it (the
// condition holds the status the row had, so the closing statuses identify the write).
func cdbUpdate(key map[string]ddbtypes.AttributeValue, vals map[string]ddbtypes.AttributeValue) cdbWrite {
	w := cdbWrite{kind: "update", sk: cdbS(key["SK"])}
	for _, v := range vals {
		if str := cdbS(v); str != "" {
			w.strs = append(w.strs, str)
		}
	}
	for _, st := range []model.StepStatus{model.StepConfirmed, model.StepFailed, model.StepUnknown} {
		for _, v := range vals {
			if cdbS(v) == string(st) {
				w.status = string(st)
			}
		}
	}
	return w
}

// decide records the call and says which fault, if any, applies to it.
func (d *cdbDDB) decide(c cdbCall) (cdbFault, bool, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range c.writes {
		if c.writes[i].isStep() && c.writes[i].stepKind == "" {
			c.writes[i].stepKind = d.kinds[c.writes[i].sk]
		}
	}
	d.calls = append(d.calls, c)
	if d.down {
		return cdbUnavailable, true, true
	}
	for _, r := range d.rules {
		if !r.match(c) {
			continue
		}
		r.seen++
		if r.seen <= r.skip {
			continue
		}
		if r.period > 0 && (r.seen-r.skip)%r.period == 0 {
			continue
		}
		if r.times > 0 && r.hits >= r.times {
			continue
		}
		r.hits++
		return r.fault, true, false
	}
	return 0, false, false
}

func (d *cdbDDB) record(c cdbCall, applied bool) {
	d.mu.Lock()
	var hook func(cdbCall)
	for _, w := range c.writes {
		if !w.isStep() {
			continue
		}
		ev := cdbEvent{sk: w.sk, status: w.status, kind: w.stepKind, applied: applied, lambda: d.lambdaCount()}
		switch {
		case w.kind == "put" && w.status == string(model.StepIntent):
			ev.what = "intent"
			d.kinds[w.sk] = w.stepKind
		case w.kind == "update":
			ev.what, ev.kind = "close", d.kinds[w.sk]
		default:
			continue
		}
		d.events = append(d.events, ev)
	}
	if applied {
		hook = d.onWrit
	}
	d.mu.Unlock()
	if hook != nil {
		hook(c)
	}
}

// run applies the fault to one call. send forwards the call to the real fake.
func (d *cdbDDB) run(c cdbCall, send func() error, throttleTx func() error) error {
	fault, fail, down := d.decide(c)
	if !fail {
		err := send()
		d.record(c, err == nil)
		return err
	}
	switch {
	case down || fault == cdbUnavailable:
		d.record(c, false)
		return cdbAPIError(c.op, "ServiceUnavailable", "chaos: DynamoDB is not answering", http.StatusServiceUnavailable, smithy.FaultServer)
	case fault == cdbThrottleTx && throttleTx != nil:
		d.record(c, false)
		return throttleTx()
	case fault == cdbThrottle || fault == cdbThrottleTx:
		d.record(c, false)
		return &smithy.OperationError{ServiceID: "DynamoDB", OperationName: c.op,
			Err: &smithy.GenericAPIError{Code: "ProvisionedThroughputExceededException", Message: "chaos: throughput exceeded", Fault: smithy.FaultClient}}
	case fault == cdbTimeout:
		d.record(c, false)
		return &cdbTimeoutError{op: c.op}
	default: // cdbLostResponse
		err := send()
		d.record(c, err == nil)
		if err != nil {
			return err // the call itself was refused: report the real answer
		}
		return &cdbTimeoutError{op: c.op, lost: true}
	}
}

func cdbAPIError(op, code, msg string, status int, f smithy.ErrorFault) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status, Status: http.StatusText(status)}},
			Err:      &smithy.OperationError{ServiceID: "DynamoDB", OperationName: op, Err: &smithy.GenericAPIError{Code: code, Message: msg, Fault: f}},
		},
	}
}

// cdbTimeoutError is a net.Error that timed out and unwraps to os.ErrDeadlineExceeded, like a
// client-side timeout.
type cdbTimeoutError struct {
	op   string
	lost bool
}

func (e *cdbTimeoutError) Error() string {
	if e.lost {
		return e.op + ": chaos timeout (the response was lost after the call was applied)"
	}
	return e.op + ": chaos timeout"
}
func (e *cdbTimeoutError) Timeout() bool   { return true }
func (e *cdbTimeoutError) Temporary() bool { return true }
func (e *cdbTimeoutError) Unwrap() error   { return os.ErrDeadlineExceeded }

func (d *cdbDDB) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (out *dynamodb.GetItemOutput, err error) {
	err = d.run(cdbCall{op: "GetItem"}, func() (e error) { out, e = d.DynamoDB.GetItem(ctx, in, o...); return }, nil)
	return out, err
}

func (d *cdbDDB) Query(ctx context.Context, in *dynamodb.QueryInput, o ...func(*dynamodb.Options)) (out *dynamodb.QueryOutput, err error) {
	err = d.run(cdbCall{op: "Query"}, func() (e error) { out, e = d.DynamoDB.Query(ctx, in, o...); return }, nil)
	return out, err
}

func (d *cdbDDB) PutItem(ctx context.Context, in *dynamodb.PutItemInput, o ...func(*dynamodb.Options)) (out *dynamodb.PutItemOutput, err error) {
	c := cdbCall{op: "PutItem", writes: []cdbWrite{cdbPut(in.Item)}}
	err = d.run(c, func() (e error) { out, e = d.DynamoDB.PutItem(ctx, in, o...); return }, nil)
	return out, err
}

func (d *cdbDDB) UpdateItem(ctx context.Context, in *dynamodb.UpdateItemInput, o ...func(*dynamodb.Options)) (out *dynamodb.UpdateItemOutput, err error) {
	c := cdbCall{op: "UpdateItem", writes: []cdbWrite{cdbUpdate(in.Key, in.ExpressionAttributeValues)}}
	err = d.run(c, func() (e error) { out, e = d.DynamoDB.UpdateItem(ctx, in, o...); return }, nil)
	return out, err
}

func (d *cdbDDB) DeleteItem(ctx context.Context, in *dynamodb.DeleteItemInput, o ...func(*dynamodb.Options)) (out *dynamodb.DeleteItemOutput, err error) {
	c := cdbCall{op: "DeleteItem", writes: []cdbWrite{{kind: "delete", sk: cdbS(in.Key["SK"])}}}
	err = d.run(c, func() (e error) { out, e = d.DynamoDB.DeleteItem(ctx, in, o...); return }, nil)
	return out, err
}

func (d *cdbDDB) TransactWriteItems(ctx context.Context, in *dynamodb.TransactWriteItemsInput, o ...func(*dynamodb.Options)) (out *dynamodb.TransactWriteItemsOutput, err error) {
	c := cdbCall{op: "TransactWriteItems", writes: cdbWritesOfItems(in.TransactItems)}
	throttle := func() error {
		reasons := make([]ddbtypes.CancellationReason, len(in.TransactItems))
		for i := range reasons {
			reasons[i] = ddbtypes.CancellationReason{Code: aws.String("ThrottlingError"), Message: aws.String("chaos: throttled")}
		}
		return &ddbtypes.TransactionCanceledException{Message: aws.String("Transaction cancelled, please refer cancellation reasons for specific reasons"), CancellationReasons: reasons}
	}
	err = d.run(c, func() (e error) { out, e = d.DynamoDB.TransactWriteItems(ctx, in, o...); return }, throttle)
	return out, err
}

// cdbRequireLedgerBeforeAWS checks the order the whole design rests on: Lambda is only mutated
// inside the window of an open step, that is after its INTENT was written and before the next
// write of the ledger. Concretely, between two consecutive applied step writes the number of Lambda
// mutations can only grow when the first one is an INTENT, and nothing may mutate before the first
// INTENT. base is the number of mutations before the run; final the number now.
func (d *cdbDDB) cdbRequireLedgerBeforeAWS(t *testing.T, base, final int) {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	prev, prevIntent := base, false
	var last string
	for _, ev := range d.events {
		if !ev.applied {
			continue
		}
		if ev.lambda != prev && !prevIntent {
			t.Fatalf("Lambda was mutated (%d -> %d calls) with no open step: the change did not follow an INTENT (before %s)", prev, ev.lambda, ev.sk)
		}
		prev, prevIntent, last = ev.lambda, ev.what == "intent", ev.sk
	}
	if final != prev && !prevIntent {
		t.Fatalf("Lambda was mutated (%d -> %d calls) after %s with no open step", prev, final, last)
	}
}

// cdbLambda reports to a hook after a mutating Lambda call returned. It lets a test change the world
// at the exact moment AWS has applied the change and the process has not written anything yet.
type cdbLambda struct {
	awsapi.Lambda
	mu    sync.Mutex
	after map[string]func()
}

func newCdbLambda(inner awsapi.Lambda) *cdbLambda {
	return &cdbLambda{Lambda: inner, after: map[string]func(){}}
}

// afterNext runs f once, right after the next successful call to method returns.
func (l *cdbLambda) afterNext(method string, f func()) {
	l.mu.Lock()
	l.after[method] = f
	l.mu.Unlock()
}

func (l *cdbLambda) fire(method string, err error) {
	if err != nil {
		return
	}
	l.mu.Lock()
	f := l.after[method]
	delete(l.after, method)
	l.mu.Unlock()
	if f != nil {
		f()
	}
}

func (l *cdbLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := l.Lambda.UpdateAlias(ctx, in, o...)
	l.fire("UpdateAlias", err)
	return out, err
}

func (l *cdbLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	out, err := l.Lambda.PublishVersion(ctx, in, o...)
	l.fire("PublishVersion", err)
	return out, err
}

func (l *cdbLambda) UpdateFunctionCode(ctx context.Context, in *lambda.UpdateFunctionCodeInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	out, err := l.Lambda.UpdateFunctionCode(ctx, in, o...)
	l.fire("UpdateFunctionCode", err)
	return out, err
}

func (l *cdbLambda) UpdateFunctionConfiguration(ctx context.Context, in *lambda.UpdateFunctionConfigurationInput, o ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	out, err := l.Lambda.UpdateFunctionConfiguration(ctx, in, o...)
	l.fire("UpdateFunctionConfiguration", err)
	return out, err
}

// cdbDeps is execDeps with the Lambda hook in place. Call it before Run: the Kit holds the client.
func (e *env) cdbDeps() (Deps, *cdbLambda) {
	d := e.execDeps()
	lam := newCdbLambda(d.Clients.Lambda)
	d.Clients.Lambda = lam
	return d, lam
}

// cdbService is a migrated service with the functions (generation 1, baseline, alias live on version 1)
// and a package of generation 1 that changes the code of every one of them.
func cdbService(t *testing.T, keys ...string) (*env, string) {
	t.Helper()
	e := newEnv(t)
	fns := make([]pkgFn, 0, len(keys))
	for _, k := range keys {
		e.serverlessFn(k, "code-"+k)
		fns = append(fns, pkgFn{key: k, code: "code-" + k + "2"})
	}
	e.seedService()
	return e, e.uploadPkg(i64(1), fns...)
}

// cdbFacts is what a deploy leaves in AWS and in the table that a test compares with the control.
type cdbFacts struct {
	mutations    map[string]int
	aliases      map[string]string
	versions     map[string]int
	objects      int
	generation   int64
	availability model.Availability
	active       string
	leaseOwner   string
	// ledger lists the steps that change traffic or code (UPDATE_CODE and UPDATE_ALIAS), in order, as
	// "KIND function STATUS". A resume re-walks the steps whose effect is already in AWS and records them again
	// (PUBLISH_VERSION, PREFLIGHT) without calling AWS, so the whole ledger of a resumed operation is longer than
	// the control's; these two kinds are never repeated.
	ledger []string
}

// cdbLedger is the ledger of an operation reduced to UPDATE_CODE and UPDATE_ALIAS (see cdbFacts.ledger).
func (e *env) cdbLedger(t *testing.T, opID string) []string {
	t.Helper()
	var out []string
	for _, r := range e.steps(t, opID) {
		if r.Kind == model.StepUpdateCode || r.Kind == model.StepUpdateAlias {
			out = append(out, fmt.Sprintf("%s %s %s", r.Kind, r.Function, r.Status))
		}
	}
	return out
}

// cdbRequireClean fails when a step of the operation is left open (INTENT or UNKNOWN) or FAILED. The one
// exception: a step with no effect on AWS (PREFLIGHT, VALIDATE_*) that a dead process left INTENT is closed
// FAILED without reading AWS and run again as a new step; that is how a resume resolves it.
func (e *env) cdbRequireClean(t *testing.T, opID string) {
	t.Helper()
	for _, r := range e.steps(t, opID) {
		switch {
		case r.Status == model.StepConfirmed:
		case r.Status == model.StepFailed && (r.Kind == model.StepPreflight || r.Kind == model.StepValidateStage || r.Kind == model.StepValidateService):
		default:
			t.Fatalf("step %s (%s) is %s after the operation closed", r.SK, r.Kind, r.Status)
		}
	}
}

func (e *env) cdbFacts(t *testing.T, opID string, keys ...string) cdbFacts {
	t.Helper()
	st := e.state(t)
	f := cdbFacts{ledger: e.cdbLedger(t, opID), mutations: e.lambdaMutationCounts(), aliases: map[string]string{}, versions: map[string]int{}, objects: e.s3.ObjectCount(rBucket),
		generation: st.Generation, availability: st.Availability, active: st.ActiveOperationID, leaseOwner: st.LeaseOwner}
	for _, k := range keys {
		f.aliases[k] = e.aliasVersion(t, k)
		f.versions[k] = len(e.versionsOf(t, k))
	}
	return f
}

func (f cdbFacts) requireEqual(t *testing.T, what string, want cdbFacts) {
	t.Helper()
	if !maps.Equal(f.mutations, want.mutations) {
		t.Fatalf("%s: Lambda mutations = %v, the control made %v (a call was repeated or skipped)", what, f.mutations, want.mutations)
	}
	if !maps.Equal(f.aliases, want.aliases) || !maps.Equal(f.versions, want.versions) {
		t.Fatalf("%s: aliases %v versions %v, the control left %v and %v", what, f.aliases, f.versions, want.aliases, want.versions)
	}
	if !slices.Equal(f.ledger, want.ledger) {
		t.Fatalf("%s: ledger\n got %v\nwant %v", what, f.ledger, want.ledger)
	}
	if f.objects != want.objects || f.generation != want.generation || f.availability != want.availability || f.active != want.active || f.leaseOwner != want.leaseOwner {
		t.Fatalf("%s: objects %d generation %d %s active %q owner %q, the control left %d %d %s %q %q", what,
			f.objects, f.generation, f.availability, f.active, f.leaseOwner, want.objects, want.generation, want.availability, want.active, want.leaseOwner)
	}
}

// cdbControl deploys the same service with ONE process and no failure and returns what it left.
func cdbControl(t *testing.T, keys ...string) cdbFacts {
	t.Helper()
	e, h := cdbService(t, keys...)
	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "control"))
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("control deploy: %v (%+v)", err, rep)
	}
	return e.cdbFacts(t, rep.OperationID, keys...)
}

// cdbSnapshot is what must not change when a deploy is refused before it touched anything.
type cdbSnapshot struct {
	mutations map[string]int
	objects   int
	rows      int
	state     model.State
}

// cdbTake reads the snapshot; the table must be reachable.
func (e *env) cdbTake(t *testing.T) cdbSnapshot {
	t.Helper()
	return cdbSnapshot{mutations: e.lambdaMutationCounts(), objects: e.s3.ObjectCount(rBucket), rows: e.ddb.Len(), state: e.state(t)}
}

func (s cdbSnapshot) requireSame(t *testing.T, what string, now cdbSnapshot) {
	t.Helper()
	if !maps.Equal(s.mutations, now.mutations) {
		t.Fatalf("%s: Lambda was mutated: %v -> %v", what, s.mutations, now.mutations)
	}
	if s.objects != now.objects || s.rows != now.rows || s.state != now.state {
		t.Fatalf("%s: the table or the bucket changed: %d objects %d rows %+v -> %d objects %d rows %+v", what, s.objects, s.rows, s.state, now.objects, now.rows, now.state)
	}
}

// cdbRun is Run with the Session finished at cleanup.
func cdbRun(t *testing.T, d Deps, in Input) *Session {
	t.Helper()
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	return s
}

// cdbRerun lets the lease of the dead process expire and resumes the operation from another one
// (GitHub says run 4821/1 ended), as a re-run of the failed job does once DynamoDB is back.
func (e *env) cdbRerun(t *testing.T, d Deps, hash string) (Report, error) {
	t.Helper()
	e.clk.Advance(store.LeaseDuration + time.Minute)
	in, _ := e.resumeInput(t, hash)
	return Resume(t.Context(), d, in)
}

// cdbSkewStore is a store whose clock is ahead of the world: the process behind it sees every lease
// of the others as expired, which is what a process that woke up late (or one with a fast clock) does.
func (e *env) cdbSkewStore(t *testing.T, ahead time.Duration) *store.Store {
	t.Helper()
	st, err := store.New(e.flaky, rTable, store.WithClock(func() time.Time { return e.clk.Now().Add(ahead) }))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// cdbNoSplit fails when the alias of the function still splits traffic between two versions.
func (e *env) cdbNoSplit(t *testing.T, key string) {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live")})
	if err != nil {
		t.Fatal(err)
	}
	if out.RoutingConfig != nil && len(out.RoutingConfig.AdditionalVersionWeights) > 0 {
		t.Fatalf("the alias of %s splits traffic: %v", key, out.RoutingConfig.AdditionalVersionWeights)
	}
}

// cdbTakeOver makes another process take the turn of the service: its clock is ahead, so it sees the lease as
// expired. A renewal of the old holder that lands between the read and the write moves the expiry the takeover is
// conditioned on; the takeover then simply reads again.
func (e *env) cdbTakeOver(t *testing.T, owner store.Owner) *store.Lease {
	t.Helper()
	st := e.cdbSkewStore(t, 10*time.Minute)
	for range 50 {
		l, err := st.TakeOver(t.Context(), rPK, owner)
		if err == nil {
			return l
		}
		if !errors.Is(err, store.ErrConditionFailed) {
			t.Fatalf("takeover: %v", err)
		}
	}
	t.Fatal("takeover: the old holder kept renewing")
	return nil
}

// cdbDelete removes a row of the service by hand, bypassing every client of the deploy (what a person with access
// to the table can do).
func (e *env) cdbDelete(t *testing.T, sk string) {
	t.Helper()
	_, err := e.ddb.DeleteItem(t.Context(), &dynamodb.DeleteItemInput{TableName: aws.String(rTable),
		Key: map[string]ddbtypes.AttributeValue{"PK": &ddbtypes.AttributeValueMemberS{Value: rPK}, "SK": &ddbtypes.AttributeValueMemberS{Value: sk}}})
	if err != nil {
		t.Fatalf("delete %s: %v", sk, err)
	}
}

// cdbPutRaw writes a row by hand, as a person (or a bug) could.
func (e *env) cdbPutRaw(t *testing.T, item map[string]ddbtypes.AttributeValue) {
	t.Helper()
	item["PK"] = &ddbtypes.AttributeValueMemberS{Value: rPK}
	if _, err := e.ddb.PutItem(t.Context(), &dynamodb.PutItemInput{TableName: aws.String(rTable), Item: item}); err != nil {
		t.Fatalf("put: %v", err)
	}
}

// cdbAdopt runs `adopt` of the service as the command does (GitHub says run 4821/1 ended).
func (e *env) cdbAdopt(t *testing.T) (recover.AdoptResult, error) {
	t.Helper()
	gh := fakes.NewGitHub()
	gh.SetRun(resumeRepo, 4821, 1, awsapi.RunCompleted)
	return recover.RunAdopt(t.Context(), recover.AdoptRunDeps{
		AdoptDeps: recover.AdoptDeps{Store: e.store, Baseline: e.bl, Observe: func(ctx context.Context, targets []observe.Target) (model.Snapshot, error) {
			return e.observe(ctx, "live", targets)
		}},
		GitHub: gh,
	}, recover.AdoptRequest{PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "chaos-tester", Reason: "the history of the service was lost",
		Repo: resumeRepo, Owner: resumeOwner(t), PollEvery: time.Second, WaitMax: 3 * time.Second, Sleep: func(context.Context, time.Duration) error { return nil }})
}
