package run

// DEV-1014 and DEV-1015 end to end, through Deploy with the fake clients and the dev rollout a CI `draft-deploy deploy`
// resolves: the traffic Baseline decides the plan of the direct release (watch or not), and the manifest of a package
// decides the steps (a function that did not change has none). Every fallback leaves a trace: span attributes and a warning.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

// devInput is the input of a deploy to dev as the CLI builds it: the resolved rollout, direct, with the worker pool.
func devInput(t *testing.T, in Input) Input {
	t.Helper()
	// dev has no watch by default: these tests are about the watch, so it is asked for explicitly.
	watch := 60
	r, err := strategy.Resolve("dev", nil, strategy.Flags{WatchSeconds: &watch})
	if err != nil {
		t.Fatal(err)
	}
	in.Resolved, in.Strategy, in.Rollout, in.Concurrency = &r, deployer.RolloutStrategyDirect, r.Policy(), 4
	return in
}

// readFailsCW answers GetMetricStatistics (the traffic Baseline) with an error and everything else as cwBatch does.
type readFailsCW struct{ cwBatch }

func (*readFailsCW) GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	return nil, errors.New("throttled")
}

// validationAttrs are the attributes of the validate spans that carry a traffic class (the Baseline of each function).
func validationAttrs(t *testing.T, rec *telemetrytest.Recorder) (classes, reasons []string) {
	t.Helper()
	for _, s := range rec.Named(telemetry.SpanValidate) {
		if _, decided := s.Attr("validation.decision"); decided {
			continue // a validation of the rollout, not the Baseline
		}
		if c, ok := s.Attr("validation.traffic_class"); ok {
			classes = append(classes, c.AsString())
			reasons = append(reasons, s.String("validation.traffic_class_reason"))
		}
	}
	return classes, reasons
}

func TestDirectReleasePathBaselineToPlan(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cw           func() any
		wantClass    string
		wantReason   string
		wantWatch    bool
		wantWarnings bool
	}{
		{"no traffic: no watch", func() any {
			return &cwBatch{traffic: func(string) bool { return false }, green: func(string) float64 { return 0 }}
		}, "low", "", false, false},
		{"traffic: watch", func() any {
			return &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
		}, "with_traffic", "", true, false},
		{"read failure: unmeasured, watch kept, warned", func() any { return &readFailsCW{cwBatch{green: func(string) float64 { return 0 }}} }, "unmeasured", "metrics_read_failed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, in, _, d := parService(t, 2, 2)
			switch m := tc.cw().(type) {
			case *cwBatch:
				d.Clients.Metrics = m
			case *readFailsCW:
				m.traffic = func(string) bool { return false }
				d.Clients.Metrics = m
			}
			rec, ctx := telemetrytest.NewRecorder(t)
			rep, err := Deploy(ctx, d, devInput(t, in))
			if err != nil || rep.Result != string(model.OpSucceeded) {
				t.Fatalf("Deploy: %v %+v", err, rep)
			}
			if got := countSleeps(e, 20*time.Second) > 0; got != tc.wantWatch {
				t.Fatalf("watch pings (20 s sleeps) = %v, want %v", got, tc.wantWatch)
			}
			classes, reasons := validationAttrs(t, rec)
			if len(classes) != 2 {
				t.Fatalf("traffic classes in the trace = %v, want one per function", classes)
			}
			for i := range classes {
				if classes[i] != tc.wantClass || reasons[i] != tc.wantReason {
					t.Fatalf("validation.traffic_class = %q (reason %q), want %q (%q)", classes[i], reasons[i], tc.wantClass, tc.wantReason)
				}
			}
			warned := false
			for _, w := range rep.Warnings {
				warned = warned || strings.Contains(w, "could not be measured")
			}
			if warned != tc.wantWarnings {
				t.Fatalf("warnings = %v, want a traffic warning: %v", rep.Warnings, tc.wantWarnings)
			}
		})
	}
}

// functionMetadata is function.release_metadata and its reason of a function, from the release_metadata events of
// recovery.plan (a function with no step has no function span).
func functionMetadata(t *testing.T, e *env, rec *telemetrytest.Recorder, key string) (state, reason string) {
	t.Helper()
	for _, ev := range rec.One(t, telemetry.SpanPlan).EventsNamed(telemetry.EventReleaseMetadata) {
		if ev.Attrs["function.name"].AsString() == e.names[key] {
			return ev.Attrs["function.release_metadata"].AsString(), ev.Attrs["function.release_metadata_reason"].AsString()
		}
	}
	t.Fatalf("no release_metadata event for %s", key)
	return "", ""
}

func TestReleasePathKeepsMetadataOfUnchangedFunctions(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	deploy := func(h, req string, tweak func(*Deps)) (Report, *telemetrytest.Recorder, error) {
		d := e.cbvDeps(cbvTraffic(0))
		if tweak != nil {
			tweak(&d)
		}
		rec, ctx := telemetrytest.NewRecorder(t)
		rep, err := Deploy(ctx, d, withRequest(devInput(t, e.execInput(h, "x-"+req)), req))
		return rep, rec, err
	}
	pkg := func(base int64, sha, codeA, codeB string) string {
		return e.uploadPkg(i64(base), pkgFn{key: "a", code: codeA, config: relCfg(sha, sha, nil)}, pkgFn{key: "b", code: codeB, config: relCfg(sha, sha, nil)})
	}

	if rep, _, err := deploy(pkg(1, "v1", "code-a", "code-b"), "r1", nil); err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("first release: %v %+v", err, rep)
	}
	va, vb := e.aliasVersion(t, "a"), e.aliasVersion(t, "b")

	// Same code, another release sha: no function has a step, the metadata is kept and the trace says so.
	mutations := e.mutations()
	rep, rec, err := deploy(pkg(2, "v2", "code-a", "code-b"), "r2", nil)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("second release: %v %+v", err, rep)
	}
	if steps := e.steps(t, rep.OperationID); len(steps) != 0 {
		t.Fatalf("second release has %d steps, want none", len(steps))
	}
	e.requireNoWrite(t, mutations, "a release that changes no function")
	for _, k := range []string{"a", "b"} {
		if st, why := functionMetadata(t, e, rec, k); st != "kept" || why != "" {
			t.Fatalf("function %s release_metadata = %q (%q), want kept", k, st, why)
		}
	}

	// The code of b changes: only b publishes; a keeps its version and its metadata.
	rep, rec, err = deploy(pkg(3, "v3", "code-a", "code-b-2"), "r3", nil)
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("third release: %v %+v", err, rep)
	}
	if e.aliasVersion(t, "a") != va || e.aliasVersion(t, "b") == vb {
		t.Fatalf("a=%s b=%s: only b should have a new version", e.aliasVersion(t, "a"), e.aliasVersion(t, "b"))
	}
	if _, _, env := e.versionConfig(t, "a", va); env["APP_VERSION"] != "v1" {
		t.Fatalf("a env = %v, want the deployed metadata", env)
	}
	if st, why := functionMetadata(t, e, rec, "a"); st != "kept" || why != "" {
		t.Fatalf("a release_metadata = %q (%q)", st, why)
	}
	if st, why := functionMetadata(t, e, rec, "b"); st != "reset" || why != "code_changed" {
		t.Fatalf("b release_metadata = %q (%q), want reset (code_changed)", st, why)
	}

	// The live environment cannot be read (it comes back empty): the metadata cannot be kept, and it is not silent.
	rep, rec, err = deploy(pkg(4, "v4", "code-a", "code-b-2"), "r4", func(d *Deps) {
		real := d.Observe
		d.Observe = func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
			snap, err := real(ctx, aliasName, targets)
			for k, f := range snap.Functions {
				f.Published.Env = nil
				snap.Functions[k] = f
			}
			return snap, err
		}
	})
	if err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("fourth release: %v %+v", err, rep)
	}
	if st, why := functionMetadata(t, e, rec, "a"); st != "reset" || why != "live_environment_empty" {
		t.Fatalf("a release_metadata = %q (%q), want reset (live_environment_empty)", st, why)
	}
	warned := false
	for _, w := range rep.Warnings {
		warned = warned || strings.Contains(w, "release metadata cannot be kept")
	}
	if !warned {
		t.Fatalf("warnings = %v, want the metadata fallback", rep.Warnings)
	}
}

// noGreenData is CloudWatch as the dev run 47416647267 saw it: the old version has traffic, the new one is being invoked
// but Lambda has not published a datapoint of it yet (GetMetricData answers with no values).
type noGreenData struct{ cwBatch }

func (m *noGreenData) GetMetricData(_ context.Context, in *cloudwatch.GetMetricDataInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricDataOutput, error) {
	out := &cloudwatch.GetMetricDataOutput{}
	for _, q := range in.MetricDataQueries {
		out.MetricDataResults = append(out.MetricDataResults, cwtypes.MetricDataResult{Id: q.Id})
	}
	return out, nil
}

// DEV-1014: a green with traffic but no datapoint at the end of the watch is insufficient data, not a failure: the
// healthcheck decides, the span says insufficient_data and a warning says why. Without the fix this rolled back.
func TestDirectWatchWithoutGreenDatapointsIsInsufficientDataNotRollback(t *testing.T) {
	e, in, _, d := parService(t, 2, 2)
	d.Clients.Metrics = &noGreenData{cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}}
	rec, ctx := telemetrytest.NewRecorder(t)
	rep, err := Deploy(ctx, d, devInput(t, in))
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	if countSleeps(e, 20*time.Second) == 0 {
		t.Fatal("no watch pings: the functions have traffic, the test proves nothing")
	}
	decisions := map[string]int{}
	for _, s := range rec.Named(telemetry.SpanValidate) {
		if v := s.String("validation.decision"); v != "" {
			decisions[v]++
		}
	}
	if decisions["insufficient_data"] != 2 || decisions["rollback"] != 0 {
		t.Fatalf("validation.decision of the rollout = %v, want insufficient_data for both functions", decisions)
	}
	warned := 0
	for _, w := range rep.Warnings {
		if strings.Contains(w, "no invocation datapoint") {
			warned++
		}
	}
	if warned != 2 {
		t.Fatalf("warnings = %v, want one per function", rep.Warnings)
	}
}
