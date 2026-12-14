package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func snapNamed(name string) model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{name: {Name: name, Exists: true, Versions: []string{"42"}}}}
}

// contract-13, the bug: the baseline Put works but the close fails, which left
// baselines/<svc>/<stage>/<gen+1>.json behind and every later close of that
// generation with other content failed with ErrAlreadyExists. With
// content-addressed keys the orphan is harmless: the next close puts its own
// content under its own key and closes, and STATE (not the generation) says
// which object is the baseline.
func TestCloseAfterOrphanBaselineWithDifferentContentCloses(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	s3c := newCloseS3()
	bl := baseline.NewS3(s3c, "b")

	// First attempt: the Put works, the close fails (the lease is not ours any more).
	orphan, err := bl.Put(t.Context(), "platform-test", "dev", closeGen+1, snapNamed("orphan"))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	failing := closeInput(model.DirectionForward)
	failing.Baseline = orphan
	failing.Fence.Epoch = closeEpoch - 1
	before := readCloseRows(t, s)
	if err := s.Close(t.Context(), failing); !errors.Is(err, ErrTransactionCanceled) {
		t.Fatalf("the first close must fail, got %v", err)
	}
	if after := readCloseRows(t, s); after.State.Generation != closeGen || after.State.BaselineRef != before.State.BaselineRef {
		t.Fatalf("a failed close changed STATE: %+v", after.State)
	}

	// A later attempt for the SAME generation with different content: no ErrAlreadyExists.
	good, err := bl.Put(t.Context(), "platform-test", "dev", closeGen+1, snapNamed("good"))
	if err != nil {
		t.Fatalf("Put after an orphan: %v", err)
	}
	if good.URI == orphan.URI {
		t.Fatal("different content reused the key of the orphan")
	}
	in := closeInput(model.DirectionForward)
	in.Baseline = good
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close after an orphan: %v", err)
	}

	// STATE holds the exact key and hash, and a reader that starts from STATE reads
	// that object only, never the orphan that has the same generation.
	st := mustGetState(t, s)
	if st.BaselineRef != good.URI || st.BaselineSHA256 != good.SHA256 || st.Generation != closeGen+1 {
		t.Fatalf("STATE = %d %q %q, want %d %q %q", st.Generation, st.BaselineRef, st.BaselineSHA256, closeGen+1, good.URI, good.SHA256)
	}
	s3c.gets = nil
	doc, err := bl.Get(t.Context(), "platform-test", "dev", baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatalf("Get from STATE: %v", err)
	}
	if _, ok := doc.Snapshot.Functions["good"]; !ok || len(doc.Snapshot.Functions) != 1 {
		t.Fatalf("read another baseline: %+v", doc.Snapshot)
	}
	loc, err := baseline.ParseURI(good.URI)
	if err != nil {
		t.Fatal(err)
	}
	if len(s3c.gets) != 1 || s3c.gets[0] != loc.Key {
		t.Fatalf("keys read %v, want only %s (the orphan is never read)", s3c.gets, loc.Key)
	}
}

// The same content put twice (a retry after a lost response) is one object and
// closes with the Ref of either call.
func TestCloseAfterIdempotentPutRetryIsOneObject(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	s3c := newCloseS3()
	bl := baseline.NewS3(s3c, "b")
	first, err := bl.Put(t.Context(), "platform-test", "dev", closeGen+1, snapNamed("same"))
	if err != nil {
		t.Fatal(err)
	}
	again, err := bl.Put(t.Context(), "platform-test", "dev", closeGen+1, snapNamed("same"))
	if err != nil || again.URI != first.URI || again.SHA256 != first.SHA256 {
		t.Fatalf("retry = %+v, %v; first %+v", again, err, first)
	}
	if len(s3c.objs) != 1 {
		t.Fatalf("%d objects, want 1", len(s3c.objs))
	}
	in := closeInput(model.DirectionForward)
	in.Baseline = again
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// STATE holds the exact key: the key carries the hash STATE holds next to it,
// and it is the generation the close produced. Nothing is rebuilt from the generation.
func TestCloseStateHoldsTheExactContentAddressedKey(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	closeFixture(t, s, model.DirectionForward)
	in := closeInput(model.DirectionForward)
	if err := s.Close(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	st := mustGetState(t, s)
	loc, err := baseline.ParseURI(st.BaselineRef)
	if err != nil {
		t.Fatalf("STATE.baselineRef is not a content-addressed key: %v", err)
	}
	if loc.SHA256 != st.BaselineSHA256 || loc.Generation != st.Generation || loc.Service != "platform-test" || loc.Stage != "dev" {
		t.Fatalf("STATE key %+v does not match generation %d and hash %s", loc, st.Generation, st.BaselineSHA256)
	}
	// Rollback closes the same way.
	s2, _, _ := newTestStore(t)
	closeFixture(t, s2, model.DirectionRollback)
	if err := s2.Close(t.Context(), closeInput(model.DirectionRollback)); err != nil {
		t.Fatal(err)
	}
	if st2 := mustGetState(t, s2); st2.BaselineRef != in.Baseline.URI || st2.BaselineSHA256 != in.Baseline.SHA256 {
		t.Fatalf("rollback STATE = %q %q", st2.BaselineRef, st2.BaselineSHA256)
	}
}

// The close refuses a Ref that is not the exact key of this close, before DynamoDB.
func TestCloseRejectsABaselineRefThatIsNotThisClose(t *testing.T) {
	t.Parallel()
	good := testRef(closeGen+1, "new")
	cases := map[string]func(in *CloseInput){
		"key without the hash (legacy <gen>.json)": func(in *CloseInput) {
			in.Baseline.URI = "s3://b/baselines/platform-test/dev/13.json"
		},
		"key of another generation":     func(in *CloseInput) { in.Baseline = testRef(closeGen+2, "new") },
		"key of the base generation":    func(in *CloseInput) { in.Baseline = testRef(closeGen, "new") },
		"key hash differs from the sha": func(in *CloseInput) { in.Baseline.SHA256 = testRef(closeGen+1, "other").SHA256 },
		"sha without a key hash": func(in *CloseInput) {
			in.Baseline.URI = "s3://b/" + baseline.Key("platform-test", "dev", closeGen+1, strings.Repeat("0", 64))
		},
		"key of another service": func(in *CloseInput) {
			in.Baseline.URI = "s3://b/" + baseline.Key("other-svc", "dev", closeGen+1, good.SHA256)
		},
		"key of another stage": func(in *CloseInput) {
			in.Baseline.URI = "s3://b/" + baseline.Key("platform-test", "prod", closeGen+1, good.SHA256)
		},
		"not an s3 uri": func(in *CloseInput) { in.Baseline.URI = "https://b/" + strings.TrimPrefix(good.URI, "s3://b/") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, g := newTestStore(t)
			closeFixture(t, s, model.DirectionForward)
			calls := g.Calls()
			in := closeInput(model.DirectionForward)
			mutate(&in)
			if _, err := CloseWrites(in); !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("CloseWrites = %v, want ErrInvalidInput", err)
			}
			if err := s.Close(t.Context(), in); !errors.Is(err, ErrInvalidInput) || g.Calls() != calls {
				t.Fatalf("Close = %v, calls %d -> %d: must be refused before DynamoDB", err, calls, g.Calls())
			}
			if st := mustGetState(t, s); st.Generation != closeGen {
				t.Fatalf("generation moved to %d", st.Generation)
			}
		})
	}
}

// The service is compared exactly, not as a suffix of the PK: "xsvc" is not "svc".
func TestValidateBaselineRefComparesServiceAndStageExactly(t *testing.T) {
	t.Parallel()
	ref := func(svc, stage string) baseline.Ref {
		sum := strings.Repeat("ab", 32)
		return baseline.Ref{URI: "s3://b/" + baseline.Key(svc, stage, 2, sum), SHA256: sum}
	}
	pk := model.PartitionKey("123456789012", "us-east-1", "xsvc", "dev")
	if err := ValidateBaselineRef(pk, ref("xsvc", "dev"), 2); err != nil {
		t.Fatalf("own ref refused: %v", err)
	}
	for name, r := range map[string]baseline.Ref{"suffix service": ref("svc", "dev"), "other stage": ref("xsvc", "de")} {
		if err := ValidateBaselineRef(pk, r, 2); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateBaselineRef("SERVICE#a#b#x#svc#dev", ref("svc", "dev"), 2); err == nil {
		t.Error("a PK with extra fields was accepted")
	}
	// Fields 3 and 4 are right (svc, dev) but there is a sixth one: it is not a service PK.
	if err := ValidateBaselineRef("SERVICE#a#b#svc#dev#x", ref("svc", "dev"), 2); err == nil {
		t.Error("a PK with a sixth field was accepted")
	}
	if err := ValidateBaselineRef("SERVICE#a#b#svc#dev", ref("svc", "dev"), 2); err != nil {
		t.Errorf("a well-formed PK was refused: %v", err)
	}
}
