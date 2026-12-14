package run

import (
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The deploys below run the whole path (Run, Execute, Finish) against the fakes and must end
// SUCCEEDED. Each one is shaped like a class of function a real service declares.

const (
	fdLayerA  = "arn:aws:lambda:us-east-1:123456789012:layer:shared-deps:7"
	fdLayerB  = "arn:aws:lambda:us-east-1:123456789012:layer:otel-collector:3"
	fdSubnetA = "subnet-0a1b2c3d"
	fdSubnetB = "subnet-4e5f6a7b"
	fdSG      = "sg-0123456789abcdef0"
)

// requireSucceeded fails unless the deploy closed SUCCEEDED with every step confirmed, and returns the report.
func requireSucceeded(t *testing.T, rep Report, err error, e *env) Report {
	t.Helper()
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK || rep.NoChange {
		t.Fatalf("deploy: err=%v report=%+v, want SUCCEEDED with changes", err, rep)
	}
	requireAllConfirmed(t, e.steps(t, rep.OperationID))
	return rep
}

// requireSteps fails unless the ledger holds at least one step of every kind.
func requireSteps(t *testing.T, e *env, opID string, want ...model.StepKind) {
	t.Helper()
	got := stepKinds(e.steps(t, opID))
	for _, k := range want {
		if !slices.Contains(got, k) {
			t.Fatalf("ledger %v has no %s step", got, k)
		}
	}
}

// liveConfig is the configuration of the version the live alias serves.
func (e *env) liveConfig(t *testing.T, key string) (cfgLayers, subnets, groups []string) {
	t.Helper()
	got, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(e.names[key]), Qualifier: aws.String("live")})
	if err != nil || got.Configuration == nil {
		t.Fatalf("GetFunction %s:live: %v", key, err)
	}
	out := got.Configuration
	for _, l := range out.Layers {
		cfgLayers = append(cfgLayers, aws.ToString(l.Arn))
	}
	if v := out.VpcConfig; v != nil {
		subnets, groups = slices.Clone(v.SubnetIds), slices.Clone(v.SecurityGroupIds)
	}
	return cfgLayers, subnets, groups
}

// A function that declares an eventBridge rule: the deploy creates the rule, points its target
// at the alias, lets events.amazonaws.com invoke the alias and closes SUCCEEDED.
func TestFullDeployWithAnEventBridgeFunctionSucceeds(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	w := newChiWorld()

	cfg := baseConfig()
	cfg["events"] = set([]any{map[string]any{"eventBridge": map[string]any{
		"name":    "orders",
		"pattern": map[string]any{"source": []any{"orders"}, "detail-type": []any{"OrderPlaced"}},
	}}})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})

	d := e.execDeps()
	d.Clients.Triggers, d.Clients.EventBridge, d.Clients.Permissions, d.Clients.Lifecycle = w, w, w, w
	rep, err := Deploy(t.Context(), d, e.execInput(h, "x1"))
	requireSucceeded(t, rep, err, e)

	requireSteps(t, e, rep.OperationID, model.StepUpdateCode, model.StepPublishVersion, model.StepSyncTriggers, model.StepUpdateAlias, model.StepValidateService)
	if v := e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q, want the new version 2", v)
	}

	rule := e.names["a"] + "-eb-orders"
	aliasARN := "arn:aws:lambda:" + rRegion + ":" + rAccount + ":function:" + e.names["a"] + ":live"
	snap := w.snapshot()
	if !slices.Equal(snap.Rules, []string{rule}) {
		t.Fatalf("rules = %v, want only %s", snap.Rules, rule)
	}
	if len(snap.Targets) != 1 || !strings.HasPrefix(snap.Targets[0], rule+"->") || !strings.HasSuffix(snap.Targets[0], aliasARN) {
		t.Fatalf("targets = %v, want the rule to deliver to %s", snap.Targets, aliasARN)
	}
	if len(snap.Statements) != 1 || !strings.HasSuffix(snap.Statements[0], "@arn:aws:events:"+rRegion+":"+rAccount+":rule/"+rule) {
		t.Fatalf("permission statements = %v, want one for the rule", snap.Statements)
	}
	w.mu.Lock()
	pattern := aws.ToString(w.rules[rule].EventPattern)
	w.mu.Unlock()
	if !strings.Contains(pattern, "OrderPlaced") || !strings.Contains(pattern, "orders") {
		t.Fatalf("rule pattern = %s", pattern)
	}

	st := e.state(t)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v", st)
	}
}

// The first deploy of a service: nothing is registered in the recovery store, the functions are
// there as Serverless left them. The deploy onboards the service (generation 1, baseline of what
// was on AWS) and then deploys the package as generation 2, and the service ends SUCCEEDED.
func TestFirstDeployOfAServiceSucceeds(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	if _, err := e.store.GetState(t.Context(), rPK); err == nil {
		t.Fatal("the service already has a STATE: not a first deploy")
	}
	h := e.uploadPkg(i64(model.OnboardGeneration), pkgFn{key: "a", code: "code-a2"}, pkgFn{key: "b", code: "code-b2"})

	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	requireSucceeded(t, rep, err, e)
	if rep.ClosedGeneration != 2 {
		t.Fatalf("closed generation = %d, want 2 (the onboarding is 1)", rep.ClosedGeneration)
	}

	// The onboarding left its own operation and baseline behind, and the deploy built on them.
	op0, err := e.store.GetOp(t.Context(), rPK, "op-0")
	if err != nil || op0.Kind != model.OpKindOnboard || op0.Status != model.OpAdopted || op0.ClosedGeneration != model.OnboardGeneration {
		t.Fatalf("op-0 = %+v (%v), want the onboarding, ADOPTED at generation 1", op0, err)
	}
	op, err := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if err != nil || op.Status != model.OpSucceeded || op.BaseGeneration != model.OnboardGeneration || op.ClosedGeneration != 2 {
		t.Fatalf("deploy op = %+v (%v), want SUCCEEDED from generation 1 to 2", op, err)
	}
	st := e.state(t)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v", st)
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatalf("baseline of generation 2: %v", err)
	}
	for _, k := range []string{"a", "b"} {
		if !doc.Snapshot.Functions[k].Exists || doc.Snapshot.Functions[k].Published.RevisionID == "" {
			t.Fatalf("baseline 2 of %s = %+v", k, doc.Snapshot.Functions[k])
		}
		if v := e.aliasVersion(t, k); v != "2" {
			t.Fatalf("%s: alias on %q, want 2 (1 is the version the onboarding published)", k, v)
		}
	}
}

// The first deploy of a service whose functions do not exist yet: the onboarding records that
// nothing was there, and the deploy creates each function and its alias.
func TestFirstDeployOfABrandNewServiceSucceeds(t *testing.T) {
	e := newEnv(t)
	h := e.uploadPkg(i64(model.OnboardGeneration), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b"})
	e.names["a"], e.names["b"] = rService+"-"+rStage+"-a", rService+"-"+rStage+"-b"

	rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
	requireSucceeded(t, rep, err, e)
	requireSteps(t, e, rep.OperationID, model.StepCreateFunction, model.StepPublishVersion, model.StepUpdateAlias, model.StepValidateService)

	st := e.state(t)
	if st.Availability != model.AvailabilityAvailable || st.Generation != 2 || st.ActiveOperationID != "" || st.LeaseOwner != "" {
		t.Fatalf("state = %+v", st)
	}
	for _, k := range []string{"a", "b"} {
		if v := e.aliasVersion(t, k); v == "" {
			t.Fatalf("%s has no live alias", k)
		}
	}
	doc, err := e.bl.Get(t.Context(), rService, rStage, refOf(st))
	if err != nil {
		t.Fatalf("baseline of generation 2: %v", err)
	}
	if !doc.Snapshot.Functions["a"].Exists || !doc.Snapshot.Functions["b"].Exists {
		t.Fatalf("baseline 2 = %+v, want both functions", doc.Snapshot.Functions)
	}
}

// A function with layers and a VPC: the deploy sets both on the new version, and the live
// alias serves it. A function that is new gets both when it is created.
func TestFullDeployWithLayersAndVPCSucceeds(t *testing.T) {
	cfg := baseConfig()
	cfg["layers"] = set([]string{fdLayerA, fdLayerB})
	cfg["vpcSubnetIds"] = set([]string{fdSubnetA, fdSubnetB})
	cfg["vpcSecurityGroupIds"] = set([]string{fdSG})

	t.Run("existing function", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})

		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
		requireSucceeded(t, rep, err, e)
		if v := e.aliasVersion(t, "a"); v != "2" {
			t.Fatalf("alias on %q, want 2", v)
		}
		layers, subnets, groups := e.liveConfig(t, "a")
		if !slices.Equal(layers, []string{fdLayerA, fdLayerB}) || !slices.Equal(subnets, []string{fdSubnetA, fdSubnetB}) || !slices.Equal(groups, []string{fdSG}) {
			t.Fatalf("live version has layers=%v subnets=%v groups=%v", layers, subnets, groups)
		}
		if st := e.state(t); st.Availability != model.AvailabilityAvailable || st.Generation != 2 {
			t.Fatalf("state = %+v", st)
		}
	})

	t.Run("new function", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}, pkgFn{key: "b", code: "code-b", config: cfg})

		rep, err := Deploy(t.Context(), e.execDeps(), e.execInput(h, "x1"))
		requireSucceeded(t, rep, err, e)
		requireSteps(t, e, rep.OperationID, model.StepCreateFunction)
		e.names["b"] = rService + "-" + rStage + "-b"
		layers, subnets, groups := e.liveConfig(t, "b")
		if !slices.Equal(layers, []string{fdLayerA, fdLayerB}) || !slices.Equal(subnets, []string{fdSubnetA, fdSubnetB}) || !slices.Equal(groups, []string{fdSG}) {
			t.Fatalf("created function has layers=%v subnets=%v groups=%v", layers, subnets, groups)
		}
	})
}
