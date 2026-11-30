package planner

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// driftWriteMethods are every mutating Lambda call of the fake.
var driftWriteMethods = []string{
	"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration",
	"PublishVersion", "CreateAlias", "UpdateAlias", "PutFunctionConcurrency",
	"DeleteFunctionConcurrency", "PutProvisionedConcurrencyConfig",
	"DeleteProvisionedConcurrencyConfig", "PutFunctionEventInvokeConfig",
	"DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource",
}

func driftWrites(l *fakes.Lambda) map[string]int {
	m := map[string]int{}
	for _, name := range driftWriteMethods {
		m[name] = l.CallCount(name)
	}
	return m
}

func driftDeploy(t *testing.T, l *fakes.Lambda, name string) {
	t.Helper()
	ctx := t.Context()
	if _, err := l.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: types.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::1:role/r"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Environment: &types.Environment{Variables: map[string]string{"TOKEN": "s3cr3t"}},
		Code:        &types.FunctionCode{ZipFile: []byte("code")}, Tags: map[string]string{"team": "x"},
	}); err != nil {
		t.Fatal(err)
	}
	pub, err := l.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
}

// TestConsoleChangeBlocksBeforeAWS: someone changes the Lambda by hand after
// the last good state; observe + the drift guard block, and the guard path
// makes no write call to AWS (CH-09.2).
func TestConsoleChangeBlocksBeforeAWS(t *testing.T) {
	t.Parallel()
	const name = "svc-dev-api"
	cases := []struct {
		name  string
		field string
		hand  func(t *testing.T, l *fakes.Lambda) // the person in the console
	}{
		{"memory published and alias moved", "memoryMb", func(t *testing.T, l *fakes.Lambda) {
			ctx := t.Context()
			if _, err := l.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name), MemorySize: aws.Int32(512)}); err != nil {
				t.Fatal(err)
			}
			pub, err := l.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := l.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
				t.Fatal(err)
			}
		}},
		{"reserved concurrency", "reservedConcurrency", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(name), ReservedConcurrentExecutions: aws.Int32(7)}); err != nil {
				t.Fatal(err)
			}
		}},
		{"tag", "tags.team", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.TagResource(t.Context(), &lambda.TagResourceInput{Resource: aws.String(fakes.FunctionARN(name)), Tags: map[string]string{"team": "other"}}); err != nil {
				t.Fatal(err)
			}
		}},
		{"function deleted", "exists", func(t *testing.T, l *fakes.Lambda) {
			if _, err := l.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(name)}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			lam := fakes.NewLambda(nil)
			lam.SetUpdateSettleReads(0) // fixtures update then publish; not about the InProgress window
			driftDeploy(t, lam, name)
			targets := []observe.Target{{Key: "api", Name: name}}

			// Last good state: observe and store baseline 1.
			good, err := observe.Observe(ctx, lam, "live", targets)
			if err != nil {
				t.Fatal(err)
			}
			s3 := fakes.NewS3(nil)
			s3.CreateBucket("state", true)
			store := baseline.NewS3(s3, "state")
			ref, err := store.Put(ctx, "svc", "dev", 1, good)
			if err != nil {
				t.Fatal(err)
			}

			// The person changes AWS by hand. These writes are the test's, not
			// the guard's: record the counters after them.
			tc.hand(t, lam)
			before := driftWrites(lam)

			// Next deploy, before touching AWS: observe, read baseline, guard.
			now, err := observe.Observe(ctx, lam, "live", targets)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := store.Get(ctx, "svc", "dev", ref)
			if err != nil {
				t.Fatal(err)
			}
			err = CheckDrift(&doc.Snapshot, now)

			var de *DriftError
			if !errors.Is(err, ErrDrift) || !errors.As(err, &de) {
				t.Fatalf("err = %v, want DriftError", err)
			}
			if !de.Report.Drifted() || de.Report.BlockReason != model.BlockDrift {
				t.Fatalf("report = %+v", de.Report)
			}
			found := false
			for _, d := range de.Report.Drifts {
				found = found || (d.Function == "api" && d.Field == tc.field)
			}
			if !found {
				t.Fatalf("no drift on %q: %v", tc.field, driftFields(de.Report))
			}
			after := driftWrites(lam)
			for m, n := range after {
				if n != before[m] {
					t.Errorf("write %s called %d times after the console change, want %d", m, n, before[m])
				}
			}
		})
	}
}

func TestNoConsoleChangeIsClean(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	lam := fakes.NewLambda(nil)
	lam.SetUpdateSettleReads(0) // fixtures update then publish; not about the InProgress window
	driftDeploy(t, lam, "svc-dev-api")
	targets := []observe.Target{{Key: "api", Name: "svc-dev-api"}}
	good, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	now, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDrift(&good, now); err != nil {
		t.Fatalf("err = %v", err)
	}
}

// After a real Put and Get the baseline holds no env values: no false drift.
func TestNoFalseEnvDriftAfterBaselineRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	lam := fakes.NewLambda(nil)
	lam.SetUpdateSettleReads(0) // fixtures update then publish; not about the InProgress window
	driftDeploy(t, lam, "svc-dev-api")
	targets := []observe.Target{{Key: "api", Name: "svc-dev-api"}}
	good, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	s3 := fakes.NewS3(nil)
	s3.CreateBucket("state", true)
	store := baseline.NewS3(s3, "state")
	ref, err := store.Put(ctx, "svc", "dev", 1, good)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := store.Get(ctx, "svc", "dev", ref)
	if err != nil {
		t.Fatal(err)
	}
	if doc.Snapshot.Functions["api"].Published.Env != nil {
		t.Fatal("the stored baseline must not carry env values")
	}
	now, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDrift(&doc.Snapshot, now); err != nil {
		t.Fatalf("false drift after Get: %v", err)
	}
}

// driftBumpReader is a LambdaReader over the fake that reports a different
// RevisionId for every PUBLISHED version once bump is set: the "something
// changed the published configuration and nothing observable explains it" case
// (the fake never changes a published version, real AWS may).
type driftBumpReader struct {
	*fakes.Lambda
	bump bool
}

func (r *driftBumpReader) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, opts ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := r.Lambda.GetFunction(ctx, in, opts...)
	if err != nil || !r.bump || in.Qualifier == nil || aws.ToString(in.Qualifier) == "$LATEST" || out.Configuration == nil {
		return out, err
	}
	c := *out.Configuration
	c.RevisionId = aws.String("bumped-" + aws.ToString(c.RevisionId))
	out.Configuration = &c
	return out, nil
}

func driftStoreBaseline(t *testing.T, good model.Snapshot) model.Snapshot {
	t.Helper()
	s3 := fakes.NewS3(nil)
	s3.CreateBucket("state", true)
	store := baseline.NewS3(s3, "state")
	ref, err := store.Put(t.Context(), "svc", "dev", 1, good)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := store.Get(t.Context(), "svc", "dev", ref)
	if err != nil {
		t.Fatal(err)
	}
	return doc.Snapshot
}

// Real observe -> real Put/Get -> real observe again -> clean; then the same
// keys with other values and a changed published RevisionId is "unobservable".
func TestEnvValueChangeWithSameKeysIsUnobservableDrift(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	lam := fakes.NewLambda(nil)
	lam.SetUpdateSettleReads(0) // fixtures update then publish; not about the InProgress window
	driftDeploy(t, lam, "svc-dev-api")
	rd := &driftBumpReader{Lambda: lam}
	targets := []observe.Target{{Key: "api", Name: "svc-dev-api"}}
	good, err := observe.Observe(ctx, rd, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	if p := good.Functions["api"].Published; len(p.EnvKeys) != 1 || p.RevisionID == "" {
		t.Fatalf("observe must fill EnvKeys and RevisionID: %+v", p)
	}
	base := driftStoreBaseline(t, good)
	if base.Functions["api"].Published.Env != nil {
		t.Fatal("stored baseline carries env values")
	}
	now, err := observe.Observe(ctx, rd, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckDrift(&base, now); err != nil {
		t.Fatalf("false drift after a real round trip: %v", err)
	}

	rd.bump = true
	now, err = observe.Observe(ctx, rd, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	var de *DriftError
	err = CheckDrift(&base, now)
	if !errors.As(err, &de) || len(de.Report.Drifts) != 1 || de.Report.Drifts[0].Reason != DriftReasonUnobservable {
		t.Fatalf("err = %v", err)
	}
}

// Changing env values by publishing a new version and moving the alias is
// explained by the alias routing: no env.values drift, and no value in the message.
func TestEnvValueChangeByNewVersionIsExplainedByAlias(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const name = "svc-dev-api"
	lam := fakes.NewLambda(nil)
	lam.SetUpdateSettleReads(0) // fixtures update then publish; not about the InProgress window
	driftDeploy(t, lam, name)
	targets := []observe.Target{{Key: "api", Name: name}}
	good, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	base := driftStoreBaseline(t, good)
	if _, err := lam.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name), Environment: &types.Environment{Variables: map[string]string{"TOKEN": "NEW-SECRET-VALUE"}}}); err != nil {
		t.Fatal(err)
	}
	pub, err := lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lam.UpdateAlias(ctx, &lambda.UpdateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
	now, err := observe.Observe(ctx, lam, "live", targets)
	if err != nil {
		t.Fatal(err)
	}
	err = CheckDrift(&base, now)
	var de *DriftError
	if !errors.As(err, &de) {
		t.Fatalf("err = %v", err)
	}
	for _, d := range de.Report.Drifts {
		if d.Field == "env.values" {
			t.Fatalf("env.values reported although the alias explains it: %+v", de.Report.Drifts)
		}
	}
	if strings.Contains(err.Error(), "NEW-SECRET-VALUE") {
		t.Fatalf("message leaks the env value: %v", err)
	}
}
