package run

import (
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// splitErrs are the refusals the preflight defers for the functions whose alias splits traffic.
func (e *env) splitErrs(keys ...string) []deployer.RoleCompatibilityError {
	var out []deployer.RoleCompatibilityError
	for _, k := range keys {
		out = append(out, deployer.RoleCompatibilityError{FunctionName: e.names[k], Alias: "live", SplitAlias: true})
	}
	return out
}

// aliasShape is the alias as AWS answers it: the live version and the additional weights.
func (e *env) aliasShape(t *testing.T, key string) (string, map[string]float64) {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live")})
	if err != nil {
		t.Fatal(err)
	}
	var w map[string]float64
	if out.RoutingConfig != nil {
		w = out.RoutingConfig.AdditionalVersionWeights
	}
	return aws.ToString(out.FunctionVersion), w
}

// requireRealSplit: the alias has the shape the dev smoke found after the kill: FunctionVersion = the new version and
// AdditionalVersionWeights = {blue: 0.9} (10 percent stage).
func (e *env) requireRealSplit(t *testing.T, key, blue, green string) {
	t.Helper()
	v, w := e.aliasShape(t, key)
	if v != green || len(w) != 1 || w[blue] != 0.9 {
		t.Fatalf("alias of %s = %s %v, want %s {%s:0.9}", key, v, w, green, blue)
	}
}

// publish changes the function and makes a new version of it (Lambda answers the same version for an unchanged function).
func (e *env) publish(t *testing.T, key string) string {
	t.Helper()
	e.published++
	if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{
		FunctionName: aws.String(e.names[key]), MemorySize: aws.Int32(int32(512 + e.published)),
	}); err != nil {
		t.Fatal(err)
	}
	out, err := e.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(e.names[key])})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.Version)
}

func (e *env) setAlias(t *testing.T, key, version string, weights map[string]float64) {
	t.Helper()
	_, err := e.lam.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String(e.names[key]), Name: aws.String("live"),
		FunctionVersion: aws.String(version), RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: weights}})
	if err != nil {
		t.Fatal(err)
	}
}

// The bug of the dev smoke: a staged rollout killed after UPDATE_ALIAS 10 percent was CONFIRMED left the alias split, and the
// preflight of resume refused it as foreign. The split of a step of the operation is its own: the check lets it through and the
// resume finishes the rollout, judging the hold from the CONFIRMED time of that step.
func TestResumeRecognizesTheSplitOfItsOwnConfirmedStep(t *testing.T) {
	e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 1)
	for _, k := range []string{"f00", "f01"} {
		e.requireRealSplit(t, k, "1", "2")
	}
	var confirmed int
	for _, r := range e.steps(t, s.r.opID) {
		if r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed {
			confirmed++
			if r.ConfirmedAt == 0 {
				t.Fatalf("step %s CONFIRMED has no time", r.SK)
			}
		}
	}
	if confirmed != 2 {
		t.Fatalf("%d UPDATE_ALIAS CONFIRMED, want 2", confirmed)
	}
	if err := CheckSplitAliases(t.Context(), d, in, e.splitErrs("f00", "f01")); err != nil {
		t.Fatalf("the split of the operation's own step was refused: %v", err)
	}
	rep, err := resumeAfterCut(t, e, in, d, cw, sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	e.requireAliasesOn(t, 2, "2")
	requireQuiet(t, e.steps(t, s.r.opID))
}

// A split that no step of the operation explains stays foreign and is refused with the message of the preflight, whatever
// makes it different: another live version, another weight, another base version, a function the operation never moved.
func TestForeignSplitStillBlocks(t *testing.T) {
	for name, tc := range map[string]struct {
		version string
		weights map[string]float64
	}{
		"another live version": {"1", map[string]float64{"2": 0.9}},
		"another weight":       {"2", map[string]float64{"1": 0.5}},
		"another base":         {"2", map[string]float64{"@": 0.9}},
		"two additional":       {"2", map[string]float64{"1": 0.45, "@": 0.45}},
	} {
		t.Run(name, func(t *testing.T) {
			e, in, cw, d := pollService(t, 2, "dev", healthy(15*time.Second))
			cutAtPoll(t, e, in, d, cw, 1)
			other := e.publish(t, "f00") // a version nobody of this operation put in the alias
			for w := range tc.weights {
				if w == "@" {
					tc.weights[other] = tc.weights["@"]
					delete(tc.weights, "@")
				}
			}
			e.setAlias(t, "f01", "2", nil) // f01 settled at 100, f00 keeps its own split
			e.setAlias(t, "f00", tc.version, tc.weights)
			want := e.splitErrs("f00")[0]
			err := CheckSplitAliases(t.Context(), d, in, e.splitErrs("f00"))
			if err == nil || err.Error() != want.Error() {
				t.Fatalf("err = %v, want the preflight's: %v", err, want)
			}
		})
	}
	t.Run("no operation holds the service", func(t *testing.T) {
		e, in, _, d := pollService(t, 1, "dev", healthy(15*time.Second))
		other := e.publish(t, "f00")
		e.setAlias(t, "f00", "1", map[string]float64{other: 0.9})
		want := e.splitErrs("f00")[0]
		if err := CheckSplitAliases(t.Context(), d, in, e.splitErrs("f00")); err == nil || err.Error() != want.Error() {
			t.Fatalf("err = %v, want %v", err, want)
		}
	})
}

// Per function in the same operation: one lane split by its step (own), one at 100 percent and one never started (no split, not
// deferred, nothing to check) and a foreign split of a lane the operation moved before: the foreign one is the only refusal.
func TestSplitOwnershipIsJudgedPerLane(t *testing.T) {
	e, in, cw, d := pollService(t, 3, "dev", healthy(15*time.Second))
	cutAtPoll(t, e, in, d, cw, 1)
	e.setAlias(t, "f01", "2", nil) // at 100 percent
	e.setAlias(t, "f02", "1", nil) // never started
	if err := CheckSplitAliases(t.Context(), d, in, e.splitErrs("f00")); err != nil {
		t.Fatalf("own split refused: %v", err)
	}
	e.setAlias(t, "f02", "1", map[string]float64{e.publish(t, "f02"): 0.9}) // somebody else's, on a lane with no step
	err := CheckSplitAliases(t.Context(), d, in, e.splitErrs("f00", "f02"))
	if want := e.splitErrs("f02")[0]; err == nil || err.Error() != want.Error() {
		t.Fatalf("err = %v, want the foreign one: %v", err, want)
	}
}

// A hold that was cut early keeps its time: with a stage hold longer than the lease, the resumed hold waits at most for what was
// left of the cap after the lease (the takeover cannot happen before it expires), never for the whole of it again.
func TestResumeHoldContinuesFromTheConfirmedTimeOfTheMove(t *testing.T) {
	const hold = 12 * time.Minute
	e, in, cw, d := pollService(t, 2, "dev", healthy(-1))
	in.Resolved.Step = hold
	sleep := d.Sleep
	s := cutAtPoll(t, e, in, d, cw, 2)
	var movedAt int64
	for _, r := range e.steps(t, s.r.opID) {
		if r.Kind == model.StepUpdateAlias && r.Status == model.StepConfirmed {
			movedAt = max(movedAt, r.ConfirmedAt)
		}
	}
	if movedAt == 0 {
		t.Fatal("no confirmed move in the ledger")
	}
	var polls int
	var firstPoll time.Time // the virtual time the resumed hold started sleeping
	d.Sleep = func(ctx context.Context, dur time.Duration) error {
		if dur == 15*time.Second {
			if polls == 0 {
				firstPoll = e.clk.Now()
			}
			polls++
		}
		return sleep(ctx, dur)
	}
	rep, err := resumeAfterCut(t, e, in, d, cw, d.Sleep)
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Resume: %v %+v", err, rep)
	}
	// The takeover waited for the lease, so part of the cap is gone; the hold sleeps exactly what is left of it, counted from the
	// CONFIRMED time of the move (a restarted window would sleep all of it).
	gone := firstPoll.Sub(time.UnixMilli(movedAt))
	if gone < store.LeaseDuration-store.RenewEvery {
		t.Fatalf("%s passed between the move and the resumed hold, want about the lease (%s): the scenario proves nothing", gone, store.LeaseDuration)
	}
	want := int((hold - gone) / (15 * time.Second))
	if polls < want || polls > want+2 {
		t.Fatalf("the resumed hold slept %d polls, want %d (%s of the %s cap were left; a restarted window sleeps %d)", polls, want, hold-gone, hold, int(hold/(15*time.Second)))
	}
}
