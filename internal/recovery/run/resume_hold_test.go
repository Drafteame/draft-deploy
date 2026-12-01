package run

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// setRowAttr writes one attribute of a ledger row by hand (what a ledger written by an older version, or a clock gone wrong, looks like).
func (e *env) setRowAttr(t *testing.T, sk, attr string, v ddbtypes.AttributeValue) {
	t.Helper()
	_, err := e.ddb.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{TableName: aws.String(rTable),
		Key:                       map[string]ddbtypes.AttributeValue{"PK": &ddbtypes.AttributeValueMemberS{Value: rPK}, "SK": &ddbtypes.AttributeValueMemberS{Value: sk}},
		UpdateExpression:          aws.String("SET #a = :v"),
		ExpressionAttributeNames:  map[string]string{"#a": attr},
		ExpressionAttributeValues: map[string]ddbtypes.AttributeValue{":v": v}})
	if err != nil {
		t.Fatalf("update %s: %v", sk, err)
	}
}

// holdRun cuts a 2 function canary in its hold (a 12 minute stage that nobody ever sends data to, so it runs to its cap), lets edit
// change the UPDATE_ALIAS rows of the ledger and resumes. It returns how many 15 second polls the resumed hold slept and the
// time the metrics were read from at its first poll (the start of the hold as the resume judged it). A hold that continues sleeps
// what is left of the cap after the lease (22 polls of 48), a restarted one sleeps all of them.
func holdRun(t *testing.T, edit func(e *env, moves map[string]model.Step)) (int, time.Time, *env, map[string]model.Step) {
	t.Helper()
	const hold = 12 * time.Minute
	e, in, cw, d := pollService(t, 2, "dev", healthy(-1))
	in.Resolved.Step = hold
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 2)
	moves := map[string]model.Step{}
	for _, r := range e.steps(t, s.r.opID) {
		if r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed {
			moves[r.Function] = r
		}
	}
	if len(moves) != 2 {
		t.Fatalf("%d functions moved, want 2", len(moves))
	}
	edit(e, moves)
	cw.mu2.Lock()
	seen := len(cw.starts)
	cw.mu2.Unlock()
	var polls int
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		switch dur {
		case 15 * time.Second:
			// The hold counts its own slices: the virtual clock stays where the resume took the service, so the time it judges
			// the hold from is the one of the ledger and the lease never runs out.
			polls++
			return ctx.Err()
		case store.RenewEvery:
			time.Sleep(50 * time.Microsecond)
			return ctx.Err()
		}
		return sleep(ctx, dur)
	}
	rep, err := resumeAfterCut(t, e, in, d, cw, d.Sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	cw.mu2.Lock()
	defer cw.mu2.Unlock()
	if len(cw.starts) <= seen {
		t.Fatal("the resumed hold read no metrics")
	}
	return polls, cw.starts[seen], e, moves
}

func num(ms int64) ddbtypes.AttributeValue {
	return &ddbtypes.AttributeValueMemberN{Value: strconv.FormatInt(ms, 10)}
}

// The hold of a resumed stage starts at the LATEST CONFIRMED time of the moves of its functions, and only a move that says
// its time, to this percentage and this version, counts: anything else cannot be told and the window starts now.
func TestResumeHoldStartsFromTheLatestConfirmedMoveOrNow(t *testing.T) {
	const full = int(12 * time.Minute / (15 * time.Second))
	ago := func(e *env, d time.Duration) ddbtypes.AttributeValue { return num(e.clk.Now().Add(-d).UnixMilli()) }
	// The clock stands still during the resume, so what is left of the 12 minute cap is exact: 6 minutes, 24 polls, when the move
	// was 6 minutes ago.
	t.Run("both moves 6 minutes ago: the hold sleeps what is left of the cap", func(t *testing.T) {
		polls, _, _, _ := holdRun(t, func(e *env, m map[string]model.Step) {
			for _, r := range m {
				e.setRowAttr(t, r.SK, "confirmedAt", ago(e, 6*time.Minute))
			}
		})
		if polls < 23 || polls > 25 {
			t.Fatalf("polls %d, want about 24 (a restarted window sleeps %d)", polls, full)
		}
	})
	t.Run("one function moved 10 minutes ago, the other 6: the latest move counts", func(t *testing.T) {
		polls, _, _, _ := holdRun(t, func(e *env, m map[string]model.Step) {
			e.setRowAttr(t, m[e.names["f00"]].SK, "confirmedAt", ago(e, 10*time.Minute))
			e.setRowAttr(t, m[e.names["f01"]].SK, "confirmedAt", ago(e, 6*time.Minute))
		})
		if polls < 23 || polls > 25 {
			t.Fatalf("polls %d, want about 24 (the 8 of the earliest move are not the hold)", polls)
		}
	})
	t.Run("one function with no time: it cannot be told, the window starts now", func(t *testing.T) {
		polls, _, _, _ := holdRun(t, func(e *env, m map[string]model.Step) { e.setRowAttr(t, m[e.names["f01"]].SK, "confirmedAt", num(0)) })
		if polls < full-2 {
			t.Fatalf("polls %d, want the whole window (%d)", polls, full)
		}
	})
	t.Run("a move to another version does not count", func(t *testing.T) {
		polls, _, _, _ := holdRun(t, func(e *env, m map[string]model.Step) {
			e.setRowAttr(t, m[e.names["f01"]].SK, "desired", &ddbtypes.AttributeValueMemberS{Value: strings.Replace(m[e.names["f01"]].Desired, `"version":"2"`, `"version":"9"`, 1)})
		})
		if polls < full-2 {
			t.Fatalf("polls %d, want the whole window (%d)", polls, full)
		}
	})
	t.Run("a time in the future (a clock gone wrong) is not a start", func(t *testing.T) {
		polls, from, e, _ := holdRun(t, func(e *env, m map[string]model.Step) {
			for _, r := range m {
				e.setRowAttr(t, r.SK, "confirmedAt", num(e.clk.Now().Add(24*time.Hour).UnixMilli()))
			}
		})
		if polls < full-2 || from.After(e.clk.Now()) {
			t.Fatalf("polls %d, metrics read from %s (now %s): want the whole window, read from a time that has passed", polls, from, e.clk.Now())
		}
	})
}

// The cumulative range of a resumed progressive plan starts at the move of the FIRST stage only when the ledger says it: a first
// stage whose rows are not the moves to this version (or that do not say their time) is not a start, and the range begins at the
// hold of the stage the resume is in.
func TestProgressiveResumeIgnoresFirstStageRowsOfAnotherVersion(t *testing.T) {
	e, in, cw, d := progService(t, 2, healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 7)
	var latest50 int64
	for _, r := range e.steps(t, s.r.opID) {
		var m moveDesired
		if r.Kind != model.StepUpdateAlias || r.Status != model.StepConfirmed || json.Unmarshal([]byte(r.Desired), &m) != nil {
			continue
		}
		switch m.GreenPercent {
		case 5:
			e.setRowAttr(t, r.SK, "desired", &ddbtypes.AttributeValueMemberS{Value: strings.Replace(r.Desired, `"version":"2"`, `"version":"9"`, 1)})
		case 50:
			latest50 = max(latest50, r.ConfirmedAt)
		}
	}
	if latest50 == 0 {
		t.Fatal("no CONFIRMED move to 50 percent in the ledger")
	}
	before := cw.polls()
	if rep, err := resumeKeepingSeries(t, e, in, d, sleep); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	want := time.UnixMilli(latest50).UTC().Truncate(time.Minute)
	for _, st := range cw.starts[before:] {
		if !st.Equal(want) {
			t.Fatalf("the resumed read starts at %v, want the hold of the stage it resumed in, %v (the rows of the first stage name another version)", st, want)
		}
	}
}

// ConfirmedAt is the time of the store's clock at which a step ended CONFIRMED, and only then: resume judges the hold from it.
func TestConfirmedAtIsTheTimeOfTheConfirmAndOnlyOfIt(t *testing.T) {
	t.Run("confirmed rows carry the time they were confirmed", func(t *testing.T) {
		e, in, _, d := pollService(t, 2, "dev", healthy(15*time.Second))
		start := e.clk.Now()
		rep, err := Deploy(t.Context(), d, in)
		if err != nil || rep.Result != string(model.OpSucceeded) {
			t.Fatalf("Deploy: %v %+v", err, rep)
		}
		end := e.clk.Now()
		var moves int
		for _, r := range e.steps(t, rep.OperationID) {
			if r.Status != model.StepConfirmed || r.Kind == model.StepTakeover {
				continue
			}
			if at := time.UnixMilli(r.ConfirmedAt); at.Before(start) || at.After(end) {
				t.Fatalf("step %s (%s) confirmed at %s, outside the run (%s to %s)", r.SK, r.Kind, at, start, end)
			}
			if r.Kind == model.StepUpdateAlias {
				moves++
			}
		}
		if moves == 0 {
			t.Fatal("no UPDATE_ALIAS was confirmed")
		}
	})
	t.Run("a step that ended FAILED has none", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		e.blockHealth("a", "2")
		_, res, _ := execute(t, e, e.execInput(h, "x1"))
		var failed int
		for _, r := range e.steps(t, res.OpID) {
			if r.Status == model.StepFailed {
				failed++
				if r.ConfirmedAt != 0 {
					t.Fatalf("step %s (%s) ended FAILED with a CONFIRMED time %d", r.SK, r.Kind, r.ConfirmedAt)
				}
			}
		}
		if failed == 0 {
			t.Fatal("no step ended FAILED")
		}
	})
}
