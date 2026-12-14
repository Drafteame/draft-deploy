package recover

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// liveOp is an operation that closed generation 7 (the one statusTestState reports).
func liveOp(pk, id string, kind model.OpKind, status model.OpStatus) model.Op {
	op := statusTestOp(pk, id, status)
	op.Kind, op.Phase, op.BaseGeneration, op.ClosedGeneration = kind, model.PhaseDone, 6, 7
	return op
}

// liveAt is an operation that closed generation closed, leaving from base.
func liveAt(pk, id string, kind model.OpKind, status model.OpStatus, base, closed int64) model.Op {
	op := liveOp(pk, id, kind, status)
	op.BaseGeneration, op.ClosedGeneration = base, closed
	return op
}

func sp(s string) *string { return &s }

func liveStatus(t *testing.T, e *statusEnv) ServiceStatus {
	t.Helper()
	got, err := statusReader(e).Service(t.Context(), statusReq("orders", "prod"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStatusLiveNullWhenNotRegisteredOrNeverClosed(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	got, err := statusReader(e).Service(t.Context(), statusReq("ghost", "dev"))
	if err != nil || got.Live != nil {
		t.Fatalf("unregistered: live %+v err %v", got.Live, err)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || !strings.Contains(out.String(), `"live": null`) {
		t.Fatalf("JSON must carry live: null, err %v:\n%s", err, out.String())
	}

	e.put(statusTestState(statusTestPK("orders", "prod"), model.AvailabilityAvailable, ""))
	if got := liveStatus(t, e); got.Live != nil || len(got.Warnings) != 0 {
		t.Fatalf("no operation closed the generation: live %+v warnings %v", got.Live, got.Warnings)
	}
}

func TestStatusLiveIsTheOperationThatClosedTheGeneration(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""))
	older := liveOp(pk, "op-old", model.OpKindDeploy, model.OpSucceeded)
	older.BaseGeneration, older.ClosedGeneration, older.Actor = 5, 6, "someone-else"
	op := liveOp(pk, "op-live", model.OpKindDeploy, model.OpSucceeded)
	op.Actor, op.Branch, op.Trigger = "octocat", "feat/live-owner", "manual"
	op.ReleaseSHA, op.ReleaseVersion = strings.Repeat("a", 40), "v1.2.3"
	op.ClosedAt = time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC).UnixMilli()
	e.put(older, op)

	got := liveStatus(t, e)
	want := StatusLive{
		Actor: sp("octocat"), Branch: sp("feat/live-owner"), Trigger: sp("manual"), ReleaseSHA: sp(strings.Repeat("a", 40)), ReleaseVersion: sp("v1.2.3"),
		FinishedAt: sp("2026-12-14T10:30:00Z"), Generation: 7, Kind: model.OpKindDeploy, Status: model.OpSucceeded,
	}
	if got.Live == nil || !reflect.DeepEqual(*got.Live, want) {
		t.Fatalf("live = %+v, want %+v", got.Live, want)
	}
	if got.Live.RolledBackAt != nil || got.Live.RolledBackBy != nil {
		t.Fatalf("a deploy that succeeded rolled nothing back: %+v", got.Live)
	}

	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SchemaVersion int                        `json:"schemaVersion"`
		Live          map[string]json.RawMessage `json:"live"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 {
		t.Fatalf("the object is additive: schemaVersion = %d", doc.SchemaVersion)
	}
	for _, k := range []string{"actor", "branch", "trigger", "releaseSha", "releaseVersion", "finishedAt", "generation"} {
		if _, ok := doc.Live[k]; !ok {
			t.Errorf("live lacks %q: %s", k, out.String())
		}
	}

	out.Reset()
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "Live:         octocat (manual), branch feat/live-owner, commit aaaaaaa") {
		t.Fatalf("text: err %v\n%s", err, out.String())
	}
}

// A row written before actor, branch, trigger and closedAt existed is still read: what it never recorded is null.
func TestStatusLiveOfAnOldRowIsNullWhatItNeverRecorded(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), liveOp(pk, "op-old", model.OpKindDeploy, model.OpSucceeded))

	got := liveStatus(t, e)
	l := got.Live
	if l == nil || l.Actor != nil || l.Branch != nil || l.Trigger != nil || l.FinishedAt != nil || l.Generation != 7 {
		t.Fatalf("live = %+v", l)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Live map[string]json.RawMessage `json:"live"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"actor", "branch", "trigger", "finishedAt", "releaseSha", "releaseVersion"} {
		if string(doc.Live[k]) != "null" {
			t.Errorf("an unrecorded %q must be null: %s", k, out.String())
		}
	}
	for _, k := range []string{"rolledBackBy", "rolledBackAt"} {
		if _, ok := doc.Live[k]; ok {
			t.Errorf("%q only appears after a rollback: %s", k, out.String())
		}
	}
	out.Reset()
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "unknown actor") {
		t.Fatalf("text: err %v\n%s", err, out.String())
	}
}

// aliceDeploy is a successful deploy of generation 6, by alice, from feat/alice.
func aliceDeploy(pk string) model.Op {
	op := liveAt(pk, "op-alice", model.OpKindDeploy, model.OpSucceeded, 5, 6)
	op.Actor, op.Branch, op.Trigger = "alice", "feat/alice", "merge"
	op.ReleaseSHA, op.ReleaseVersion = strings.Repeat("a", 40), "v1"
	op.ClosedAt = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC).UnixMilli()
	return op
}

func wantAlice(t *testing.T, l *StatusLive) {
	t.Helper()
	if l == nil || l.Actor == nil || *l.Actor != "alice" || *l.Branch != "feat/alice" || *l.Trigger != "merge" ||
		*l.ReleaseSHA != strings.Repeat("a", 40) || *l.ReleaseVersion != "v1" || *l.FinishedAt != "2026-12-14T09:00:00Z" {
		t.Fatalf("live must describe alice's release: %+v", l)
	}
}

// The deploy that closed the generation was rolled back by the run itself: what runs is the release before it.
func TestStatusLiveAfterAnAutomaticRollbackIsTheRestoredRelease(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	bob := liveAt(pk, "op-bob", model.OpKindDeploy, model.OpRolledBack, 6, 7)
	bob.Actor, bob.Branch, bob.Trigger, bob.ReleaseSHA = "bob", "feat/bob", "manual", strings.Repeat("b", 40)
	bob.ClosedAt = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).UnixMilli()
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), aliceDeploy(pk), bob)

	got := liveStatus(t, e)
	wantAlice(t, got.Live)
	if got.Live.Status != model.OpRolledBack || got.Live.Generation != 7 {
		t.Fatalf("live = %+v", got.Live)
	}
	if got.Live.RolledBackAt == nil || *got.Live.RolledBackAt != "2026-12-14T10:00:00Z" || got.Live.RolledBackBy != nil {
		t.Fatalf("an automatic rollback has a time and no actor: %+v", got.Live)
	}
	var out bytes.Buffer
	if err := got.WriteJSON(&out); err != nil || strings.Contains(out.String(), "bob") || strings.Contains(out.String(), "rolledBackBy") {
		t.Fatalf("the rolled back deploy must not show: err %v\n%s", err, out.String())
	}
}

// The `rollback` command recorded who ran it in the operation it closed.
func TestStatusLiveAfterARollbackByCommandSaysWhoRanIt(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	bob := liveAt(pk, "op-bob", model.OpKindDeploy, model.OpRolledBack, 6, 7)
	bob.Actor, bob.RolledBackBy = "bob", "carol"
	bob.ClosedAt = time.Date(2026, 12, 14, 11, 0, 0, 0, time.UTC).UnixMilli()
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), aliceDeploy(pk), bob)

	got := liveStatus(t, e)
	wantAlice(t, got.Live)
	if got.Live.RolledBackBy == nil || *got.Live.RolledBackBy != "carol" || *got.Live.RolledBackAt != "2026-12-14T11:00:00Z" {
		t.Fatalf("live = %+v", got.Live)
	}
	var out bytes.Buffer
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "rolled back by carol at 2026-12-14T11:00:00Z") {
		t.Fatalf("text: err %v\n%s", err, out.String())
	}
}

// A revert restores the release of its target generation.
func TestStatusLiveAfterARevertIsTheTargetRelease(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	rev := liveAt(pk, "op-rev", model.OpKindRevert, model.OpSucceeded, 6, 7)
	rev.Actor, rev.RolledBackBy, rev.RevertToGeneration = "dave", "dave", 6
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), aliceDeploy(pk), rev)

	got := liveStatus(t, e)
	wantAlice(t, got.Live)
	if got.Live.Kind != model.OpKindRevert || got.Live.RolledBackBy == nil || *got.Live.RolledBackBy != "dave" {
		t.Fatalf("live = %+v", got.Live)
	}
}

// What cannot be reconstructed is null, never the rolled back deploy's data.
func TestStatusLiveIsNullWhenTheRestoredReleaseCannotBeTold(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	bobOf := func() model.Op {
		bob := liveAt(pk, "op-bob", model.OpKindDeploy, model.OpRolledBack, 6, 7)
		bob.Actor, bob.Branch, bob.ReleaseSHA = "bob", "feat/bob", strings.Repeat("b", 40)
		bob.ClosedAt = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).UnixMilli()
		return bob
	}
	partial := liveAt(pk, "op-rev", model.OpKindRevert, model.OpSucceeded, 6, 7)
	partial.Actor, partial.RevertToGeneration, partial.RevertFunction = "dave", 6, "fn"
	partial.ClosedAt = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC).UnixMilli()
	for name, ops := range map[string][]model.Op{
		"no op closed the base generation": {bobOf()},
		"the base was an adoption":         {liveAt(pk, "op-adopt", model.OpKindAdopt, model.OpAdopted, 5, 6), bobOf()},
		"a revert of one function":         {aliceDeploy(pk), partial},
	} {
		t.Run(name, func(t *testing.T) {
			e := newStatusEnv(t)
			e.put(statusTestState(pk, model.AvailabilityAvailable, ""))
			for _, op := range ops {
				e.put(op)
			}
			got := liveStatus(t, e)
			l := got.Live
			if l == nil || l.Generation != 7 || l.Actor != nil || l.Branch != nil || l.Trigger != nil || l.ReleaseSHA != nil || l.ReleaseVersion != nil || l.FinishedAt != nil {
				t.Fatalf("live = %+v, every field of the release must be null", l)
			}
			if l.RolledBackAt == nil {
				t.Fatalf("the rollback itself is still known: %+v", l)
			}
		})
	}
}

// Rollbacks of rollbacks are followed back to the deploy that is running.
func TestStatusLiveFollowsAChainOfRollbacks(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	mid := liveAt(pk, "op-mid", model.OpKindDeploy, model.OpRolledBack, 5, 6)
	mid.Actor = "mid"
	alice := aliceDeploy(pk)
	alice.BaseGeneration, alice.ClosedGeneration = 4, 5
	alice.ClosedAt = time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC).UnixMilli()
	top := liveAt(pk, "op-top", model.OpKindDeploy, model.OpRolledBack, 6, 7)
	top.Actor = "top"
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), alice, mid, top)
	wantAlice(t, liveStatus(t, e).Live)
}

// An onboarding, an adoption or an exit closing the generation is not a deploy of anyone's version.
func TestStatusLiveIsNullWhenTheLastCloseIsNotADeploy(t *testing.T) {
	t.Parallel()
	for _, kind := range []model.OpKind{model.OpKindOnboard, model.OpKindAdopt, model.OpKindExit} {
		pk := statusTestPK("orders", "prod")
		e := newStatusEnv(t)
		e.put(statusTestState(pk, model.AvailabilityAvailable, ""), liveOp(pk, "op-1", kind, model.OpAdopted))
		if got := liveStatus(t, e); got.Live != nil {
			t.Errorf("%s: live = %+v, want null", kind, got.Live)
		}
	}
}

func TestStatusLiveWithTwoClosersIsNotGuessed(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""),
		liveOp(pk, "op-a", model.OpKindDeploy, model.OpSucceeded), liveOp(pk, "op-b", model.OpKindDeploy, model.OpSucceeded))
	got := liveStatus(t, e)
	if got.Live != nil || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "closed generation 7") {
		t.Fatalf("live %+v warnings %v", got.Live, got.Warnings)
	}
}
