package run

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The tests of this file pin the call diet (docs/recovery/RATE-LIMIT.md): the control plane
// quota of the account is shared by every parallel deploy, so what GetFunction (its own bucket)
// can answer is not asked of the control plane, a read is not repeated while nothing it reads
// changed, and the final observation is still taken from AWS.

// runWith runs a deploy of one function with the deps of the profile (observation and steps
// through one client and one read cache) and returns the deps, for the cache counters.
func runWith(t *testing.T, e *env, d Deps, in Input) Deps {
	t.Helper()
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	if res, err := s.Execute(); err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("deploy: %v %+v", err, res)
	}
	return d
}

func baselineOf(t *testing.T, e *env, key string) model.FunctionSnapshot {
	t.Helper()
	st, err := e.store.GetState(t.Context(), rPK)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, baseline.Ref{URI: st.BaselineRef, SHA256: st.BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	return doc.Snapshot.Functions[key]
}

// $LATEST, the published version, the tags and the reserved concurrency are read with GetFunction:
// a deploy that declares tags and a reservation makes no ListTags and no GetFunctionConcurrency
// call, and the observation still carries them (checkFinal compares them with the package).
func TestCallDietTagsAndReservedConcurrencyComeFromGetFunction(t *testing.T) {
	e := newEnv(t)
	e.realSHA = true
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["tags"] = set(map[string]string{"team": "x"})
	cfg["concurrency"] = set(5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	runWith(t, e, profileDeps(e), e.execInput(h, "x1"))
	for _, m := range []string{"ListTags", "GetFunctionConcurrency"} {
		if n := e.lam.CallCount(m); n != 0 {
			t.Errorf("%s was called %d times", m, n)
		}
	}
	got := baselineOf(t, e, "a")
	if got.Tags["team"] != "x" || got.ReservedConcurrency == nil || *got.ReservedConcurrency != 5 {
		t.Fatalf("baseline tags %v reserved %v, want team=x and 5", got.Tags, got.ReservedConcurrency)
	}
}

// One ListVersionsByFunction per function between publishes: the plan's observation and the
// publish step share the list taken before the publish, and the prune and the close share the
// one taken after it (PublishVersion invalidates the first). 2 calls for a function that
// publishes, however many readers; 3 functions, 6.
func TestCallDietOneVersionListPerFunctionBetweenPublishes(t *testing.T) {
	for _, n := range []int{1, 3} {
		e := newEnv(t)
		e.realSHA = true
		var fns []pkgFn
		for i := range n {
			e.serverlessFn(string(rune('a'+i)), "code-"+string(rune('a'+i)))
		}
		e.seedService()
		for i := range n {
			k := string(rune('a' + i))
			fns = append(fns, pkgFn{key: k, code: "code2-" + k})
		}
		before := e.lam.CallCount("ListVersionsByFunction")
		d := profileDeps(e)
		runWith(t, e, d, e.execInput(e.uploadPkg(i64(1), fns...), "x1"))
		if got := e.lam.CallCount("ListVersionsByFunction") - before; got != 2*n {
			t.Errorf("%d functions: %d ListVersionsByFunction calls, want %d", n, got, 2*n)
		}
		if h := d.ReadCache.Hits("ListVersionsByFunction"); h < 2*n {
			t.Errorf("%d functions: %d list reads served from the cache, want at least %d (publish step and close)", n, h, 2*n)
		}
	}
}

// afterUpdateAlias makes someone else touch the function right after the alias moved.
type afterUpdateAlias struct {
	awsapi.Lambda
	after func()
}

func (l afterUpdateAlias) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	out, err := l.Lambda.UpdateAlias(ctx, in, o...)
	if err == nil {
		l.after()
	}
	return out, err
}

// The final observation (the baseline of the next generation) is fresh: what changed in AWS
// while the deploy ran (tags and reserved concurrency, which GetFunction answers; the alias
// routing, which GetAlias answers) is what the baseline holds, not what the plan saw.
func TestCallDietFinalObservationIsFreshNotThePlans(t *testing.T) {
	e := newEnv(t)
	e.realSHA = true
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := profileDeps(e)
	steps := d.Clients.Lambda
	d.Clients.Lambda = afterUpdateAlias{Lambda: steps, after: func() {
		arn := "arn:aws:lambda:us-east-1:123456789012:function:" + e.names["a"]
		if _, err := e.lam.TagResource(context.Background(), &lambda.TagResourceInput{Resource: aws.String(arn), Tags: map[string]string{"ext": "1"}}); err != nil {
			t.Error(err)
		}
		if _, err := e.lam.PutFunctionConcurrency(context.Background(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(e.names["a"]), ReservedConcurrentExecutions: aws.Int32(7)}); err != nil {
			t.Error(err)
		}
	}}
	runWith(t, e, d, e.execInput(h, "x1"))
	got := baselineOf(t, e, "a")
	if got.Tags["ext"] != "1" || got.ReservedConcurrency == nil || *got.ReservedConcurrency != 7 {
		t.Fatalf("baseline tags %v reserved %v: the final observation is not fresh", got.Tags, got.ReservedConcurrency)
	}
	if v := e.aliasVersion(t, "a"); got.AliasRouting[v] != 1 || len(got.AliasRouting) != 1 {
		t.Fatalf("baseline routing %v, alias serves %s", got.AliasRouting, v)
	}
}

// A provisioned concurrency that exists is never answered from the cache: the close waits for it
// to be READY and the baseline carries the RevisionIds of after it (see exec_close_pc_test.go, which
// observes through the raw fake: this one goes through the shared cache).
func TestCallDietProvisionedConcurrencyThatExistsIsReadFreshAtTheClose(t *testing.T) {
	e := newEnv(t)
	e.realSHA = true
	e.serverlessFn("a", "code-a")
	e.lam.SetProvisionedReadyAfter(0)
	e.seedServiceWithPC(2)
	e.lam.SetProvisionedReadyAfter(3)
	cfg := baseConfig()
	cfg["provisionedConcurrency"] = set(2)
	runWith(t, e, profileDeps(e), e.execInput(e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg}), "x1"))
	if got := baselineOf(t, e, "a"); got.ProvisionedStatus != "READY" || got.ProvisionedConcurrency == nil || *got.ProvisionedConcurrency != 2 {
		t.Fatalf("baseline provisioned %v %q, want 2 READY", got.ProvisionedConcurrency, got.ProvisionedStatus)
	}
}
