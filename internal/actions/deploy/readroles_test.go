package deploy

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

type rolesLambda struct {
	ratelimit.Full
	cur, max atomic.Int32
	missing  string // function that does not exist
	broken   string // function whose read fails
}

func (l *rolesLambda) GetFunction(_ context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	n := l.cur.Add(1)
	defer l.cur.Add(-1)
	for m := l.max.Load(); n > m && !l.max.CompareAndSwap(m, n); m = l.max.Load() {
	}
	time.Sleep(5 * time.Millisecond)
	switch aws.ToString(in.FunctionName) {
	case l.missing:
		return nil, &types.ResourceNotFoundException{}
	case l.broken:
		return nil, errors.New("boom")
	}
	return &lambda.GetFunctionOutput{Configuration: &types.FunctionConfiguration{FunctionName: in.FunctionName, Role: aws.String("arn:role")}}, nil
}

func (l *rolesLambda) GetAlias(_ context.Context, in *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return &lambda.GetAliasOutput{Name: in.Name, FunctionVersion: aws.String("3")}, nil
}

// readRoles answers in the order of the functions, one error does not hide the others, and no more than the
// workers read at once.
func TestReadRolesKeepsTheOrderAndTheErrorsOfEachFunction(t *testing.T) {
	t.Parallel()
	lim, err := ratelimit.New(ratelimit.Config{ParallelDeploys: 1, Control: ratelimit.ClassConfig{Quota: 1000, Floor: 1000, Cap: 1000, Step: 1},
		GetFunction: ratelimit.ClassConfig{Quota: 1000, Floor: 1000, Cap: 1000, Step: 1}})
	if err != nil {
		t.Fatal(err)
	}
	fake := &rolesLambda{missing: "svc-dev-f03", broken: "svc-dev-f05"}
	d := deployer.NewWithLambda(aws.Config{}, ratelimit.Wrap(lim, fake))
	fns := make([]config.ResolvedFunction, 12)
	for i := range fns {
		fns[i] = config.ResolvedFunction{AWSName: fmt.Sprintf("svc-dev-f%02d", i), Alias: "live"}
	}

	got := readRoles(t.Context(), d, fns, 3)

	for i, r := range got {
		switch i {
		case 5:
			if r.err == nil {
				t.Errorf("f05: want the read error")
			}
		case 3:
			if r.err != nil || r.observed.Exists {
				t.Errorf("f03: want a function that does not exist and no error, got %+v / %v", r.observed, r.err)
			}
		default:
			if r.err != nil || !r.observed.Exists || r.observed.FunctionName != fns[i].AWSName || r.observed.LiveVersion != "3" {
				t.Errorf("f%02d: %+v / %v", i, r.observed, r.err)
			}
		}
	}
	if m := fake.max.Load(); m < 2 || m > 3 {
		t.Fatalf("%d reads at once with 3 workers, want 2 or 3", m)
	}
}
