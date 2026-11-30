package planner

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// A published version is immutable: when the alias serves the same version
// number as the baseline, a moved RevisionId (provisioned concurrency, qualified
// permissions) is metadata, never env.values drift.
func TestSameVersionRevisionChangeIsNotDrift(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.RevisionID = "pub-rev-moved"
	obs.AliasRevID = "alias-rev-moved"
	if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean || rep.Drifted() {
		t.Fatalf("report = %+v, want clean", rep)
	}
}

// A different version number is not explained away: alias.routing is reported
// (and env.values never hides it), exactly as before.
func TestDifferentVersionStillDrifts(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.AliasRouting = map[string]float64{"4": 1}
	obs.Published.RevisionID = "pub-rev-4"
	rep := DetectDrift(&b, driftSnap(obs))
	if got, want := driftFields(rep), []string{"a/alias.routing"}; !reflect.DeepEqual(got, want) || rep.BlockReason != model.BlockDrift {
		t.Fatalf("fields = %v, want %v (report %+v)", got, want, rep)
	}
}

// With no version number to compare (baseline without routing) a moved
// RevisionId is still the unobservable drift.
func TestUnknownVersionKeepsUnobservableDrift(t *testing.T) {
	t.Parallel()
	bs := driftStored(driftBase())
	bs.AliasRouting = nil
	obs := driftClone(driftBase())
	obs.AliasRouting = nil
	obs.Published.RevisionID = "pub-rev-moved"
	b := driftSnap(bs)
	rep := DetectDrift(&b, driftSnap(obs))
	if len(rep.Drifts) != 1 || rep.Drifts[0].Reason != DriftReasonUnobservable {
		t.Fatalf("report = %+v", rep)
	}
}

func TestEnvKeysChangeStillDriftsOnSameVersion(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.EnvKeys = []string{"MODE", "NEW", "TOKEN"}
	obs.Published.RevisionID = "pub-rev-moved"
	rep := DetectDrift(&b, driftSnap(obs))
	if got, want := driftFields(rep), []string{"a/env.NEW"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
}

func TestTagsChangeStillDriftsOnSameVersion(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Tags["team"] = "y"
	obs.Published.RevisionID = "pub-rev-moved"
	rep := DetectDrift(&b, driftSnap(obs))
	if got, want := driftFields(rep), []string{"a/tags.team"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
}

// Provisioned and reserved concurrency differences are info, never drift.
func TestConcurrencyDifferencesAreInfoNotDrift(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.ProvisionedConcurrency = driftInt32(20)
	obs.ReservedConcurrency = nil
	obs.Published.RevisionID = "pub-rev-moved"
	rep := DetectDrift(&b, driftSnap(obs))
	if rep.Status != DriftStatusClean || rep.Drifted() || rep.BlockReason != "" {
		t.Fatalf("report = %+v, want clean", rep)
	}
	want := []DriftInfo{
		{Function: "a", Field: "provisionedConcurrency", Baseline: "2", Observed: "20"},
		{Function: "a", Field: "reservedConcurrency", Baseline: "10", Observed: driftUnset},
	}
	if !reflect.DeepEqual(rep.Info, want) {
		t.Fatalf("info = %+v, want %+v", rep.Info, want)
	}
	if err := CheckDrift(&b, driftSnap(obs)); err != nil {
		t.Fatalf("CheckDrift = %v, want nil", err)
	}
}

// Net-equal autoscaling (10 -> 20 -> 10): the numbers match, only the
// RevisionId moved. No drift and nothing to report.
func TestNetEqualAutoscalingIsSilent(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.RevisionID = "pub-rev-moved"
	rep := DetectDrift(&b, driftSnap(obs))
	if rep.Status != DriftStatusClean || len(rep.Info) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestConcurrencyInfoDoesNotHideOtherDrift(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.ProvisionedConcurrency = driftInt32(20)
	obs.Tags["team"] = "y"
	rep := DetectDrift(&b, driftSnap(obs))
	if got, want := driftFields(rep), []string{"a/tags.team"}; !reflect.DeepEqual(got, want) || len(rep.Info) != 1 {
		t.Fatalf("fields = %v info = %+v", got, rep.Info)
	}
	if strings.Contains(CheckDrift(&b, driftSnap(obs)).Error(), "provisionedConcurrency") {
		t.Fatal("concurrency must not appear in the drift message")
	}
}

// Against the faithful fake: provisioned put/delete on the alias moves the
// RevisionId of the version, a qualified permission moves the alias RevisionId.
// None of them is drift (the original false env.values block).
func TestFakeMetadataOperationsAreNotDrift(t *testing.T) {
	t.Parallel()
	const name = "svc-dev-api"
	cases := []struct {
		name string
		hand func(t *testing.T, l *fakes.Lambda)
	}{
		{"provisioned put", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(name), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(5)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"provisioned put then delete", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(name), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(5)}); err != nil {
				t.Fatal(err)
			}
			if _, err := l.DeleteProvisionedConcurrencyConfig(t.Context(), &lambda.DeleteProvisionedConcurrencyConfigInput{
				FunctionName: aws.String(name), Qualifier: aws.String("live")}); err != nil {
				t.Fatal(err)
			}
		}},
		{"qualified permission", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.AddPermission(t.Context(), &lambda.AddPermissionInput{
				FunctionName: aws.String(name), Qualifier: aws.String("live"), StatementId: aws.String("s1"),
				Action: aws.String("lambda:InvokeFunction"), Principal: aws.String("events.amazonaws.com")}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			lam := fakes.NewLambda(nil)
			lam.SetUpdateSettleReads(0)
			driftDeploy(t, lam, name)
			targets := []observe.Target{{Key: "api", Name: name}}
			good, err := observe.Observe(ctx, lam, "live", targets)
			if err != nil {
				t.Fatal(err)
			}
			base := driftStoreBaseline(t, good)
			tc.hand(t, lam)
			now, err := observe.Observe(ctx, lam, "live", targets)
			if err != nil {
				t.Fatal(err)
			}
			if good.Functions["api"].Published.RevisionID == now.Functions["api"].Published.RevisionID &&
				good.Functions["api"].AliasRevID == now.Functions["api"].AliasRevID {
				t.Log("the fake did not move a RevisionId for this operation")
			}
			if err := CheckDrift(&base, now); err != nil {
				var de *DriftError
				if errors.As(err, &de) {
					t.Fatalf("false drift: %v", err)
				}
				t.Fatal(err)
			}
		})
	}
}

func TestFakeReservedConcurrencyIsInfo(t *testing.T) {
	t.Parallel()
	const name = "svc-dev-api"
	ctx := t.Context()
	lam := fakes.NewLambda(nil)
	lam.SetUpdateSettleReads(0)
	driftDeploy(t, lam, name)
	targets := []observe.Target{{Key: "api", Name: name}}
	good, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	base := driftStoreBaseline(t, good)
	if _, err := lam.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(name), ReservedConcurrentExecutions: aws.Int32(7)}); err != nil {
		t.Fatal(err)
	}
	now, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	rep := DetectDrift(&base, now)
	want := []DriftInfo{{Function: "api", Field: "reservedConcurrency", Baseline: driftUnset, Observed: "7"}}
	if rep.Status != DriftStatusClean || !reflect.DeepEqual(rep.Info, want) {
		t.Fatalf("report = %+v, want clean with info %+v", rep, want)
	}
}

// An alias on $LATEST is not an immutable version: the RevisionId detection of
// env value changes stays as it was.
func TestLatestAliasKeepsRevisionDrift(t *testing.T) {
	t.Parallel()
	bs := driftStored(driftBase())
	bs.AliasRouting = map[string]float64{"$LATEST": 1}
	obs := driftClone(bs)
	obs.Published.RevisionID = "pub-rev-moved"
	b := driftSnap(bs)
	rep := DetectDrift(&b, driftSnap(obs))
	if len(rep.Drifts) != 1 || rep.Drifts[0].Reason != DriftReasonUnobservable {
		t.Fatalf("report = %+v, want env.values drift", rep)
	}
}
