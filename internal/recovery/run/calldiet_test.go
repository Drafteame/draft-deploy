package run

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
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
	if n := e.lam.CallCount("GetFunctionConcurrency"); n != 0 {
		t.Errorf("GetFunctionConcurrency was called %d times", n)
	}
	// ONE ListTags per deploy (the permission check), not one per observation or function.
	if n := e.lam.CallCount("ListTags"); n != 1 {
		t.Errorf("ListTags was called %d times, want exactly one for the whole deploy", n)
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

// Tags and reserved concurrency are read ONLY from the GetFunction without qualifier: AWS returns neither
// with a qualifier (T0). A function that HAS them and a package that declares the same ones is an unchanged
// deploy: no UntagResource, no DeleteFunctionConcurrency, no TagResource, no PutFunctionConcurrency, no drift,
// in the plan observation, in the close observation and in the next deploy over the baseline.
func TestCallDietTagsAndReservedAreReadOnlyFromTheUnqualifiedGetFunction(t *testing.T) {
	e := newEnv(t)
	e.realSHA = true
	e.serverlessFn("a", "code-a")
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(fakes.FunctionARN(e.names["a"])), Tags: map[string]string{"team": "x"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(e.names["a"]), ReservedConcurrentExecutions: aws.Int32(5)}); err != nil {
		t.Fatal(err)
	}
	e.seedService()
	cfg := baseConfig()
	cfg["tags"] = set(map[string]string{"team": "x"})
	cfg["concurrency"] = set(5)
	var before = map[string]int{}
	for _, m := range []string{"UntagResource", "DeleteFunctionConcurrency", "TagResource", "PutFunctionConcurrency"} {
		before[m] = e.lam.CallCount(m)
	}
	for i, code := range []string{"code-a2", "code-a3"} {
		h := e.uploadPkg(i64(int64(i+1)), pkgFn{key: "a", code: code, config: cfg})
		runWith(t, e, profileDeps(e), e.execInput(h, "x"+string(rune('1'+i))))
	}
	for m, n := range before {
		if got := e.lam.CallCount(m); got != n {
			t.Errorf("%s was called %d times in unchanged deploys", m, got-n)
		}
	}
	got := baselineOf(t, e, "a")
	if got.Tags["team"] != "x" || got.ReservedConcurrency == nil || *got.ReservedConcurrency != 5 {
		t.Fatalf("baseline tags %v reserved %v", got.Tags, got.ReservedConcurrency)
	}
}

// stripTags is a Lambda whose GetFunction omits the tags without an error, as AWS does for a role
// without lambda:ListTags, while ListTags (a different permission check in the test) works.
type stripTags struct{ awsapi.Lambda }

func (l stripTags) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, o...)
	if err == nil {
		out.Tags = nil
	}
	return out, err
}

func tagsGuardEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	e.realSHA = true
	e.serverlessFn("a", "code-a")
	if _, err := e.lam.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(fakes.FunctionARN(e.names["a"])), Tags: map[string]string{"team": "x"}}); err != nil {
		t.Fatal(err)
	}
	e.seedService()
	cfg := baseConfig()
	cfg["tags"] = set(map[string]string{"team": "x"})
	return e, e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
}

var writeOps = []string{"UpdateFunctionCode", "PublishVersion", "UpdateAlias", "UntagResource", "TagResource", "UpdateFunctionConfiguration", "PutFunctionConcurrency", "DeleteFunctionConcurrency"}

func writes(e *env) map[string]int {
	m := map[string]int{}
	for _, op := range writeOps {
		m[op] = e.lam.CallCount(op)
	}
	return m
}

func requireNothingWritten(t *testing.T, e *env, before map[string]int) {
	t.Helper()
	for op, n := range before {
		if got := e.lam.CallCount(op); got != n {
			t.Errorf("%s was called %d times: the deploy must refuse before it writes", op, got-n)
		}
	}
}

// A role without lambda:ListTags: ListTags is AccessDenied and GetFunction hides the tags without an
// error. The deploy refuses at the plan, before it writes, saying why; it does not read "no tags".
func TestCallDietTagsPermissionDeniedFailsHardBeforeWriting(t *testing.T) {
	e, h := tagsGuardEnv(t)
	e.lam.SetNoListTagsPermission(true)
	before := writes(e)
	rep, err := Deploy(t.Context(), profileDeps(e), e.execInput(h, "x1"))
	if err == nil || !errors.Is(err, ErrTagsUnreadable) || !strings.Contains(err.Error(), "lambda:ListTags") {
		t.Fatalf("err = %v report %+v, want ErrTagsUnreadable naming lambda:ListTags", err, rep)
	}
	requireNothingWritten(t, e, before)
}

// GetFunction that omits tags that ListTags returns is a hidden tag, never "the tags were removed".
func TestCallDietGetFunctionOmittingTagsIsNotReadAsNoTags(t *testing.T) {
	e, h := tagsGuardEnv(t)
	d := profileDepsWrapped(e, func(l awsapi.Lambda) awsapi.Lambda { return stripTags{l} })
	before := writes(e)
	rep, err := Deploy(t.Context(), d, e.execInput(h, "x1"))
	if err == nil || !errors.Is(err, ErrTagsUnreadable) {
		t.Fatalf("err = %v report %+v, want ErrTagsUnreadable", err, rep)
	}
	requireNothingWritten(t, e, before)
}

// countAliases counts the ListAliases calls of the prune.
type countAliases struct {
	stubAliases
	n *int
}

func (c countAliases) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	*c.n++
	return c.stubAliases.ListAliases(ctx, in, o...)
}

func publishN(t *testing.T, e *env, key string, n int) {
	t.Helper()
	for i := range n {
		if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(e.names[key]), Description: aws.String("d" + string(rune('a'+i)))}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(e.names[key])}); err != nil {
			t.Fatal(err)
		}
	}
}

// Cut (c): the prune lists the aliases only when the version list leaves something to delete. And cut (a): the
// deletes patch the cached version list, so the close does not list again (2 lists per function, deleting or not).
func TestCallDietPruneListsAliasesOnlyWhenThereIsSomethingToDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		extra, keep, wantAliases, wantDeleted int
	}{
		"nothing to delete": {extra: 0, keep: 5, wantAliases: 0},
		"versions to prune": {extra: 4, keep: 2, wantAliases: 1, wantDeleted: 1},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.realSHA = true
			e.serverlessFn("a", "code-a")
			e.seedService()
			publishN(t, e, "a", tc.extra)
			var calls int
			d := profileDeps(e)
			d.Clients.Aliases = countAliases{n: &calls}
			in := e.execInput(e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"}), "x1")
			in.KeepVersions = tc.keep
			lists := e.lam.CallCount("ListVersionsByFunction")
			runWith(t, e, d, in)
			if calls != tc.wantAliases && (tc.wantAliases == 0 || calls == 0) {
				t.Errorf("ListAliases called %d times, want %d", calls, tc.wantAliases)
			}
			if got := e.lam.CallCount("ListVersionsByFunction") - lists; got != 2 {
				t.Errorf("%d ListVersionsByFunction calls, want 2 (before and after the publish; the prune deletes patch the cache)", got)
			}
			out, _ := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(e.names["a"])})
			if tc.extra > 0 && len(out.Versions)-1 > tc.keep+1 {
				t.Errorf("%d versions left, the prune did not run", len(out.Versions)-1)
			}
		})
	}
}

// Cut (b): the second step of a canary starts from the answer of the first UpdateAlias (no GetAlias), and if someone
// else moved the alias during the hold the RevisionId guard refuses the second move: it never writes over a foreign change.
func TestCallDietCanarySecondMoveUsesTheUpdateAliasAnswerAndNeverOverwritesAForeignMove(t *testing.T) {
	canary := func(e *env, h string) Input {
		in := e.execInput(h, "x1")
		in.Strategy = deployer.RolloutStrategyCanary
		in.Rollout.Steps = []int{10, 100}
		return in
	}
	t.Run("one GetAlias less", func(t *testing.T) {
		e := newEnv(t)
		e.realSHA = true
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		before := e.lam.CallCount("GetAlias")
		runWith(t, e, profileDeps(e), canary(e, h))
		// the plan's observation, the first move and the close: 3 (the second move and the baseline read none)
		if got := e.lam.CallCount("GetAlias") - before; got != 3 {
			t.Errorf("%d GetAlias calls, want 3", got)
		}
	})
	t.Run("foreign move during the hold", func(t *testing.T) {
		e := newEnv(t)
		e.realSHA = true
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		d := profileDeps(e)
		moves := 0
		d.Clients.Lambda = afterUpdateAlias{Lambda: d.Clients.Lambda, after: func() {
			if moves++; moves == 1 { // someone else puts the alias back on version 1 during the hold
				if _, err := e.lam.UpdateAlias(context.Background(), &lambda.UpdateAliasInput{FunctionName: aws.String(e.names["a"]), Name: aws.String("live"), FunctionVersion: aws.String("1"), RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{}}}); err != nil {
					t.Error(err)
				}
			}
		}}
		rep, err := Deploy(t.Context(), d, canary(e, h))
		if err == nil && rep.ExitCode == ExitOK {
			t.Fatalf("the deploy ended OK over a foreign move: %+v", rep)
		}
		if v := e.aliasVersion(t, "a"); v != "1" {
			t.Fatalf("the alias serves %q: the second move overwrote the foreign one (want 1)", v)
		}
	})
}
