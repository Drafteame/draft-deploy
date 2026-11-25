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
