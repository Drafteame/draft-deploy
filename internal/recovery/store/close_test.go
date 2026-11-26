package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

const (
	closeOwner = "exec-1"
	closeEpoch = int64(4)
	closeGen   = int64(12)
)

var closeFuncs = []string{"api", "worker"}

// closeFixture seeds a service mid-deploy: STATE BUSY under (exec-1, 4) at
// generation 12 with baseline 12, OP op-X RUNNING at revision 3, and two
// FUNCTION rows at revision 1.
func closeFixture(t *testing.T, s *Store, direction model.Direction) {
	t.Helper()
	st := testState(closeOwner, closeEpoch)
	st.ActiveOperationID = "op-X"
	st.BaselineRef = testRef(closeGen, "old").URI
	st.BaselineSHA256 = testRef(closeGen, "old").SHA256
	mustDo(t, s, Create(st))
	op := testOp("op-X", 3, model.OpRunning)
	op.Direction = direction
	op.BaseGeneration = closeGen
	op.Phase = model.PhaseValidatingService
	if direction == model.DirectionRollback {
		op.Status = model.OpRollingBack
		op.Phase = model.PhaseRestoring
	}
	mustDo(t, s, Create(op))
	for _, fn := range closeFuncs {
		mustDo(t, s, Create(model.FunctionRow{
			Key:            model.Key{PK: testPK, SK: model.FunctionSK("op-X", fn)},
			Classification: model.ClassCodeOnly, Revision: 1,
		}))
	}
}

// testRef returns the Ref baseline.Put would return for generation gen and the
// content labelled label (the key is content-addressed: gen-<sha256>.json).
func testRef(gen int64, label string) baseline.Ref {
	sum := sha256.Sum256([]byte(label))
	hexSum := hex.EncodeToString(sum[:])
	return baseline.Ref{
		URI:    "s3://b/" + baseline.Key("platform-test", "dev", gen, hexSum),
		SHA256: hexSum, ETag: "etag",
	}
}

func closeInput(direction model.Direction) CloseInput {
	in := CloseInput{
		PK: testPK, OpID: "op-X", OpRevision: 3,
		Fence:          Fence{Owner: closeOwner, Epoch: closeEpoch},
		BaseGeneration: closeGen,
		Baseline:       testRef(closeGen+1, "new"),
		Direction:      direction,
	}
	for _, fn := range closeFuncs {
		in.Functions = append(in.Functions, CloseFunction{Name: fn, Revision: 1, Classification: model.ClassNoop})
	}
	return in
}

// closeRows is every row the close can touch, to compare before and after.
type closeRows struct {
	State model.State
	Op    model.Op
	Funcs []model.FunctionRow
}

func readCloseRows(t *testing.T, s *Store) closeRows {
	t.Helper()
	fns, err := s.ListFunctions(t.Context(), testPK, "op-X")
	if err != nil {
		t.Fatalf("ListFunctions: %v", err)
	}
	return closeRows{State: mustGetState(t, s), Op: mustGetOp(t, s, "op-X"), Funcs: fns}
}

func assertClosed(t *testing.T, got closeRows, final model.OpStatus) {
	t.Helper()
	st := got.State
	if st.Generation != closeGen+1 || st.BaselineRef != testRef(closeGen+1, "new").URI || st.BaselineSHA256 != testRef(closeGen+1, "new").SHA256 {
		t.Errorf("STATE generation/baseline = %d %q %q", st.Generation, st.BaselineRef, st.BaselineSHA256)
	}
	if st.Availability != model.AvailabilityAvailable || st.LeaseOwner != "" || st.ActiveOperationID != "" || st.LeaseExpiresAt != 0 || st.LeaseRunID != "" {
		t.Errorf("lease not released: %+v", st)
	}
	if st.LeaseEpoch != closeEpoch {
		t.Errorf("leaseEpoch = %d, want it kept at %d", st.LeaseEpoch, closeEpoch)
	}
	if op := got.Op; op.Status != final || op.Phase != model.PhaseDone || op.ClosedGeneration != closeGen+1 || op.Revision != 4 {
		t.Errorf("OP = %+v", op)
	}
	for _, f := range got.Funcs {
		if f.Classification != model.ClassNoop || f.Revision != 2 {
			t.Errorf("FUNCTION %s = %+v", f.SK, f)
		}
	}
}

func TestCloseSucceeds(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	if err := s.Close(t.Context(), closeInput(model.DirectionForward)); err != nil {
		t.Fatalf("Close: %v", err)
	}
	assertClosed(t, readCloseRows(t, s), model.OpSucceeded)
}

// TestCloseIsAtomic: one condition fails (a FUNCTION row with another revision)
// and no row changes: not STATE, not OP, not the other FUNCTION row.
func TestCloseIsAtomic(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	before := readCloseRows(t, s)

	in := closeInput(model.DirectionForward)
	in.Functions[1].Revision = 7 // stale: the row is at revision 1
	err := s.Close(t.Context(), in)

	var tce *TransactionCanceledError
	if !errors.Is(err, ErrTransactionCanceled) || !errors.As(err, &tce) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	want := []string{codeNone, codeNone, codeNone, codeConditionalCheckFailed}
	for i, r := range tce.Reasons {
		if r.Code != want[i] {
			t.Errorf("reason %d (%s) = %s, want %s", i, r.Key.SK, r.Code, want[i])
		}
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("a failed close changed rows:\nbefore %+v\nafter  %+v", before, after)
	}
}

// TestCloseIsAtomicForEachCondition fails each operation in turn.
func TestCloseIsAtomicForEachCondition(t *testing.T) {
	t.Parallel()
	type tc struct {
		input func(in *CloseInput)
		setup func(t *testing.T, s *Store) // changes a row after the fixture
		dir   model.Direction
	}
	cases := map[string]tc{
		"state generation": {input: func(in *CloseInput) {
			in.BaseGeneration, in.Baseline = closeGen-1, testRef(closeGen, "new") // a consistent but stale plan
		}},
		"state fence": {input: func(in *CloseInput) { in.Fence.Epoch = closeEpoch - 1 }},
		"op revision": {input: func(in *CloseInput) { in.OpRevision = 9 }},
		"function":    {input: func(in *CloseInput) { in.Functions[0].Revision = 9 }},
		// STATE belongs to another op with the same generation and our fence.
		"activeOperationId": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch}, []Change{Set("activeOperationId", "op-Y")}))
		}},
		// The OP is in another status (and the direction matches).
		"op status": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("status", model.OpBlocked)}))
		}, input: func(in *CloseInput) { in.OpRevision = 4 }},
		// An explicit FromStatus that matches, but the OP goes the other way.
		"op direction": {dir: model.DirectionRollback, input: func(in *CloseInput) {
			in.Direction, in.FromStatus, in.FinalStatus = model.DirectionForward, model.OpRollingBack, model.OpSucceeded
		}},
		// OP written for another base generation, STATE still at ours.
		"op baseGeneration": {setup: func(t *testing.T, s *Store) {
			mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("baseGeneration", closeGen-1)}))
		}, input: func(in *CloseInput) { in.OpRevision = 4 }},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			dir := c.dir
			if dir == "" {
				dir = model.DirectionForward
			}
			closeFixture(t, s, dir)
			if c.setup != nil {
				c.setup(t, s)
			}
			before := readCloseRows(t, s)
			in := closeInput(model.DirectionForward)
			if c.input != nil {
				c.input(&in)
			}
			if err := s.Close(t.Context(), in); !errors.Is(err, ErrTransactionCanceled) {
				t.Fatalf("err = %v, want ErrTransactionCanceled", err)
			}
			if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
				t.Fatalf("rows changed:\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}
}

// TestCloseRejectsStaleGeneration (CH-04.2): the caller planned against
// generation 11 but STATE is at 12 under our own fence.
func TestCloseRejectsStaleGeneration(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	before := readCloseRows(t, s)
	in := closeInput(model.DirectionForward)
	in.BaseGeneration, in.Baseline = closeGen-1, testRef(closeGen, "new") // a consistent but stale plan
	err := s.Close(t.Context(), in)
	var tce *TransactionCanceledError
	if !errors.As(err, &tce) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if !tce.Reasons[0].ConditionFailed() {
		t.Fatalf("STATE reason = %s, want the condition to fail there", tce.Reasons[0].Code)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("a stale generation changed rows")
	}
}

// TestCloseWithStaleEpochCannotWrite (CH-01.6): a frozen process wakes up after
// takeover (epoch 5, owner exec-2) and tries to close with epoch 4.
func TestCloseWithStaleEpochCannotWrite(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
		[]Change{Set("leaseOwner", "exec-2"), Set("leaseEpoch", closeEpoch+1)}))
	before := readCloseRows(t, s)

	err := s.Close(t.Context(), closeInput(model.DirectionForward))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	after := readCloseRows(t, s)
	if fmt.Sprint(after) != fmt.Sprint(before) || after.State.LeaseOwner != "exec-2" {
		t.Fatalf("the old epoch wrote: %+v", after)
	}
}

// TestCloseRetryAfterAppliedCloseIsIdempotent: the transaction was applied and
// the response lost; the retry is recognised as ours, and changes nothing.
func TestCloseRetryAfterAppliedCloseIsIdempotent(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
	first := readCloseRows(t, s)
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("retry = %v, want idempotent success", err)
	}
	if again := readCloseRows(t, s); fmt.Sprint(again) != fmt.Sprint(first) {
		t.Fatalf("the retry changed rows: %+v", again)
	}
	assertClosed(t, first, model.OpSucceeded)
}

func TestCloseLostResponseThenRetry(t *testing.T) {
	t.Parallel()
	s, lost := newLostStore(t, false)
	closeFixture(t, s, model.DirectionForward)
	lost.arm()
	in := closeInput(model.DirectionForward)
	if err := s.Close(t.Context(), in); err == nil || errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("first call = %v, want an ambiguous timeout", err)
	}
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("retry = %v, want idempotent success", err)
	}
	assertClosed(t, readCloseRows(t, s), model.OpSucceeded)
}

// TestCloseRetryWhenAnotherClosedFails (CH-04.5): our close was never applied;
// another process closed the same op's service, then acquired it again.
func TestCloseRetryWhenAnotherClosedFails(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	// Another closer got in first with its own baseline, and a new deploy
	// acquired the lease (epoch 5).
	other := closeInput(model.DirectionForward)
	other.Baseline = testRef(closeGen+1, "other")
	if err := s.Close(t.Context(), other); err != nil {
		t.Fatalf("other close: %v", err)
	}
	mustDo(t, s, UpdateState(testPK, Fence{Owner: "", Epoch: closeEpoch},
		[]Change{Set("leaseOwner", "exec-9"), Set("leaseEpoch", closeEpoch+1), Set("availability", model.AvailabilityBusy), Set("activeOperationId", "op-Y")}))
	before := readCloseRows(t, s)

	err := s.Close(t.Context(), closeInput(model.DirectionForward))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) || after.State.BaselineSHA256 != testRef(closeGen+1, "other").SHA256 {
		t.Fatalf("the loser changed rows: %+v", after)
	}
}

// TestCloseRetryAfterLeaseReleasedElsewhereIsNotOurs: STATE looks released (no
// owner, same epoch) but our OP was not closed by us: not an own write.
func TestCloseRetryAfterLeaseReleasedElsewhereIsNotOurs(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch},
		[]Change{Remove("leaseOwner"), Remove("activeOperationId"), Set("availability", model.AvailabilityAvailable)}))
	if err := s.Close(t.Context(), closeInput(model.DirectionForward)); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if st := mustGetState(t, s); st.Generation != closeGen {
		t.Fatalf("generation = %d, nothing should have closed", st.Generation)
	}
}

// TestCloseRollback: the same OP with direction ROLLBACK closes the same way
// (new generation, new baseline, lease released) and ends ROLLED_BACK.
func TestCloseRollback(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionRollback)
	in := closeInput(model.DirectionRollback)
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
	got := readCloseRows(t, s)
	assertClosed(t, got, model.OpRolledBack)
	if got.Op.Direction != model.DirectionRollback {
		t.Errorf("direction = %s, must stay ROLLBACK", got.Op.Direction)
	}
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("rollback retry = %v", err)
	}
}

// TestCloseDirectionMustMatchTheOp: a FORWARD close of a ROLLBACK op is refused
// and changes nothing.
func TestCloseDirectionMustMatchTheOp(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionRollback)
	before := readCloseRows(t, s)
	if err := s.Close(t.Context(), closeInput(model.DirectionForward)); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("rows changed")
	}
}

func TestCloseWithoutFunctionsAndWithOpChanges(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	// An adopt-style close: from BLOCKED to ADOPTED with the actor recorded.
	mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{Set("status", model.OpBlocked)}))
	in := closeInput(model.DirectionForward)
	in.OpRevision = 4
	in.Functions = nil
	in.FromStatus, in.FinalStatus = model.OpBlocked, model.OpAdopted
	in.OpChanges = []Change{Set("adoptActor", "role/oncall"), Set("adoptReason", "base deleted")}
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
	op := mustGetOp(t, s, "op-X")
	if op.Status != model.OpAdopted || op.AdoptActor != "role/oncall" || op.ClosedGeneration != closeGen+1 {
		t.Fatalf("op = %+v", op)
	}
}

// TestCloseTooLarge: more FUNCTION rows than one transaction takes.
func TestCloseTooLarge(t *testing.T) {
	t.Parallel()
	in := closeInput(model.DirectionForward)
	in.Functions = nil
	for i := range MaxTransactItems - 1 { // STATE + OP + 99 = 101
		in.Functions = append(in.Functions, CloseFunction{Name: fmt.Sprintf("fn%03d", i), Classification: model.ClassNoop})
	}
	_, err := CloseWrites(in)
	var big *CloseTooLargeError
	if !errors.Is(err, ErrCloseTooLarge) || !errors.As(err, &big) || big.Operations != 101 || big.Max != MaxTransactItems {
		t.Fatalf("err = %v, want ErrCloseTooLarge with 101 operations", err)
	}
	s, fake, g := newTestStore(t)
	if err := s.Close(t.Context(), in); !errors.Is(err, ErrCloseTooLarge) || g.Calls() != 0 || fake.Len() != 0 {
		t.Fatalf("Close = %v, calls %d: must fail before touching DynamoDB", err, g.Calls())
	}
	// The biggest close that fits: STATE + OP + 98 FUNCTION rows.
	in.Functions = in.Functions[:MaxTransactItems-2]
	if ws, err := CloseWrites(in); err != nil || len(ws) != MaxTransactItems {
		t.Fatalf("CloseWrites = %d writes, %v; want %d", len(ws), err, MaxTransactItems)
	}
}

func TestCloseRejectsInvalidInput(t *testing.T) {
	t.Parallel()
	cases := map[string]func(in *CloseInput){
		"no baseline":       func(in *CloseInput) { in.Baseline = baseline.Ref{} },
		"no baseline sha":   func(in *CloseInput) { in.Baseline.SHA256 = "" },
		"no owner":          func(in *CloseInput) { in.Fence.Owner = "" },
		"no direction":      func(in *CloseInput) { in.Direction = "" },
		"final not final":   func(in *CloseInput) { in.FinalStatus = model.OpRunning },
		"final FAILED":      func(in *CloseInput) { in.FinalStatus = model.OpFailed },
		"no op":             func(in *CloseInput) { in.OpID = "" },
		"function no class": func(in *CloseInput) { in.Functions[0].Classification = "" },
	}
	// OpChanges may not touch what the close owns (Set, Remove or Incr).
	for _, attr := range []string{"status", "phase", "closedGeneration", "revision", "direction", "baseGeneration"} {
		cases["opchange set "+attr] = func(in *CloseInput) { in.OpChanges = []Change{Set(attr, "x")} }
		cases["opchange remove "+attr] = func(in *CloseInput) { in.OpChanges = []Change{Remove(attr)} }
		cases["opchange incr "+attr] = func(in *CloseInput) { in.OpChanges = []Change{Incr(attr, 1)} }
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			in := closeInput(model.DirectionForward)
			mutate(&in)
			if _, err := CloseWrites(in); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("err = %v, want ErrInvalidInput", err)
			}
		})
	}
}

// TestCloseWritesComposeInsideAnotherTransaction: the Write form is what S6, R4
// and R5 run inside their own Transact, next to a write of their own.
func TestCloseWritesComposeInsideAnotherTransaction(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	in.Functions = nil
	ws, err := CloseWrites(in)
	if err != nil {
		t.Fatal(err)
	}
	extra := Create(model.Request{Key: model.Key{PK: testPK, SK: model.RequestSK("h9")}, OperationID: "op-X"})
	if err := s.Transact(t.Context(), append(ws, extra)...); err != nil {
		t.Fatalf("Transact: %v", err)
	}
	if _, err := s.GetRequest(t.Context(), testPK, "h9"); err != nil {
		t.Fatalf("the caller's own write was not applied: %v", err)
	}
}

// TestCloseReferencedBaselineCanBeReread: the baseline put before the close is
// read back through STATE's baselineRef and baselineSha256 with baseline.Get.
func TestCloseReferencedBaselineCanBeReread(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	bl := baseline.NewS3(newCloseS3(), "b")
	snap := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"api": {Name: "api", Exists: true, Versions: []string{"42"}}}}
	ref, err := bl.Put(t.Context(), "platform-test", "dev", closeGen+1, snap)
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	in := closeInput(model.DirectionForward)
	in.Baseline = ref
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st := mustGetState(t, s)
	if st.BaselineRef != ref.URI || st.BaselineSHA256 != ref.SHA256 {
		t.Fatalf("STATE references %q %q, want %q %q", st.BaselineRef, st.BaselineSHA256, ref.URI, ref.SHA256)
	}
	doc, err := bl.Get(t.Context(), "platform-test", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil || doc.Snapshot.Functions["api"].Versions[0] != "42" || doc.Generation != st.Generation {
		t.Fatalf("Get = %+v, %v", doc, err)
	}
	if _, err := bl.Get(t.Context(), "platform-test", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: strings.Repeat("0", 64)}); !errors.Is(err, baseline.ErrIntegrity) {
		t.Fatalf("a wrong sha must fail with ErrIntegrity, got %v", err)
	}
}

// closeS3 is a minimal in-memory S3 for the baseline store. baseline.Put and
// baseline.Get only use PutObject and GetObject here; HeadObject is never called
// on these paths, so it answers NotFound.
type closeS3 struct {
	mu   sync.Mutex
	objs map[string][]byte
	gets []string // keys read
}

var _ awsapi.S3 = (*closeS3)(nil)

func newCloseS3() *closeS3 { return &closeS3{objs: map[string][]byte{}} }

func (f *closeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	k := aws.ToString(in.Bucket) + "/" + aws.ToString(in.Key)
	if _, ok := f.objs[k]; ok && aws.ToString(in.IfNoneMatch) == "*" {
		return nil, &smithy.GenericAPIError{Code: "PreconditionFailed"}
	}
	f.objs[k] = body
	return &s3.PutObjectOutput{ETag: aws.String(`"etag"`)}, nil
}

func (f *closeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets = append(f.gets, aws.ToString(in.Key))
	b, ok := f.objs[aws.ToString(in.Bucket)+"/"+aws.ToString(in.Key)]
	if !ok {
		return nil, &s3types.NoSuchKey{}
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(b)), ETag: aws.String(`"etag"`)}, nil
}

func (f *closeS3) HeadObject(context.Context, *s3.HeadObjectInput, ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	return nil, &s3types.NotFound{}
}

// TestCloseRetryWhenAnotherCloserWonWithAnotherBaseline (probe C): another
// closer with the same fence got in first with a different baseline. STATE is
// released with the same owner and epoch our close would leave, but not with our
// values, so our retry is not an own write.
func TestCloseRetryWhenAnotherCloserWonWithAnotherBaseline(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	other := closeInput(model.DirectionForward)
	other.Baseline = testRef(closeGen+1, "other")
	if err := s.Close(t.Context(), other); err != nil {
		t.Fatalf("other close: %v", err)
	}
	before := readCloseRows(t, s)
	if err := s.Close(t.Context(), closeInput(model.DirectionForward)); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("retry = %v, want ErrTransactionCanceled (not ours)", err)
	}
	if after := readCloseRows(t, s); fmt.Sprint(after) != fmt.Sprint(before) || after.State.BaselineSHA256 != testRef(closeGen+1, "other").SHA256 {
		t.Fatalf("the loser changed rows: %+v", after)
	}
}

// TestCloseRetryWhenStateWasReleasedWithoutClose (probe D2): STATE was released
// without a close (generation unchanged) and the OP was closed by someone else
// with values identical to ours. The OP looks ours but STATE does not, so the
// transaction is not a replay.
func TestCloseRetryWhenStateWasReleasedWithoutClose(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	mustDo(t, s, UpdateState(testPK, Fence{Owner: closeOwner, Epoch: closeEpoch}, []Change{
		Remove("leaseOwner"), Remove("leaseExpiresAt"), Remove("leaseRunId"), Remove("activeOperationId"),
		Set("availability", model.AvailabilityAvailable), Set("baselineRef", testRef(closeGen+1, "new").URI), Set("baselineSha256", testRef(closeGen+1, "new").SHA256),
	}))
	mustDo(t, s, UpdateRow(opKey("op-X"), 3, []Change{
		Set("status", model.OpSucceeded), Set("phase", model.PhaseDone), Set("closedGeneration", closeGen+1),
	}))
	in := closeInput(model.DirectionForward)
	in.Functions = nil
	if err := s.Close(t.Context(), in); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("retry = %v, want ErrTransactionCanceled (not ours)", err)
	}
	if st := mustGetState(t, s); st.Generation != closeGen {
		t.Fatalf("generation = %d: nothing must have closed", st.Generation)
	}
}

// TestCloseStateWriteMatchesLeaseReleaseWrite: the STATE write of the close is
// S2's Lease.ReleaseWrite(extra...) plus the two close conditions. The
// replica below is that function's body (S2, lease.go); if it changes, this
// fails.
func TestCloseStateWriteMatchesLeaseReleaseWrite(t *testing.T) {
	t.Parallel()
	in := closeInput(model.DirectionForward)
	ws, err := CloseWrites(in)
	if err != nil {
		t.Fatal(err)
	}
	releaseWrite := func(f Fence, extra ...Change) []Change {
		return append([]Change{
			Remove("leaseOwner"), Remove("leaseExpiresAt"), Remove("leaseRunId"), Remove("activeOperationId"),
			Set("availability", model.AvailabilityAvailable),
		}, extra...)
	}
	want := UpdateState(testPK, in.Fence, releaseWrite(in.Fence,
		Set("generation", closeGen+1), Set("baselineRef", in.Baseline.URI), Set("baselineSha256", in.Baseline.SHA256)),
		Eq("generation", in.BaseGeneration), Eq("activeOperationId", in.OpID))
	got := ws[0]
	if got.expr != want.expr || got.cond != want.cond || !reflect.DeepEqual(got.names, want.names) || !reflect.DeepEqual(got.vals, want.vals) {
		t.Fatalf("STATE write differs from ReleaseWrite(extra...):\n got %+v\nwant %+v", got, want)
	}
}
