package recover

import (
	"bytes"
	"encoding/json"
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
		Actor: "octocat", Branch: "feat/live-owner", Trigger: "manual", ReleaseSHA: strings.Repeat("a", 40), ReleaseVersion: "v1.2.3",
		FinishedAt: "2026-12-14T10:30:00Z", Generation: 7, Kind: model.OpKindDeploy, Status: model.OpSucceeded,
	}
	if got.Live == nil || *got.Live != want {
		t.Fatalf("live = %+v, want %+v", got.Live, want)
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

// A row written before actor, branch, trigger and closedAt existed is still read: only what it recorded is in `live`.
func TestStatusLiveOfAnOldRowOmitsWhatItNeverRecorded(t *testing.T) {
	t.Parallel()
	pk := statusTestPK("orders", "prod")
	e := newStatusEnv(t)
	e.put(statusTestState(pk, model.AvailabilityAvailable, ""), liveOp(pk, "op-old", model.OpKindDeploy, model.OpSucceeded))

	got := liveStatus(t, e)
	if got.Live == nil || got.Live.Actor != "" || got.Live.Branch != "" || got.Live.Trigger != "" || got.Live.FinishedAt != "" || got.Live.Generation != 7 {
		t.Fatalf("live = %+v", got.Live)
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
		if _, ok := doc.Live[k]; ok {
			t.Errorf("an unrecorded %q must be omitted: %s", k, out.String())
		}
	}
	out.Reset()
	if err := got.WriteText(&out, statusTestNow); err != nil || !strings.Contains(out.String(), "unknown actor") {
		t.Fatalf("text: err %v\n%s", err, out.String())
	}
}

// A rollback and a revert count as what is live, with the actor they recorded.
func TestStatusLiveCountsRollbackAndRevert(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		kind   model.OpKind
		status model.OpStatus
	}{
		{"rolled back", model.OpKindDeploy, model.OpRolledBack},
		{"revert", model.OpKindRevert, model.OpSucceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pk := statusTestPK("orders", "prod")
			e := newStatusEnv(t)
			op := liveOp(pk, "op-1", tc.kind, tc.status)
			op.Actor = "octocat"
			e.put(statusTestState(pk, model.AvailabilityAvailable, ""), op)

			got := liveStatus(t, e)
			if got.Live == nil || got.Live.Actor != "octocat" || got.Live.Kind != tc.kind || got.Live.Status != tc.status {
				t.Fatalf("live = %+v", got.Live)
			}
		})
	}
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
