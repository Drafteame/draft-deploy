package recover

import (
	"context"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// staleLambda is the fake Lambda with a lagging GetAlias: after each UpdateAlias of a function,
// the next reads of that alias show the version it served before the move, as AWS can for a few
// seconds. Writes and every other call go to the fake.
type staleLambda struct {
	*fakes.Lambda
	mu    sync.Mutex
	reads int
	left  map[string]int
	old   map[string]string
}

func newStaleLambda(l *fakes.Lambda, reads int) *staleLambda {
	return &staleLambda{Lambda: l, reads: reads, left: map[string]int{}, old: map[string]string{}}
}

func (l *staleLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	name := aws.ToString(in.FunctionName)
	prev, perr := l.Lambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: in.FunctionName, Name: in.Name})
	out, err := l.Lambda.UpdateAlias(ctx, in, opts...)
	if err == nil && perr == nil {
		l.mu.Lock()
		l.left[name] = l.reads
		l.old[name] = aws.ToString(prev.FunctionVersion)
		l.mu.Unlock()
	}
	return out, err
}

func (l *staleLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	name := aws.ToString(in.FunctionName)
	l.mu.Lock()
	stale := l.left[name] > 0
	if stale {
		l.left[name]--
	}
	old := l.old[name]
	l.mu.Unlock()
	out, err := l.Lambda.GetAlias(ctx, in, opts...)
	if err != nil || !stale {
		return out, err
	}
	out.FunctionVersion = aws.String(old)
	out.RoutingConfig = nil
	return out, nil
}

// provision gives the alias "live" of a function provisioned concurrency of one unit, so a move of the
// alias re-provisions it.
func (f *rbFx) provision(key string) {
	f.t.Helper()
	if _, err := f.lam.PutProvisionedConcurrencyConfig(f.t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: aws.String(rbName(key)), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		f.t.Fatal(err)
	}
}

// provisionAll is the prep of a fixture whose aliases all have provisioned concurrency, with the fake
// showing the routing of each move for a few reads.
func provisionAll(f *rbFx) {
	f.provision("a")
	f.provision("b")
	f.lam.SetWeightedAfterMove(2, 2)
}
