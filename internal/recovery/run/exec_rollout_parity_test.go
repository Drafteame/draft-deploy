package run

import (
	"context"
	"fmt"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// aliasLedger is the part of the ledger that is about the alias: kind, status and
// what was asked (percentages and versions), with no sequence numbers.
func aliasLedger(rows []model.Step) []string {
	var out []string
	for _, r := range rows {
		switch r.Kind {
		case model.StepPreflight, model.StepUpdateAlias, model.StepValidateStage, model.StepValidateService:
			out = append(out, fmt.Sprintf("%s %s %s", r.Kind, r.Status, r.Desired))
		}
	}
	return out
}

// failFrom makes the green version fail its healthcheck through the alias from the
// given point of the rollout on: "" never, "stage1" (the first shift), "stage2",
// "bake" (the alias is whole), by the weight blue still has.
func failFrom(e *env, at string) {
	if at == "" {
		return
	}
	e.lam.SetRoller(func() float64 { return 0 })
	e.lam.SetInvokeHandler(e.names["a"], "live", func(version string, _ []byte) (fakes.InvokeResult, error) {
		if version != "2" {
			return fakes.InvokeResult{}, nil
		}
		w := aliasWeights(e, "a")
		blue := w["1"]
		fail := map[string]bool{
			"stage1": len(w) > 0 && blue <= 0.95,
			"stage2": len(w) > 0 && blue <= 0.5,
			"bake":   len(w) == 0,
		}[at]
		if fail {
			return fakes.InvokeResult{FunctionError: "Unhandled"}, nil
		}
		return fakes.InvokeResult{}, nil
	})
}

// aliasWeights reads the additional weights of the alias without a *testing.T (the
// handler runs inside the fake).
func aliasWeights(e *env, key string) map[string]float64 {
	out, err := e.lam.GetAlias(context.Background(), &lambda.GetAliasInput{FunctionName: ptr(e.names[key]), Name: ptr("live")})
	if err != nil || out.RoutingConfig == nil {
		return nil
	}
	return out.RoutingConfig.AdditionalVersionWeights
}

func parityInput(e *env, hash string, strategy deployer.RolloutStrategy, steps []int) Input {
	in := e.execInput(hash, "x1")
	in.Strategy = strategy
	in.Rollout.Steps = steps
	return in
}

// The sequence of moves, stage validations and bake that G1-B drives step by step
// (updateAlias, validateStage) is the one alias.Controller.Rollout runs, for every
// policy, on success and on a failure at every stage. Nothing of X6 is exported for
// it: both are run on identical fixtures and their alias ledgers are compared.
func TestUpdateAliasSequenceMatchesControllerRollout(t *testing.T) {
	for name, tc := range map[string]struct {
		strategy deployer.RolloutStrategy
		steps    []int
		fails    []string
	}{
		"gradual":         {"", []int{10, 50, 100}, []string{"", "stage1", "stage2", "bake"}},
		"gradual 2 steps": {"", []int{50, 100}, []string{"", "stage1", "bake"}},
		"gradual 5/25":    {deployer.RolloutStrategyGradual, []int{5, 25, 100}, []string{"", "stage1", "stage2", "bake"}},
		"direct":          {deployer.RolloutStrategyDirect, []int{10, 50, 100}, []string{"", "bake"}},
	} {
		for _, at := range tc.fails {
			t.Run(name+"/fail at "+at, func(t *testing.T) {
				setup := func() (*env, string) {
					e := newEnv(t)
					e.serverlessFn("a", "code-a")
					e.seedService()
					failFrom(e, at)
					return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
				}
				// G1-B: the whole plan through Execute.
				e1, h1 := setup()
				s1, res1, _ := execute(t, e1, parityInput(e1, h1, tc.strategy, tc.steps))
				got := aliasLedger(e1.steps(t, res1.OpID))
				// The same function through Controller.Rollout after the same publish.
				e2, h2 := setup()
				s2, err := Run(t.Context(), e2.execDeps(), parityInput(e2, h2, tc.strategy, tc.steps))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s2.Finish(nil) })
				x := newExecutor(s2)
				if err := x.start(); err != nil {
					t.Fatal(err)
				}
				for _, ps := range s2.Plan.Steps {
					if ps.Kind == model.StepPreflight {
						p, b, perr := x.params(ps)
						if perr != nil {
							t.Fatal(perr)
						}
						_, _ = s2.Kit.Alias.Rollout(t.Context(), p, b)
						break
					}
					if err := x.step(ps); err != nil {
						t.Fatal(err)
					}
				}
				want := aliasLedger(e2.steps(t, s2.Op.SK[len("OP#"):]))
				if len(got) == 0 || fmt.Sprint(got) != fmt.Sprint(want) {
					t.Fatalf("G1-B:\n%v\nRollout:\n%v", got, want)
				}
				_ = s1
			})
		}
	}
}
