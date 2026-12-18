package run

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// throttledReads answers every GetAlias with the throttle that survived the client's own retries,
// for the first n calls while enabled.
type throttledReads struct {
	awsapi.Lambda
	enabled atomic.Bool
	left    atomic.Int32
}

func (g *throttledReads) GetAlias(ctx context.Context, in *lambda.GetAliasInput, o ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	if g.enabled.Load() && g.left.Add(-1) >= 0 {
		return nil, clmThrottle()
	}
	return g.Lambda.GetAlias(ctx, in, o...)
}

// A throttle that outlives the retries of the Lambda client says nothing about AWS: the final
// observation reads again instead of blocking the deploy with AWS_ERROR.
func TestFinalObservationReadsAgainAfterAThrottledRead(t *testing.T) {
	e, in := manyEnv(t, 3)
	d := e.execDeps()
	d.Observe = nil
	g := &throttledReads{Lambda: d.Clients.Lambda}
	d.Clients.Lambda = g
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	x := newExecutor(s)
	g.left.Store(1)
	g.enabled.Store(true)
	if _, err := x.observeFinal(true); err != nil {
		t.Fatalf("observeFinal after one throttled round: %v", err)
	}
}
