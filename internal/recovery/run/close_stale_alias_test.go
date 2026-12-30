package run

import (
	"context"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// staleAliasLambda is shaLambda with a lagging GetAlias: after an UpdateAlias of a function, its
// next reads show the version the alias served before the move, as AWS can for a few seconds.
type staleAliasLambda struct {
	shaLambda
	reads int
	mu    sync.Mutex
	left  map[string]int
	old   map[string]string
}

func (l *staleAliasLambda) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, opts ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	name := aws.ToString(in.FunctionName)
	prev, perr := l.shaLambda.GetAlias(ctx, &lambda.GetAliasInput{FunctionName: in.FunctionName, Name: in.Name})
	out, err := l.shaLambda.UpdateAlias(ctx, in, opts...)
	if err == nil && perr == nil {
		l.mu.Lock()
		l.left[name] = l.reads
		l.old[name] = aws.ToString(prev.FunctionVersion)
		l.mu.Unlock()
	}
	return out, err
}

func (l *staleAliasLambda) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	name := aws.ToString(in.FunctionName)
	l.mu.Lock()
	stale := l.left[name] > 0
	if stale {
		l.left[name]--
	}
	old := l.old[name]
	l.mu.Unlock()
	out, err := l.shaLambda.GetAlias(ctx, in, opts...)
	if err != nil || !stale {
		return out, err
	}
	out.FunctionVersion = aws.String(old)
	out.RoutingConfig = nil
	return out, nil
}

// The final check of a deploy reads the alias right after the move, and AWS can still show the
// version served before it. The close re-reads until the alias serves the new version, and says so
// in the job log.
func TestExecuteSettlesAStaleAliasReadAtTheFinalCheck(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})

	d := e.execDeps()
	base, ok := d.Clients.Lambda.(shaLambda)
	if !ok {
		t.Fatalf("Lambda client is %T, want shaLambda", d.Clients.Lambda)
	}
	d.Clients.Lambda = &staleAliasLambda{shaLambda: base, reads: 2, left: map[string]int{}, old: map[string]string{}}
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if !containsWarning(res.Warnings, "alias of a settled after") {
		t.Fatalf("warnings = %v, want the line that says the alias of a settled after re-reads", res.Warnings)
	}
	al, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names["a"]), Name: aws.String("live")})
	if err != nil || aws.ToString(al.FunctionVersion) != "2" {
		t.Fatalf("alias of a = %+v, err %v, want version 2", al, err)
	}
}
