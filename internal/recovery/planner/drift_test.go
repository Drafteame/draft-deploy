package planner

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func driftInt32(v int32) *int32 { return &v }

func driftBase() model.FunctionSnapshot {
	return model.FunctionSnapshot{
		Name: "svc-dev-a", Exists: true,
		RevisionID: "r1", AliasName: "live", AliasRevID: "a1",
		AliasRouting: map[string]float64{"3": 1},
		Versions:     []string{"1", "2", "3"},
		State:        "Active", LastUpdateStatus: "Successful",
		CodeSHA256: "latest-sha", PublishedCodeSHA256: "pub-sha",
		ReservedConcurrency:    driftInt32(10),
		ProvisionedConcurrency: driftInt32(2),
		ProvisionedStatus:      "READY",
		AsyncInvoke:            map[string]string{"maxRetries": "1"},
		Tags:                   map[string]string{"team": "x"},
		Published: model.PublishedConfig{
			Runtime: "provided.al2023", Handler: "bootstrap", MemoryMB: 128, TimeoutSec: 10,
			Layers:        []string{"layer:a:1", "layer:b:2"},
			Env:           map[string]string{"TOKEN": "s3cr3t-value", "MODE": "x"},
			EnvKeys:       []string{"MODE", "TOKEN"},
			RevisionID:    "pub-rev-1",
			SnapStart:     "None",
			Role:          "arn:role/r",
			Architectures: []string{"arm64"},
			VPCSubnetIDs:  []string{"sn-1", "sn-2"}, VPCSecurityGroupIDs: []string{"sg-1", "sg-2"},
		},
	}
}

func driftSnap(f model.FunctionSnapshot) model.Snapshot {
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": f}}
}

// driftClone returns an independent copy so parallel tests never share maps.
func driftClone(f model.FunctionSnapshot) model.FunctionSnapshot {
	c := f
	c.AliasRouting = map[string]float64{}
	for k, v := range f.AliasRouting {
		c.AliasRouting[k] = v
	}
	c.Versions = append([]string(nil), f.Versions...)
	c.AsyncInvoke = map[string]string{}
	for k, v := range f.AsyncInvoke {
		c.AsyncInvoke[k] = v
	}
	c.Tags = map[string]string{}
	for k, v := range f.Tags {
		c.Tags[k] = v
	}
	p := &c.Published
	p.Layers = append([]string(nil), p.Layers...)
	p.Architectures = append([]string(nil), p.Architectures...)
	p.VPCSubnetIDs = append([]string(nil), p.VPCSubnetIDs...)
	p.VPCSecurityGroupIDs = append([]string(nil), p.VPCSecurityGroupIDs...)
	p.EnvKeys = append([]string(nil), p.EnvKeys...)
	p.Env = map[string]string{}
	for k, v := range f.Published.Env {
		p.Env[k] = v
	}
	return c
}

func driftFields(r DriftReport) []string {
	var out []string
	for _, d := range r.Drifts {
		out = append(out, d.Function+"/"+d.Field)
	}
	return out
}

func TestDetectDriftCountsEachField(t *testing.T) {
	t.Parallel()
	cases := []struct {
		field  string
		mutate func(f *model.FunctionSnapshot)
	}{
		{"runtime", func(f *model.FunctionSnapshot) { f.Published.Runtime = "go1.x" }},
		{"handler", func(f *model.FunctionSnapshot) { f.Published.Handler = "other" }},
		{"memoryMb", func(f *model.FunctionSnapshot) { f.Published.MemoryMB = 256 }},
		{"timeoutSec", func(f *model.FunctionSnapshot) { f.Published.TimeoutSec = 30 }},
		{"layers", func(f *model.FunctionSnapshot) { f.Published.Layers = []string{"layer:b:2", "layer:a:1"} }},
		{"env.NEW", func(f *model.FunctionSnapshot) {
			f.Published.Env["NEW"] = "v"
			f.Published.EnvKeys = []string{"MODE", "NEW", "TOKEN"}
		}},
		{"env.MODE", func(f *model.FunctionSnapshot) {
			delete(f.Published.Env, "MODE")
			f.Published.EnvKeys = []string{"TOKEN"}
		}},
		{"ephemeralStorageMb", func(f *model.FunctionSnapshot) { f.Published.EphemeralStorageMB = 1024 }},
		{"tracing", func(f *model.FunctionSnapshot) { f.Published.Tracing = "Active" }},
		{"deadLetter", func(f *model.FunctionSnapshot) { f.Published.DeadLetter = "arn:dlq" }},
		{"kmsKeyArn", func(f *model.FunctionSnapshot) { f.Published.KMSKeyArn = "arn:kms" }},
		{"vpc.ipv6AllowedForDualStack", func(f *model.FunctionSnapshot) { f.Published.VPCIPv6AllowedForDualStack = true }},
		{"fileSystemConfigs", func(f *model.FunctionSnapshot) {
			f.Published.FileSystemConfigs = []model.FileSystemConfig{{ARN: "arn:efs", LocalMountPath: "/mnt"}}
		}},
		{"logging", func(f *model.FunctionSnapshot) { f.Published.Logging = &model.LoggingConfig{LogFormat: "JSON"} }},
		{"snapStart", func(f *model.FunctionSnapshot) { f.Published.SnapStart = "PublishedVersions" }},
		{"role", func(f *model.FunctionSnapshot) { f.Published.Role = "arn:role/other" }},
		{"architectures", func(f *model.FunctionSnapshot) { f.Published.Architectures = []string{"x86_64"} }},
		{"vpc.subnetIds", func(f *model.FunctionSnapshot) { f.Published.VPCSubnetIDs = []string{"sn-1", "sn-9"} }},
		{"vpc.securityGroupIds", func(f *model.FunctionSnapshot) { f.Published.VPCSecurityGroupIDs = nil }},
		{"code.publishedSha256", func(f *model.FunctionSnapshot) { f.PublishedCodeSHA256 = "other" }},
		{"alias", func(f *model.FunctionSnapshot) { f.AliasName = "" }},
		{"alias.routing", func(f *model.FunctionSnapshot) { f.AliasRouting = map[string]float64{"2": 1} }},
		{"alias.routing", func(f *model.FunctionSnapshot) { f.AliasRouting = map[string]float64{"3": 0.9, "2": 0.1} }},
		{"asyncInvoke.maxRetries", func(f *model.FunctionSnapshot) { f.AsyncInvoke["maxRetries"] = "2" }},
		{"tags.team", func(f *model.FunctionSnapshot) { f.Tags["team"] = "y" }},
		{"tags.extra", func(f *model.FunctionSnapshot) { f.Tags["extra"] = "1" }},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			t.Parallel()
			base := driftBase()
			obs := driftClone(base)
			tc.mutate(&obs)
			b := driftSnap(base)
			rep := DetectDrift(&b, driftSnap(obs))
			if !rep.Drifted() || rep.Status != DriftStatusDrift || rep.BlockReason != model.BlockDrift {
				t.Fatalf("report = %+v, want drift with BlockDrift", rep)
			}
			if got, want := driftFields(rep), []string{"a/" + tc.field}; !reflect.DeepEqual(got, want) {
				t.Fatalf("fields = %v, want %v", got, want)
			}
		})
	}
}

func TestDetectDriftIgnoresVolatileFields(t *testing.T) {
	t.Parallel()
	cases := map[string]func(f *model.FunctionSnapshot){
		"RevisionId":        func(f *model.FunctionSnapshot) { f.RevisionID = "r2" },
		"AliasRevID":        func(f *model.FunctionSnapshot) { f.AliasRevID = "a2" },
		"Versions":          func(f *model.FunctionSnapshot) { f.Versions = []string{"1", "2", "3", "4"} },
		"latest CodeSHA256": func(f *model.FunctionSnapshot) { f.CodeSHA256 = "new-latest" },
		"ProvisionedStatus": func(f *model.FunctionSnapshot) { f.ProvisionedStatus = "IN_PROGRESS" },
		"ProvisionedReason": func(f *model.FunctionSnapshot) { f.ProvisionedReason = "scaling" },
		"Name":              func(f *model.FunctionSnapshot) { f.Name = "renamed" },
		"aws tag added":     func(f *model.FunctionSnapshot) { f.Tags["aws:cloudformation:stack-name"] = "s" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := driftBase()
			obs := driftClone(base)
			mutate(&obs)
			b := driftSnap(base)
			rep := DetectDrift(&b, driftSnap(obs))
			if rep.Status != DriftStatusClean || rep.Drifted() || len(rep.Drifts) != 0 || rep.BlockReason != "" {
				t.Fatalf("report = %+v, want clean", rep)
			}
		})
	}
}

func TestDetectDriftNormalizesEquivalentValues(t *testing.T) {
	t.Parallel()
	cases := map[string]func(base, obs *model.FunctionSnapshot){
		"snapstart empty vs None": func(base, obs *model.FunctionSnapshot) {
			base.Published.SnapStart, obs.Published.SnapStart = "", "None"
		},
		"subnets other order": func(_, obs *model.FunctionSnapshot) {
			obs.Published.VPCSubnetIDs = []string{"sn-2", "sn-1"}
		},
		"security groups other order": func(_, obs *model.FunctionSnapshot) {
			obs.Published.VPCSecurityGroupIDs = []string{"sg-2", "sg-1"}
		},
		"nil vs empty maps": func(base, obs *model.FunctionSnapshot) {
			base.Tags, obs.Tags = nil, map[string]string{}
			base.AsyncInvoke, obs.AsyncInvoke = nil, nil
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := driftBase()
			obs := driftClone(base)
			mutate(&base, &obs)
			b := driftSnap(base)
			if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean {
				t.Fatalf("report = %+v, want clean", rep)
			}
		})
	}
}

func TestDetectDriftNoBaseline(t *testing.T) {
	t.Parallel()
	rep := DetectDrift(nil, driftSnap(driftBase()))
	if rep.Status != DriftStatusNoBaseline || rep.Drifted() || rep.BlockReason != "" {
		t.Fatalf("report = %+v", rep)
	}
	if err := CheckDrift(nil, driftSnap(driftBase())); !errors.Is(err, ErrNoBaseline) || errors.Is(err, ErrDrift) {
		t.Fatalf("err = %v, want ErrNoBaseline", err)
	}
}

func TestDetectDriftFunctionDeletedByHand(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftBase())
	gone := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": {Name: "svc-dev-a"}}}
	rep := DetectDrift(&b, gone)
	if !rep.Drifted() || !reflect.DeepEqual(driftFields(rep), []string{"a/exists"}) {
		t.Fatalf("report = %+v", rep)
	}
}

func TestDetectDriftBaselineKeyNotObserved(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftBase())
	rep := DetectDrift(&b, model.Snapshot{})
	if rep.Status != DriftStatusNotObserved || rep.Drifted() || !reflect.DeepEqual(rep.NotObserved, []string{"a"}) {
		t.Fatalf("report = %+v", rep)
	}
	err := CheckDrift(&b, model.Snapshot{})
	var ne *NotObservedError
	if !errors.Is(err, ErrNotObserved) || errors.Is(err, ErrDrift) || !errors.As(err, &ne) || !strings.Contains(err.Error(), "a") {
		t.Fatalf("err = %v", err)
	}
	// A baseline function recorded as absent and not observed is harmless.
	absent := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": {Name: "n"}}}
	if rep := DetectDrift(&absent, model.Snapshot{}); rep.Status != DriftStatusClean {
		t.Fatalf("absent in baseline, unobserved: %+v", rep)
	}
}

func TestDetectDriftAbsentInBoth(t *testing.T) {
	t.Parallel()
	absent := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": {Name: "svc-dev-a"}}}
	if rep := DetectDrift(&absent, absent); rep.Status != DriftStatusClean || len(rep.Unbaselined) != 0 {
		t.Fatalf("report = %+v", rep)
	}
}

func TestDetectDriftFunctionCreatedByHandIsDrift(t *testing.T) {
	t.Parallel()
	absent := model.FunctionSnapshot{Name: "n"}
	cases := map[string]model.Snapshot{
		"not in baseline":    {Functions: map[string]model.FunctionSnapshot{"a": driftBase()}},
		"absent in baseline": {Functions: map[string]model.FunctionSnapshot{"a": driftBase(), "z": absent}},
	}
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": driftBase(), "z": driftBase()}}
	for name, base := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rep := DetectDrift(&base, obs)
			if !rep.Drifted() || rep.BlockReason != model.BlockDrift || !reflect.DeepEqual(driftFields(rep), []string{"z/exists"}) {
				t.Fatalf("report = %+v", rep)
			}
			if d := rep.Drifts[0]; d.Baseline != "false" || d.Observed != "true" {
				t.Fatalf("drift = %+v", d)
			}
			if err := CheckDrift(&base, obs); !errors.Is(err, ErrDrift) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestDetectDriftUnbaselinedUnstableCannotBeJudged(t *testing.T) {
	t.Parallel()
	base := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": driftBase()}}
	z := driftBase()
	z.LastUpdateStatus = "InProgress"
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": driftBase(), "z": z}}
	rep := DetectDrift(&base, obs)
	if rep.Status != DriftStatusUnstable || !reflect.DeepEqual(rep.Unbaselined, []string{"z"}) || rep.Drifted() {
		t.Fatalf("report = %+v", rep)
	}
}

func TestDetectDriftStability(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		mutate    func(f *model.FunctionSnapshot)
		status    DriftStatus
		retryable bool
	}{
		{"inactive is stable", func(f *model.FunctionSnapshot) { f.State = "Inactive" }, DriftStatusClean, false},
		{"empty last update is stable", func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "" }, DriftStatusClean, false},
		{"update in progress", func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "InProgress" }, DriftStatusUnstable, true},
		{"state pending", func(f *model.FunctionSnapshot) { f.State = "Pending" }, DriftStatusUnstable, true},
		{"update failed", func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "Failed" }, DriftStatusUnstable, false},
		{"state failed", func(f *model.FunctionSnapshot) { f.State = "Failed" }, DriftStatusUnstable, false},
		{"empty state", func(f *model.FunctionSnapshot) { f.State = "" }, DriftStatusUnstable, false},
		{"unknown state", func(f *model.FunctionSnapshot) { f.State = "Weird" }, DriftStatusUnstable, false},
		{"unknown last update", func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "Weird" }, DriftStatusUnstable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := driftBase()
			obs := driftClone(base)
			tc.mutate(&obs)
			b := driftSnap(base)
			rep := DetectDrift(&b, driftSnap(obs))
			if rep.Status != tc.status || rep.Drifted() {
				t.Fatalf("report = %+v, want %s", rep, tc.status)
			}
			err := CheckDrift(&b, driftSnap(obs))
			if tc.status == DriftStatusClean {
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				return
			}
			var ue *UnstableError
			if !errors.Is(err, ErrUnstableObservation) || errors.Is(err, ErrDrift) || !errors.As(err, &ue) {
				t.Fatalf("err = %v", err)
			}
			if ue.Retryable() != tc.retryable || errors.Is(err, ErrUnstableRetryable) != tc.retryable || errors.Is(err, ErrUnstableTerminal) == tc.retryable {
				t.Fatalf("retryable = %v, err = %v", ue.Retryable(), err)
			}
		})
	}
}

func TestUnstableErrorKeepsDriftOfOtherFunctions(t *testing.T) {
	t.Parallel()
	base := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": driftBase(), "b": driftBase(), "c": driftBase()}}
	a := driftClone(driftBase())
	a.Published.MemoryMB = 999
	a.Published.Env["NEWVAR"] = "LEAKED-VALUE"
	a.Published.EnvKeys = []string{"MODE", "NEWVAR", "TOKEN"}
	b := driftClone(driftBase())
	b.State = "Failed"
	c := driftClone(driftBase())
	c.LastUpdateStatus = "InProgress"
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"a": a, "b": b, "c": c}}
	rep := DetectDrift(&base, obs)
	if rep.Status != DriftStatusUnstable || rep.BlockReason != model.BlockDrift || !rep.Drifted() ||
		!reflect.DeepEqual(rep.Terminal, []string{"b"}) || !reflect.DeepEqual(rep.Retryable, []string{"c"}) ||
		!reflect.DeepEqual(driftFields(rep), []string{"a/env.NEWVAR", "a/memoryMb"}) {
		t.Fatalf("report = %+v", rep)
	}
	err := CheckDrift(&base, obs)
	var ue *UnstableError
	if !errors.As(err, &ue) || ue.Retryable() || !errors.Is(err, ErrUnstableTerminal) || !errors.Is(err, ErrDrift) || !errors.Is(err, ErrUnstableObservation) {
		t.Fatalf("err = %v", err)
	}
	for _, want := range []string{"b", "c", "a: memoryMb was 128, now 999", "a: env.NEWVAR was added"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q:\n%s", want, err)
		}
	}
	if strings.Contains(err.Error(), "LEAKED-VALUE") {
		t.Errorf("message leaks env value:\n%s", err)
	}
}

func TestDetectDriftReportIsSortedAndDeterministic(t *testing.T) {
	t.Parallel()
	mk := func(mem int32) model.FunctionSnapshot {
		f := driftClone(driftBase())
		f.Published.MemoryMB = mem
		f.Tags["team"] = "y"
		f.Published.Handler = "h"
		return f
	}
	base := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"b": driftBase(), "a": driftBase(), "c": driftBase()}}
	obs := model.Snapshot{Functions: map[string]model.FunctionSnapshot{"c": mk(1), "a": mk(2), "b": mk(3)}}
	want := []string{"a/handler", "a/memoryMb", "a/tags.team", "b/handler", "b/memoryMb", "b/tags.team", "c/handler", "c/memoryMb", "c/tags.team"}
	for range 20 {
		rep := DetectDrift(&base, obs)
		if got := driftFields(rep); !reflect.DeepEqual(got, want) {
			t.Fatalf("fields = %v, want %v", got, want)
		}
	}
}

func TestCheckDriftCleanReturnsNil(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftBase())
	if err := CheckDrift(&b, driftSnap(driftClone(driftBase()))); err != nil {
		t.Fatalf("err = %v", err)
	}
}

func TestDriftErrorIsReadableAndHidesEnvValues(t *testing.T) {
	t.Parallel()
	base := driftBase()
	obs := driftClone(base)
	obs.Published.MemoryMB = 512
	obs.Published.Env["TOKEN"] = "NEW-SECRET-VALUE"
	obs.Published.Env["ADDED"] = "ADDED-SECRET"
	obs.Published.EnvKeys = []string{"ADDED", "TOKEN"}
	delete(obs.Published.Env, "MODE")
	b := driftSnap(base)
	err := CheckDrift(&b, driftSnap(obs))
	var de *DriftError
	if !errors.Is(err, ErrDrift) || !errors.As(err, &de) {
		t.Fatalf("err = %v, want DriftError", err)
	}
	msg := err.Error()
	for _, want := range []string{"a: memoryMb was 128, now 512", "env.ADDED was added", "env.MODE was removed", "--adopt-drift --reason", "adopt"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message lacks %q:\n%s", want, msg)
		}
	}
	for _, secret := range []string{"s3cr3t-value", "NEW-SECRET-VALUE", "ADDED-SECRET"} {
		if strings.Contains(msg, secret) {
			t.Errorf("message leaks %q:\n%s", secret, msg)
		}
	}
	for _, d := range de.Report.Drifts {
		if d.Sensitive && (strings.Contains(d.Baseline, "secret") || strings.Contains(d.Observed, "SECRET") || strings.Contains(d.Observed, "s3cr3t")) {
			t.Errorf("report leaks a value: %+v", d)
		}
	}
}

// Env values are never persisted: a baseline after a Get has no Env, only
// EnvKeys and RevisionID. Comparing values would give false drift.
func driftStored(f model.FunctionSnapshot) model.FunctionSnapshot {
	c := driftClone(f)
	c.Published.Env = nil
	return c
}

func TestEnvValuesAreNotComparedAfterGet(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	if rep := DetectDrift(&b, driftSnap(driftClone(driftBase()))); rep.Status != DriftStatusClean {
		t.Fatalf("report = %+v, want clean (baseline holds no env values)", rep)
	}
}

func TestEnvDriftByRevisionID(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	same := driftClone(driftBase())
	same.Published.Env["MODE"] = "changed-value" // same keys, same RevisionId
	if rep := DetectDrift(&b, driftSnap(same)); rep.Status != DriftStatusClean {
		t.Fatalf("same RevisionId: %+v", rep)
	}
	// The alias serves the SAME version: a moved RevisionId is metadata, not
	// drift (see TestSameVersionRevisionChangeIsNotDrift). Drift needs a version
	// number that cannot be compared: no routing in the baseline.
	nb := driftStored(driftBase())
	nb.AliasRouting = nil
	b = driftSnap(nb)
	same.AliasRouting = nil
	moved := driftClone(same)
	moved.Published.RevisionID = "pub-rev-2"
	rep := DetectDrift(&b, driftSnap(moved))
	if !rep.Drifted() || len(rep.Drifts) != 1 || rep.Drifts[0].Reason != "revision changed: unobservable change (env values?)" || rep.BlockReason != model.BlockDrift {
		t.Fatalf("report = %+v", rep)
	}
	err := CheckDrift(&b, driftSnap(moved))
	if !errors.Is(err, ErrDrift) || !strings.Contains(err.Error(), "a: revision changed: unobservable change (env values?)") || strings.Contains(err.Error(), "changed-value") {
		t.Fatalf("err = %v", err)
	}
}

func TestRevisionChangeExplainedByObservableFieldReportsOnlyThatField(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.MemoryMB = 256
	obs.Published.RevisionID = "pub-rev-2"
	rep := DetectDrift(&b, driftSnap(obs))
	if got, want := driftFields(rep), []string{"a/memoryMb"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("fields = %v, want %v", got, want)
	}
}

func TestOldBaselineIsNotComparableInNewFields(t *testing.T) {
	t.Parallel()
	old := driftClone(driftBase())
	old.Published.EnvKeys, old.Published.RevisionID, old.Published.Env = nil, "", nil
	b := driftSnap(old)
	obs := driftClone(driftBase())
	obs.Published.Tracing = "Active"
	obs.Published.KMSKeyArn = "arn:kms"
	obs.Published.EphemeralStorageMB = 1024
	obs.Published.Logging = &model.LoggingConfig{LogFormat: "JSON"}
	obs.Published.RevisionID = "pub-rev-9"
	obs.Published.EnvKeys = []string{"A", "B"}
	if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean {
		t.Fatalf("report = %+v, want clean for an old baseline", rep)
	}
}

func TestObservedWithoutRevisionIDIsNotComparable(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.RevisionID = ""
	if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean {
		t.Fatalf("report = %+v", rep)
	}
}

func TestEnvKeysFallBackToEnvWhenObservedHasNoEnvKeys(t *testing.T) {
	t.Parallel()
	b := driftSnap(driftStored(driftBase()))
	obs := driftClone(driftBase())
	obs.Published.EnvKeys = nil // L1 has not filled EnvKeys yet
	if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean {
		t.Fatalf("report = %+v", rep)
	}
	obs.Published.Env["EXTRA"] = "v"
	if got := driftFields(DetectDrift(&b, driftSnap(obs))); !reflect.DeepEqual(got, []string{"a/env.EXTRA"}) {
		t.Fatalf("fields = %v", got)
	}
}

// An unset field means the AWS default on both sides: never a false drift.
func TestNewFieldDefaultsAreNormalizedOnBothSides(t *testing.T) {
	t.Parallel()
	cases := map[string]func(base, obs *model.FunctionSnapshot){
		"ephemeral 0 vs 512": func(b, o *model.FunctionSnapshot) {
			b.Published.EphemeralStorageMB, o.Published.EphemeralStorageMB = 0, 512
		},
		"ephemeral 512 vs 0": func(b, o *model.FunctionSnapshot) {
			b.Published.EphemeralStorageMB, o.Published.EphemeralStorageMB = 512, 0
		},
		"tracing empty vs default": func(b, o *model.FunctionSnapshot) { b.Published.Tracing, o.Published.Tracing = "", "PassThrough" },
		"tracing default vs empty": func(b, o *model.FunctionSnapshot) { b.Published.Tracing, o.Published.Tracing = "PassThrough", "" },
		"snapstart empty vs None":  func(b, o *model.FunctionSnapshot) { b.Published.SnapStart, o.Published.SnapStart = "", "None" },
		"logging nil vs Text": func(b, o *model.FunctionSnapshot) {
			b.Published.Logging, o.Published.Logging = nil, &model.LoggingConfig{LogFormat: "Text"}
		},
		"logging Text vs nil": func(b, o *model.FunctionSnapshot) {
			b.Published.Logging, o.Published.Logging = &model.LoggingConfig{LogFormat: "Text"}, nil
		},
		"logging empty vs nil": func(b, o *model.FunctionSnapshot) {
			b.Published.Logging, o.Published.Logging = &model.LoggingConfig{}, nil
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := driftClone(driftBase())
			obs := driftClone(driftBase())
			mutate(&base, &obs)
			b := driftSnap(base)
			if rep := DetectDrift(&b, driftSnap(obs)); rep.Status != DriftStatusClean {
				t.Fatalf("report = %+v, want clean", rep)
			}
		})
	}
}

func TestNewFieldRealChangesAgainstDefaultsAreDrift(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		field  string
		mutate func(o *model.FunctionSnapshot)
	}{
		"ephemeral": {"ephemeralStorageMb", func(o *model.FunctionSnapshot) { o.Published.EphemeralStorageMB = 1024 }},
		"tracing":   {"tracing", func(o *model.FunctionSnapshot) { o.Published.Tracing = "Active" }},
		"logging":   {"logging", func(o *model.FunctionSnapshot) { o.Published.Logging = &model.LoggingConfig{LogFormat: "JSON"} }},
		"log level": {"logging", func(o *model.FunctionSnapshot) {
			o.Published.Logging = &model.LoggingConfig{ApplicationLogLevel: "DEBUG"}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			base := driftClone(driftBase()) // defaults left unset
			obs := driftClone(driftBase())
			tc.mutate(&obs)
			b := driftSnap(base)
			if got := driftFields(DetectDrift(&b, driftSnap(obs))); !reflect.DeepEqual(got, []string{"a/" + tc.field}) {
				t.Fatalf("fields = %v", got)
			}
		})
	}
}
