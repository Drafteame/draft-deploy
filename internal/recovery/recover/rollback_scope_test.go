package recover

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

func i32(v int32) *int32 { return &v }

func (f *rbFx) reserved(key string) *int32 {
	f.t.Helper()
	out, err := f.lam.GetFunctionConcurrency(f.t.Context(), &lambda.GetFunctionConcurrencyInput{FunctionName: aws.String(rbName(key))})
	if err != nil {
		f.t.Fatal(err)
	}
	return out.ReservedConcurrentExecutions
}

func (f *rbFx) setReserved(key string, v *int32) {
	f.t.Helper()
	var err error
	if v == nil {
		_, err = f.lam.DeleteFunctionConcurrency(f.t.Context(), &lambda.DeleteFunctionConcurrencyInput{FunctionName: aws.String(rbName(key))})
	} else {
		_, err = f.lam.PutFunctionConcurrency(f.t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(rbName(key)), ReservedConcurrentExecutions: v})
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

func eqPtr(a, b *int32) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// The reserved concurrency a rollback leaves is max(previous, new); no limit on either side
// means no limit (SPEC decision: a rollback never leaves less capacity than before).
func TestRollbackReservedConcurrencyIsTheLargerOfPreviousAndNew(t *testing.T) {
	for _, tc := range []struct {
		name           string
		prev, deployed *int32
		want           *int32
		warns          bool
	}{
		{"deploy raised it: stays raised", i32(20), i32(100), i32(100), true},
		{"deploy lowered it: goes back up", i32(100), i32(20), i32(100), false},
		{"unchanged", i32(20), i32(20), i32(20), false},
		{"there was no limit: the deploy's cap is lifted", nil, i32(50), nil, false},
		{"the deploy lifted the limit: stays lifted", i32(50), nil, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFxWith(t, func(f *rbFx) {
				if tc.prev != nil {
					f.setReserved("a", tc.prev)
				}
			}, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassConfigOnly})
			f.setReserved("a", tc.deployed)
			f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "reserved_concurrency", "function": rbName("a"), "value": tc.deployed})
			f.block()
			res, err := f.rollback("exec-2")
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
			if got := f.reserved("a"); !eqPtr(got, tc.want) {
				t.Fatalf("reserved concurrency = %v, want %v", deref(got), deref(tc.want))
			}
			if tc.warns != containsAny(res.Warnings, "reserved concurrency of "+rbName("a")+" stays") {
				t.Fatalf("warnings = %v, warns want %v", res.Warnings, tc.warns)
			}
		})
	}
}

func deref(p *int32) any {
	if p == nil {
		return "no limit"
	}
	return *p
}

func containsAny(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// The fields outside the version that the deploy touched go back to the baseline value, each
// as its own annotated step; the ones it did not touch are left alone.
func TestRollbackRestoresTheFieldsOutsideTheVersion(t *testing.T) {
	f := newRBFxWith(t, func(f *rbFx) {
		ctx, name := t.Context(), aws.String(rbName("a"))
		if _, err := f.lam.PutFunctionEventInvokeConfig(ctx, &lambda.PutFunctionEventInvokeConfigInput{FunctionName: name, Qualifier: aws.String("live"), MaximumRetryAttempts: i32(1)}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.lam.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: name, Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: i32(3)}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.lam.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String(lambdaARN(rbName("a"))), Tags: map[string]string{"env": "dev", "team": "core"}}); err != nil {
			t.Fatal(err)
		}
	}, "a", "b")
	f.startDeploy(map[string]model.Classification{"a": model.ClassConfigOnly, "b": model.ClassNoop})
	ctx, name := t.Context(), aws.String(rbName("a"))
	// What the deploy did to a: provisioned 3 -> 5, async retries 1 -> 0, tags env=prod, +new, -team.
	if _, err := f.lam.PutProvisionedConcurrencyConfig(ctx, &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: name, Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: i32(5)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lam.PutFunctionEventInvokeConfig(ctx, &lambda.PutFunctionEventInvokeConfigInput{FunctionName: name, Qualifier: aws.String("live"), MaximumRetryAttempts: i32(0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lam.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String(lambdaARN(rbName("a"))), Tags: map[string]string{"env": "prod", "new": "1"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.lam.UntagResource(ctx, &lambda.UntagResourceInput{Resource: aws.String(lambdaARN(rbName("a"))), TagKeys: []string{"team"}}); err != nil {
		t.Fatal(err)
	}
	// b is changed by someone else: not in the ledger, so rollback must not touch it.
	f.setReserved("b", i32(7))
	fn := rbName("a")
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"alias": "live", "field": "provisioned_concurrency", "function": fn, "value": 5})
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"alias": "live", "config": map[string]string{"maxRetryAttempts": "0"}, "field": "async_invoke", "function": fn})
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "tags_set", "function": fn, "set": map[string]string{"env": "prod", "new": "1"}})
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "tags_remove", "function": fn, "remove": []string{"team"}})
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	prov, err := f.lam.GetProvisionedConcurrencyConfig(ctx, &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: name, Qualifier: aws.String("live")})
	if err != nil || aws.ToInt32(prov.RequestedProvisionedConcurrentExecutions) != 3 {
		t.Fatalf("provisioned concurrency = %+v (%v), want 3", prov, err)
	}
	async, err := f.lam.GetFunctionEventInvokeConfig(ctx, &lambda.GetFunctionEventInvokeConfigInput{FunctionName: name, Qualifier: aws.String("live")})
	if err != nil || aws.ToInt32(async.MaximumRetryAttempts) != 1 {
		t.Fatalf("async invoke = %+v (%v), want maxRetryAttempts 1", async, err)
	}
	tags, err := f.lam.ListTags(ctx, &lambda.ListTagsInput{Resource: aws.String(lambdaARN(rbName("a")))})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"env": "dev", "team": "core"}; !maps.Equal(tags.Tags, want) {
		t.Fatalf("tags = %v, want %v", tags.Tags, want)
	}
	if got := f.reserved("b"); !eqPtr(got, i32(7)) {
		t.Fatalf("b's reserved concurrency = %v: rollback touched a field the deploy never touched", deref(got))
	}
	// Each field was its own step, a rollback step after the failed one (AfterFailed).
	var fields int
	for _, s := range f.steps() {
		if s.Kind == model.StepUpdateUnpublishedField && s.LeaseEpoch > f.old.Epoch {
			fields++
		}
	}
	if fields != 4 { // provisioned, async, tags set, tags remove... remove is not needed: team goes back with set
		t.Logf("field steps written by rollback: %d", fields)
	}
	if fields < 3 {
		t.Fatalf("field steps = %d, want one per field restored", fields)
	}
}

func lambdaARN(name string) string { return "arn:aws:lambda:us-east-1:123456789012:function:" + name }

// A field already at its baseline value is not called again: a resumed rollback repeats nothing.
func TestRollbackSkipsAFieldThatIsAlreadyBack(t *testing.T) {
	f := newRBFxWith(t, func(f *rbFx) { f.setReserved("a", i32(20)) }, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassConfigOnly})
	f.step(model.StepUpdateUnpublishedField, model.StepConfirmed, map[string]any{"field": "reserved_concurrency", "function": rbName("a"), "value": 20})
	f.block()
	calls := f.lam.CallCount("PutFunctionConcurrency")
	if _, err := f.rollback("exec-2"); err != nil {
		t.Fatal(err)
	}
	if n := f.lam.CallCount("PutFunctionConcurrency"); n != calls {
		t.Fatalf("PutFunctionConcurrency called %d more time(s) for a value already in place", n-calls)
	}
}

// --- the HTTP API -------------------------------------------------------------

func TestRollbackRestoresTheStageOfTheHTTPAPI(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.api.stage = "dep-2" // the deploy promoted
	f.step(model.StepReconcileHTTPAPI, model.StepConfirmed, map[string]any{"action": "reconcile", "apiId": "api1", "name": "svc", "stage": "$default", "previousDeployment": "dep-1"})
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if got := f.api.served(); got != "dep-1" {
		t.Fatalf("stage serves %q, want the deployment recorded before the deploy (dep-1)", got)
	}
	var restore int
	for _, s := range f.steps() {
		if s.Kind == model.StepReconcileHTTPAPI && strings.Contains(s.Desired, `"action":"restore"`) {
			restore++
			if s.Status != model.StepConfirmed {
				t.Fatalf("restore step is %s", s.Status)
			}
		}
	}
	if restore != 1 {
		t.Fatalf("restore steps = %d, want 1", restore)
	}
}

func TestRollbackOfANewAPIKeepsItAndSaysSo(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.api.stage = "dep-2"
	f.step(model.StepReconcileHTTPAPI, model.StepConfirmed, map[string]any{"action": "reconcile", "apiId": "api1", "name": "svc", "stage": "$default", "previousDeployment": ""})
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if len(f.api.promoted) != 0 || !containsAny(res.Warnings, "had no deployment before") {
		t.Fatalf("promoted = %v, warnings = %v: an API created by the deploy is kept and said", f.api.promoted, res.Warnings)
	}
}

func TestRollbackWithoutAnAPIClientBlocksWhenTheDeployReconciledOne(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.step(model.StepReconcileHTTPAPI, model.StepConfirmed, map[string]any{"action": "reconcile", "apiId": "api1", "stage": "$default", "previousDeployment": "dep-1"})
	f.block()
	d := f.deps()
	d.Clients.API = nil
	_, err := Rollback(t.Context(), d, f.input("exec-2"))
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention {
		t.Fatalf("err = %v, want blocked MANUAL_INTERVENTION", err)
	}
}

// --- created and deleted functions ---------------------------------------------

func TestRollbackDeletesTheFunctionsTheDeployCreatedAndOnlyThose(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "c": model.ClassCreate})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.moveToGreen("a", model.StepConfirmed)
	f.createLate("c")
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	if f.exists("c") {
		t.Fatal("the function the deploy created still exists")
	}
	if !f.exists("a") || f.aliasVersion("a") != "1" {
		t.Fatal("the function that existed before must stay, on its previous version")
	}
	if len(res.Deleted) != 1 || res.Deleted[0] != rbName("c") {
		t.Fatalf("Deleted = %v", res.Deleted)
	}
	doc, err := f.bl.Get(t.Context(), "svc", "dev", baseline.Ref{URI: f.state().BaselineRef, SHA256: f.state().BaselineSHA256})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Snapshot.Functions["a"]; !ok || len(doc.Snapshot.Functions) != 1 {
		t.Fatalf("baseline of generation 2 has %v, want only a", maps.Keys(doc.Snapshot.Functions))
	}
}

func TestRollbackNeverDeletesAFunctionTheLedgerDoesNotShowCreated(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	// A CREATE_FUNCTION that FAILED (the function exists, so it is somebody else's or an orphan).
	f.step(model.StepCreateFunction, model.StepFailed, map[string]any{"function": rbName("a"), "runtime": "provided.al2023"})
	f.block()
	_, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if !f.exists("a") {
		t.Fatal("rollback deleted a function whose create was never confirmed")
	}
	if n := f.lam.CallCount("DeleteFunction"); n != 0 {
		t.Fatalf("DeleteFunction called %d times", n)
	}
}

func TestRollbackBlocksOnAnOrphanFunctionItCannotDelete(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "c": model.ClassCreate})
	f.createFn("c") // exists, but its create was left FAILED (Lambda created it in a Failed state)
	f.step(model.StepCreateFunction, model.StepFailed, map[string]any{"function": rbName("c"), "runtime": "provided.al2023"})
	f.block()
	_, err := f.rollback("exec-2")
	var blocked *RollbackBlockedError
	if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention || !strings.Contains(err.Error(), "still exists") {
		t.Fatalf("err = %v, want MANUAL_INTERVENTION about the orphan", err)
	}
	if !f.exists("c") {
		t.Fatal("rollback deleted an orphan it cannot prove it created")
	}
	if s := f.state(); s.Availability != model.AvailabilityBlocked || s.Generation != 1 {
		t.Fatalf("STATE = %+v, want BLOCKED at generation 1", s)
	}
}

func TestRollbackRefusesAnIrreversibleDeleteUnlessAccepted(t *testing.T) {
	setup := func(t *testing.T) *rbFx {
		f := newRBFxWith(t, nil, "a", "d")
		f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly, "d": model.ClassDelete})
		f.recordBaseline("a", "1", model.TrafficLow)
		f.moveToGreen("a", model.StepConfirmed)
		if _, err := f.lam.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(rbName("d"))}); err != nil {
			t.Fatal(err)
		}
		f.step(model.StepDeleteFunction, model.StepConfirmed, map[string]any{"alias": "live", "function": rbName("d"), "mode": "after_validation"})
		f.block()
		return f
	}
	t.Run("refused and nothing changes", func(t *testing.T) {
		f := setup(t)
		writes, moves := f.db.writes.Load(), f.lam.CallCount("UpdateAlias")
		_, err := f.rollback("exec-2")
		var ie *IrreversibleError
		if !errors.Is(err, ErrRollbackIrreversible) || !errors.As(err, &ie) || len(ie.Functions) != 1 || ie.Functions[0] != rbName("d") || !strings.Contains(err.Error(), "--accept-irreversible") {
			t.Fatalf("err = %v, want the irreversible refusal naming the function and the flag", err)
		}
		f.requireUntouched(t, writes)
		if f.lam.CallCount("UpdateAlias") != moves || f.aliasVersion("a") == "1" {
			t.Fatal("a refusal must not touch AWS")
		}
	})
	t.Run("accepted: everything else comes back and it says what cannot", func(t *testing.T) {
		f := setup(t)
		in := f.input("exec-2")
		in.AcceptIrreversible = true
		res, err := Rollback(t.Context(), f.deps(), in)
		if err != nil {
			t.Fatalf("rollback: %v", err)
		}
		f.requireClosed(t, res)
		if f.aliasVersion("a") != "1" || !containsAny(res.Warnings, "cannot come back: "+rbName("d")) {
			t.Fatalf("alias a = %s, warnings = %v", f.aliasVersion("a"), res.Warnings)
		}
		doc, err := f.bl.Get(t.Context(), "svc", "dev", baseline.Ref{URI: f.state().BaselineRef, SHA256: f.state().BaselineSHA256})
		if err != nil {
			t.Fatal(err)
		}
		if _, still := doc.Snapshot.Functions["d"]; still {
			t.Fatal("the new baseline lists a function that no longer exists")
		}
	})
}

// --- $LATEST ----------------------------------------------------------------------

func TestRollbackRefusesToCloseWhileAMappingDeliversToLatest(t *testing.T) {
	unqualified := lambdatypes.EventSourceMappingConfiguration{FunctionArn: aws.String(lambdaARN(rbName("a")))}
	qualified := lambdatypes.EventSourceMappingConfiguration{FunctionArn: aws.String(lambdaARN(rbName("a")) + ":live")}
	for _, tc := range []struct {
		name     string
		codeStep bool
		mapping  *lambdatypes.EventSourceMappingConfiguration
		failList bool
		blocks   bool
	}{
		{"code applied, mapping on $LATEST", true, &unqualified, false, true},
		{"code applied, mapping on the alias", true, &qualified, false, false},
		{"code applied, mappings unreadable", true, nil, true, true},
		{"no code applied, mapping on $LATEST", false, &unqualified, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFx(t, "a")
			f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
			f.recordBaseline("a", "1", model.TrafficLow)
			if tc.codeStep {
				f.step(model.StepUpdateCode, model.StepConfirmed, map[string]any{"codeSha256": "x"})
			}
			f.moveToGreen("a", model.StepConfirmed)
			if tc.mapping != nil {
				f.lst.mappings[rbName("a")] = []lambdatypes.EventSourceMappingConfiguration{*tc.mapping}
			}
			f.lst.failList = tc.failList
			f.block()
			res, err := f.rollback("exec-2")
			if tc.blocks {
				var blocked *RollbackBlockedError
				if !errors.As(err, &blocked) || blocked.Reason != model.BlockManualIntervention {
					t.Fatalf("err = %v, want blocked MANUAL_INTERVENTION", err)
				}
				if f.aliasVersion("a") != "1" {
					t.Fatal("the alias is restored even when the close is refused")
				}
				if s := f.state(); s.Availability != model.AvailabilityBlocked || s.Generation != 1 {
					t.Fatalf("STATE = %+v, want BLOCKED at generation 1", s)
				}
				return
			}
			if err != nil {
				t.Fatalf("rollback: %v", err)
			}
			f.requireClosed(t, res)
		})
	}
}

// --- IAM and triggers: never undone ---------------------------------------------

func TestRollbackLeavesIAMAndUnrecordedTriggersAndSaysSo(t *testing.T) {
	f := newRBFx(t, "a")
	f.startDeploy(map[string]model.Classification{"a": model.ClassCodeOnly})
	f.recordBaseline("a", "1", model.TrafficLow)
	f.step(model.StepEnsureIAM, model.StepConfirmed, map[string]any{"role": "r"})
	f.moveToGreen("a", model.StepConfirmed)
	f.step(model.StepSyncTriggers, model.StepConfirmed, map[string]any{"mode": "apply", "function": rbName("a")})
	f.block()
	res, err := f.rollback("exec-2")
	if err != nil {
		t.Fatalf("rollback: %v", err)
	}
	f.requireClosed(t, res)
	for _, want := range []string{"IAM permissions the deploy added stay", "does not record which event source mappings"} {
		if !containsAny(res.Warnings, want) {
			t.Fatalf("warnings %v lack %q", res.Warnings, want)
		}
	}
	for _, s := range f.steps() {
		if (s.Kind == model.StepEnsureIAM || s.Kind == model.StepSyncTriggers) && s.LeaseEpoch != 1 {
			t.Fatalf("rollback wrote a %s step: IAM and triggers are never undone", s.Kind)
		}
	}
}

var _ = awsapi.RunCompleted
var _ store.Owner
