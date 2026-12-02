package store

import (
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// seedRequestOp writes REQUEST#<hash> -> opID and the OP row with status.
func seedRequestOp(t *testing.T, s *Store, hash, opID string, status model.OpStatus) {
	t.Helper()
	mustDo(t, s, Create(testOp(opID, 1, status)))
	mustDo(t, s, CreateRequestWrite(testPK, hash, opID))
}

// seedState writes a STATE row holding the lease on opID until expiresAt.
func seedState(t *testing.T, s *Store, opID string, expiresAt int64) {
	t.Helper()
	st := testState("exec-1", 4)
	st.ActiveOperationID = opID
	st.LeaseExpiresAt = expiresAt
	mustDo(t, s, Create(st))
}

func TestRerunResumesSameOp(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-4821")

	// First run: the request is new, it registers op-X.
	first, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil || first.Class != RequestNew {
		t.Fatalf("first resolve = %+v, %v; want RequestNew", first, err)
	}
	seedRequestOp(t, s, hash, "op-X", model.OpRunning)

	// CI re-run with the same --request-id: same hash, same operation.
	again, err := s.ResolveRequest(t.Context(), testPK, RequestHash("run-4821"))
	if err != nil {
		t.Fatal(err)
	}
	if again.Class != RequestResume || again.OperationID != "op-X" || again.Op.Status != model.OpRunning {
		t.Fatalf("re-run resolve = %+v; want RequestResume of op-X (RUNNING)", again)
	}
	// And it does not open another one: the second registration loses.
	created, existing, err := s.RegisterRequest(t.Context(), testPK, hash, "op-Y")
	if err != nil || created || existing.OperationID != "op-X" {
		t.Fatalf("RegisterRequest = %v, %+v, %v; want not created, op-X", created, existing, err)
	}
}

func TestConcurrentRegisterOneCreatesTheOtherFindsIt(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-4821")
	ids := []string{"op-A", "op-B"}
	type result struct {
		created bool
		got     string
		err     error
	}
	res := make([]result, len(ids))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			c, row, err := s.RegisterRequest(t.Context(), testPK, hash, id)
			res[i] = result{c, row.OperationID, err}
		}()
	}
	close(start)
	wg.Wait()

	winners := 0
	var winner string
	for i, r := range res {
		if r.err != nil {
			t.Fatalf("racer %d: %v", i, r.err)
		}
		if r.created {
			winners++
			winner = ids[i]
		}
	}
	if winners != 1 {
		t.Fatalf("winners = %d, want exactly 1 (%+v)", winners, res)
	}
	for i, r := range res {
		if r.got != winner {
			t.Errorf("racer %d saw operationId %q, want the winner's %q", i, r.got, winner)
		}
	}
	row, err := s.GetRequest(t.Context(), testPK, hash)
	if err != nil || row.OperationID != winner {
		t.Fatalf("stored = %+v, %v; want %q", row, err, winner)
	}
}

func TestResolveRequestClosedOpIsDone(t *testing.T) {
	t.Parallel()
	for _, status := range []model.OpStatus{model.OpSucceeded, model.OpRolledBack, model.OpCancelled, model.OpAdopted} {
		t.Run(string(status), func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			hash := RequestHash("run-1")
			op := testOp("op-X", 3, status)
			op.ClosedGeneration = 13
			mustDo(t, s, Create(op))
			mustDo(t, s, CreateRequestWrite(testPK, hash, "op-X"))
			// A live lease on another operation must not matter.
			seedState(t, s, "op-other", testNow.UnixMilli()+1000)

			got, err := s.ResolveRequest(t.Context(), testPK, hash)
			if err != nil {
				t.Fatal(err)
			}
			if got.Class != RequestDone || got.OperationID != "op-X" || got.Op.Status != status || got.Op.ClosedGeneration != 13 {
				t.Fatalf("resolve = %+v; want RequestDone with the closed op", got)
			}
		})
	}
}

func TestResolveRequestLeaseHeldIsInProgress(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpRunning)
	seedState(t, s, "op-X", testNow.UnixMilli()+1)

	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class != RequestInProgress || got.RunID != "4821/1" || got.OperationID != "op-X" {
		t.Fatalf("resolve = %+v; want RequestInProgress in run 4821/1", got)
	}
	if got.LeaseExpiresAt != testNow.UnixMilli()+1 {
		t.Errorf("LeaseExpiresAt = %d", got.LeaseExpiresAt)
	}
}

func TestResolveRequestExpiredLeaseIsResume(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpRunning)
	seedState(t, s, "op-X", testNow.UnixMilli()) // expires exactly now: not live

	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class != RequestResume || got.State.LeaseRunID != "4821/1" {
		t.Fatalf("resolve = %+v; want RequestResume carrying the previous holder's run", got)
	}
}

func TestResolveRequestLeaseOnOtherOpIsResume(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpBlocked)
	seedState(t, s, "op-other", testNow.UnixMilli()+300000)

	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class != RequestResume {
		t.Fatalf("class = %v; the live lease is on another op, so this one is resumable (S2 decides)", got.Class)
	}
}

func TestResolveRequestWithoutStateIsResume(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpPending)
	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil || got.Class != RequestResume {
		t.Fatalf("resolve = %+v, %v; want RequestResume", got, err)
	}
}

func TestResolveRequestOrphan(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	hash := RequestHash("run-1")
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-ghost"))

	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class != RequestOrphan || got.OperationID != "op-ghost" {
		t.Fatalf("resolve = %+v; want RequestOrphan pointing at op-ghost", got)
	}
	if fake.Len() != 1 {
		t.Errorf("rows = %d; the store must not delete or create anything", fake.Len())
	}
}

func TestResolveRequestRejectsBadInput(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	if _, err := s.ResolveRequest(t.Context(), testPK, ""); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty hash: %v, want ErrInvalidInput", err)
	}
	if _, err := s.ResolveRequest(t.Context(), "", RequestHash("x")); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty pk: %v, want ErrInvalidInput", err)
	}
	if err := s.Do(t.Context(), CreateRequestWrite(testPK, "", "op-X")); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty hash write: %v, want ErrInvalidInput", err)
	}
	if err := s.Do(t.Context(), CreateRequestWrite(testPK, RequestHash("x"), "")); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("empty op write: %v, want ErrInvalidInput", err)
	}
}

func TestRequestHash(t *testing.T) {
	t.Parallel()
	const id = "backend-ci/run-4821/secret-looking-id"
	h := RequestHash(id)
	if h != RequestHash(id) {
		t.Error("hash is not deterministic")
	}
	if h == RequestHash(id+"x") || h == RequestHash("other") {
		t.Error("different ids must hash differently")
	}
	if len(h) != 64 || strings.Trim(h, "0123456789abcdef") != "" {
		t.Errorf("hash = %q, want 64 lowercase hex characters", h)
	}
	if strings.Contains(h, "4821") || strings.Contains(h, "backend") {
		t.Errorf("hash %q leaks the id", h)
	}
	if RequestHash("") != "" {
		t.Error("empty id means no id: the hash must be empty")
	}
	// Pinned: changing the algorithm would orphan every stored REQUEST row.
	if got := RequestHash("a"); got != "a4d440c3dc4d4a2dc350a5374cd1ac17b6767580fe961a500ceff831db7c384a" {
		t.Errorf("RequestHash(a) = %s", got)
	}
}

func TestCreateRequestWriteKeys(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	hash := RequestHash("run-1")
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-X"))
	it, ok := fake.Get(testPK, model.RequestSK(hash))
	if !ok {
		t.Fatalf("no row at %s %s", testPK, model.RequestSK(hash))
	}
	if strAttr(it, "operationId") != "op-X" {
		t.Errorf("item = %v", it)
	}
}

// The write is conditional (rule 1) and a test makes it fail (PLAN 9).
func TestCreateRequestWriteFailsWhenRowExists(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-A"))
	err := s.Do(t.Context(), CreateRequestWrite(testPK, hash, "op-B"))
	var cf *ConditionFailedError
	if !errors.Is(err, ErrConditionFailed) || !errors.As(err, &cf) {
		t.Fatalf("err = %v, want ErrConditionFailed", err)
	}
	var cur model.Request
	if err := cf.Decode(&cur); err != nil || cur.OperationID != "op-A" {
		t.Fatalf("current = %+v, %v; want op-A", cur, err)
	}
	// Same row again is an own write (idempotent).
	if err := s.Do(t.Context(), CreateRequestWrite(testPK, hash, "op-A")); err != nil {
		t.Fatalf("identical create = %v, want nil", err)
	}
}

// In one transaction with the OP, a loser creates neither row (rule 2).
func TestCreateRequestWriteInTransaction(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	hash := RequestHash("run-1")
	if err := s.Transact(t.Context(), Create(testOp("op-A", 1, model.OpPending)), CreateRequestWrite(testPK, hash, "op-A")); err != nil {
		t.Fatal(err)
	}
	err := s.Transact(t.Context(), Create(testOp("op-B", 1, model.OpPending)), CreateRequestWrite(testPK, hash, "op-B"))
	if !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("err = %v, want ErrTransactionCanceled", err)
	}
	if _, ok := fake.Get(testPK, model.OpSK("op-B")); ok {
		t.Error("loser left an OP behind")
	}
	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil || got.OperationID != "op-A" {
		t.Fatalf("resolve = %+v, %v; want op-A", got, err)
	}
}

func seedPkgOp(t *testing.T, s *Store, hash string, status model.OpStatus, pkg string) {
	t.Helper()
	op := testOp("op-X", 1, status)
	op.PackageRef = pkg
	mustDo(t, s, Create(op))
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-X"))
}

func TestResolveRequestPackage(t *testing.T) {
	t.Parallel()
	const old, fresh = "s3://b/pkg-1/manifest.json", "s3://b/pkg-2/manifest.json"
	tests := []struct {
		name   string
		status model.OpStatus
		pkg    string
		opts   []ResolveOption
		want   RequestClass
	}{
		{"open same package", model.OpRunning, old, []ResolveOption{WithExpectedPackage(old)}, RequestResume},
		{"open other package", model.OpRunning, old, []ResolveOption{WithExpectedPackage(fresh)}, RequestPackageMismatch},
		{"done other package", model.OpSucceeded, old, []ResolveOption{WithExpectedPackage(fresh)}, RequestPackageMismatch},
		{"done same package", model.OpSucceeded, old, []ResolveOption{WithExpectedPackage(old)}, RequestDone},
		{"no option open", model.OpRunning, old, nil, RequestResume},
		{"no option done", model.OpSucceeded, old, nil, RequestDone},
		{"failed same package", model.OpFailed, old, []ResolveOption{WithExpectedPackage(old)}, RequestFailed},
		{"failed other package", model.OpFailed, old, []ResolveOption{WithExpectedPackage(fresh)}, RequestPackageMismatch},
		{"empty packageRef", model.OpPending, "", []ResolveOption{WithExpectedPackage(fresh)}, RequestResume},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, _, _ := newTestStore(t)
			hash := RequestHash("run-1")
			seedPkgOp(t, s, hash, tt.status, tt.pkg)
			got, err := s.ResolveRequest(t.Context(), testPK, hash, tt.opts...)
			if err != nil {
				t.Fatal(err)
			}
			if got.Class != tt.want {
				t.Fatalf("class = %v, want %v", got.Class, tt.want)
			}
			if tt.want == RequestPackageMismatch && (got.ExpectedPackage != fresh || got.Op.PackageRef != old || got.OperationID != "op-X") {
				t.Errorf("mismatch details = %+v", got)
			}
		})
	}
}

func TestResolveRequestReleasedLeaseIsNotInProgress(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpBlocked)
	st := testState("", 4)
	st.ActiveOperationID = "op-X"
	st.LeaseExpiresAt = testNow.UnixMilli() + 300000
	mustDo(t, s, Create(st))
	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil || got.Class != RequestResume {
		t.Fatalf("resolve = %+v, %v; want RequestResume (no leaseOwner)", got, err)
	}
}

func TestResolveRequestBlockedOpWithLiveLeaseIsInProgress(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	hash := RequestHash("run-1")
	seedRequestOp(t, s, hash, "op-X", model.OpBlocked)
	seedState(t, s, "op-X", testNow.UnixMilli()+300000)
	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil || got.Class != RequestInProgress {
		t.Fatalf("resolve = %+v, %v; want RequestInProgress", got, err)
	}
}

// contract-12: an OP FAILED + the same request is RequestFailed, NEVER RequestDone
// (a re-run must not exit 0 when the deploy was not applied). It carries the
// original reason and step, writes nothing and ignores a live lease elsewhere.
func TestResolveRequestFailedOpIsNeverDone(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	hash := RequestHash("run-1")
	op := testOp("op-X", 4, model.OpFailed)
	op.FailReason, op.FailedStep = model.FailVerifiedNotApplied, 9
	mustDo(t, s, Create(op))
	mustDo(t, s, CreateRequestWrite(testPK, hash, "op-X"))
	seedState(t, s, "op-other", testNow.UnixMilli()+1000)
	rows := fake.Len()

	got, err := s.ResolveRequest(t.Context(), testPK, hash)
	if err != nil {
		t.Fatal(err)
	}
	if got.Class == RequestDone {
		t.Fatal("a FAILED op must never resolve as RequestDone (exit 0)")
	}
	if got.Class != RequestFailed || got.OperationID != "op-X" || got.Op.Status != model.OpFailed ||
		got.FailReason != model.FailVerifiedNotApplied || got.FailedStep != 9 {
		t.Fatalf("resolve = %+v; want RequestFailed with reason and step", got)
	}
	if got.Class.String() != "FAILED" || fake.Len() != rows {
		t.Fatalf("string %q, rows %d -> %d", got.Class, rows, fake.Len())
	}
}
