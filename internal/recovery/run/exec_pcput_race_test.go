package run

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// lateReprovision makes the race of the provisioned concurrency happen once: right before the
// first PutProvisionedConcurrencyConfig the alias moves away and back (the fake re-provisions at
// each move), so the config the step read as READY is IN_PROGRESS when the Put arrives and AWS
// answers the 400 it gives in that state.
type lateReprovision struct {
	awsapi.Lambda
	t     *testing.T
	moved bool
	puts  int
}

func (r *lateReprovision) PutProvisionedConcurrencyConfig(ctx context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, o ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	r.puts++
	if !r.moved {
		r.moved = true
		al, err := r.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: in.FunctionName, Name: in.Qualifier})
		if err != nil {
			r.t.Fatal(err)
		}
		cur := aws.ToString(al.FunctionVersion)
		if cur == "1" {
			r.t.Fatal("the alias has not moved yet: the PC step ran before the move")
		}
		for _, v := range []string{"1", cur} {
			if _, err := r.Lambda.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: in.FunctionName, Name: in.Qualifier, FunctionVersion: aws.String(v)}); err != nil {
				r.t.Fatal(err)
			}
		}
	}
	return r.Lambda.PutProvisionedConcurrencyConfig(ctx, in, o...)
}

// A deploy whose alias move triggers the re-provisioning and whose PC Put hits the race (READY when the
// step read it, IN_PROGRESS when the Put arrived: 400 InvalidParameterValueException, as AWS answers)
// ends SUCCEEDED: the step reads the config again, waits for READY and resends the Put. Before, the 400
// was read as a definitive rejection and the deploy ended FAILED and rolled back.
func TestExecuteSucceedsWhenThePCPutHitsTheReprovisioningRace(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(1)
	e.lam.SetProvisionedReadyAfter(3)
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	in := e.execInput(h, "x1")
	race := &lateReprovision{t: t}
	deps := e.execDeps()
	race.Lambda = deps.Clients.Lambda
	deps.Clients.Lambda = race
	s, err := Run(t.Context(), deps, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if race.puts < 2 {
		t.Fatalf("Put calls = %d: the race did not happen (want the rejected Put and its resend)", race.puts)
	}
	out, err := e.lam.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(e.names["a"]), Qualifier: aws.String("live")})
	if err != nil || aws.ToInt32(out.RequestedProvisionedConcurrentExecutions) != 2 {
		t.Fatalf("config = %+v err %v, want requested 2", out, err)
	}
}
