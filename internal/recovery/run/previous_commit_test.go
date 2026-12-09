package run

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
)

const (
	pcSHA1 = "1111111111111111111111111111111111111111"
	pcSHA2 = "2222222222222222222222222222222222222222"
	pcSHA3 = "3333333333333333333333333333333333333333"
)

// pcMetrics is CloudWatch with 1000 invocations everywhere and 100 errors for each "function@version" in bad.
type pcMetrics map[string]bool

func (m pcMetrics) GetMetricStatistics(_ context.Context, in *cloudwatch.GetMetricStatisticsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	var fn, ver string
	for _, d := range in.Dimensions {
		switch aws.ToString(d.Name) {
		case "FunctionName":
			fn = aws.ToString(d.Value)
		case "ExecutedVersion":
			ver = aws.ToString(d.Value)
		}
	}
	sum := 0.0
	switch {
	case aws.ToString(in.MetricName) == "Invocations":
		sum = 1000
	case m[fn+"@"+ver]:
		sum = 100
	}
	return &cloudwatch.GetMetricStatisticsOutput{Datapoints: []cwtypes.Datapoint{{Sum: aws.Float64(sum)}}}, nil
}

// pcDeploy is one real deploy of the package h at commit sha.
func pcDeploy(t *testing.T, e *env, h, sha, req string, m pcMetrics) (Report, error) {
	t.Helper()
	return pcDeployV(t, e, h, sha, "", req, m)
}

// pcDeployV is pcDeploy with a release version (DEPLOY_VERSION).
func pcDeployV(t *testing.T, e *env, h, sha, version, req string, m pcMetrics) (Report, error) {
	t.Helper()
	in := withRequest(e.execInput(h, "x"+req), req)
	in.ReleaseSHA, in.ReleaseVersion = sha, version
	return Deploy(t.Context(), e.cbvDeps(m), in)
}

func pcRolledBack(t *testing.T, rep Report, err error) outcome.Outcome {
	t.Helper()
	var rb *RolledBackError
	if !errors.As(err, &rb) {
		t.Fatalf("err = %v %+v, want a rollback", err, rep)
	}
	o := BuildOutcome(err, rep, rService, rStage, outcome.Env{})
	if !strings.HasPrefix(string(o.ID), "rolled_back.") {
		t.Fatalf("outcome %s, want rolled_back.*", o.ID)
	}
	return o
}

func pcKeys(t *testing.T, o outcome.Outcome) map[string]any {
	t.Helper()
	b, err := json.Marshal(o)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func pcRequireTimes(t *testing.T, o outcome.Outcome) {
	t.Helper()
	if o.RollbackStartedAt <= 0 || o.RollbackFinishedAt <= 0 || o.RollbackStartedAt > o.RollbackFinishedAt {
		t.Fatalf("rollback times = %d .. %d, want both set and started <= finished", o.RollbackStartedAt, o.RollbackFinishedAt)
	}
}

// The deploy that rolled back writes the commit of the deploy that closed the generation it started from.
func TestRolledBackOutcomeNamesThePreviousCommit(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeploy(t, e, h1, pcSHA1, "r1", nil); err != nil {
		t.Fatalf("first deploy: %v %+v", err, rep)
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	rep, err := pcDeploy(t, e, h2, pcSHA2, "r2", pcMetrics{e.names["a"] + "@3": true})
	o := pcRolledBack(t, rep, err)

	if o.PreviousCommit != pcSHA1 {
		t.Fatalf("previousCommit = %q, want %s", o.PreviousCommit, pcSHA1)
	}
	if o.PreviousCommit == pcSHA2 {
		t.Fatal("previousCommit is the sha of the failed deploy")
	}
	pcRequireTimes(t, o)
	k := pcKeys(t, o)
	if k["previousCommit"] != pcSHA1 || k["rollbackStartedAt"] == nil || k["rollbackFinishedAt"] == nil {
		t.Fatalf("json = %v", k)
	}
	if _, ok := k["previousVersion"]; ok {
		t.Fatalf("previousVersion is written but the ledger does not record it: %v", k)
	}
	if k["schemaVersion"] != float64(1) {
		t.Fatalf("schemaVersion = %v", k["schemaVersion"])
	}
}

// Nothing closed the base generation (the service was just onboarded): the commit is unknown, so it is left out. Never the new sha.
func TestRolledBackOutcomeOmitsAnUnknownPreviousCommit(t *testing.T) {
	e, h := cbvService(t)
	rep, err := pcDeploy(t, e, h, pcSHA2, "r1", pcMetrics{e.names["a"] + "@2": true})
	o := pcRolledBack(t, rep, err)
	if o.PreviousCommit != "" {
		t.Fatalf("previousCommit = %q, want none", o.PreviousCommit)
	}
	pcRequireTimes(t, o) // the times do not depend on the commit
	if _, ok := pcKeys(t, o)["previousCommit"]; ok {
		t.Fatal("previousCommit key is present")
	}
}

// A closer whose release sha is valid for a deploy but not 40 hex characters (64 is accepted too) is not trusted.
func TestRolledBackOutcomeOmitsAMalformedPreviousCommit(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeploy(t, e, h1, strings.Repeat("a", 64), "r1", nil); err != nil {
		t.Fatalf("first deploy: %v %+v", err, rep)
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	rep, err := pcDeploy(t, e, h2, pcSHA2, "r2", pcMetrics{e.names["a"] + "@3": true})
	if o := pcRolledBack(t, rep, err); o.PreviousCommit != "" {
		t.Fatalf("previousCommit = %q, want none", o.PreviousCommit)
	}
}

// Functions that went back to different commits have no single previous commit: it is left out and the reason is logged.
func TestRolledBackOutcomeOmitsThePreviousCommitWhenFunctionsWentBackToDifferentOnes(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	pk := func(base int64, a, b string) string {
		return e.uploadPkg(i64(base), pkgFn{key: "a", code: a}, pkgFn{key: "b", code: b})
	}
	for i, d := range []struct{ a, b, sha string }{{"code-a2", "code-b", pcSHA1}, {"code-a", "code-b2", pcSHA2}} {
		if rep, err := pcDeploy(t, e, pk(int64(i+1), d.a, d.b), d.sha, "r"+d.sha[:1], nil); err != nil {
			t.Fatalf("deploy %s: %v %+v", d.sha[:1], err, rep)
		}
	}
	h := pk(3, "code-a3", "code-b3")
	bad := pcMetrics{e.names["b"] + "@3": true} // a rolls out first and is fine; b fails and takes a back with it

	rd, wr, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = wr
	rep, err := pcDeploy(t, e, h, pcSHA3, "r3", bad)
	os.Stdout = old
	_ = wr.Close()
	logged, _ := io.ReadAll(rd)

	o := pcRolledBack(t, rep, err)
	if o.PreviousCommit != "" {
		t.Fatalf("previousCommit = %q, want none for functions that went back to different commits", o.PreviousCommit)
	}
	if !strings.Contains(string(logged), "previousCommit omitted: the rolled back functions went back to different commits") {
		t.Fatalf("no log line about it:\n%s", logged)
	}
	pcRequireTimes(t, o)
}

// Only a deploy that rolled itself back carries the facts: the other outcomes never do, whatever the report holds.
func TestBuildOutcomeWritesTheRollbackFactsOnlyForARolledBackDeploy(t *testing.T) {
	rep := Report{PreviousCommit: pcSHA1, RollbackStartedAt: 10, RollbackFinishedAt: 20}
	for name, tc := range map[string]struct {
		err error
		rep Report
	}{
		"succeeded":   {nil, Report{Result: "SUCCEEDED", PreviousCommit: rep.PreviousCommit, RollbackStartedAt: 10, RollbackFinishedAt: 20}},
		"interrupted": {ErrResumeRequired, rep},
		"failed":      {errors.New("boom"), rep},
	} {
		t.Run(name, func(t *testing.T) {
			o := BuildOutcome(tc.err, tc.rep, rService, rStage, outcome.Env{})
			k := pcKeys(t, o)
			for _, key := range []string{"previousCommit", "previousVersion", "rollbackStartedAt", "rollbackFinishedAt"} {
				if _, ok := k[key]; ok {
					t.Fatalf("%s: %s is written: %v", o.ID, key, k)
				}
			}
		})
	}
	// A rollback with nothing known writes none of them either.
	o := BuildOutcome(&RolledBackError{OpID: "op-1", Cause: errors.New("x")}, Report{Result: "ROLLED_BACK"}, rService, rStage, outcome.Env{})
	if k := pcKeys(t, o); k["previousCommit"] != nil || k["rollbackStartedAt"] != nil {
		t.Fatalf("json = %v", k)
	}
}

// A deploy that succeeds writes none of them (real path).
func TestSucceededDeployWritesNoRollbackFacts(t *testing.T) {
	e, h := cbvService(t)
	rep, err := pcDeploy(t, e, h, pcSHA1, "r1", nil)
	if err != nil {
		t.Fatal(err)
	}
	k := pcKeys(t, BuildOutcome(err, rep, rService, rStage, outcome.Env{}))
	for _, key := range []string{"previousCommit", "previousVersion", "rollbackStartedAt", "rollbackFinishedAt"} {
		if _, ok := k[key]; ok {
			t.Fatalf("%s is written on success: %v", key, k)
		}
	}
}

func pcOpClosedAt(t *testing.T, e *env, gen int64) model.Op {
	t.Helper()
	ops, err := e.store.ListOpsClosedAt(t.Context(), rPK, gen)
	if err != nil || len(ops) != 1 {
		t.Fatalf("generation %d: %v, %d ops", gen, err, len(ops))
	}
	return ops[0]
}

// The deploy writes its version, trimmed, into the OP row; an empty one writes no attribute.
func TestDeployRecordsTheReleaseVersionInTheLedger(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeployV(t, e, h1, pcSHA1, "  v1.2.3 \n", "r1", nil); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	if got := pcOpClosedAt(t, e, 2).ReleaseVersion; got != "v1.2.3" {
		t.Fatalf("releaseVersion = %q, want v1.2.3", got)
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	if rep, err := pcDeployV(t, e, h2, pcSHA2, "   ", "r2", nil); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	op := pcOpClosedAt(t, e, 3)
	item, err := attributevalue.MarshalMap(op)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := item["releaseVersion"]; ok || op.ReleaseVersion != "" {
		t.Fatalf("an empty version wrote %q / %v", op.ReleaseVersion, item["releaseVersion"])
	}
}

// A rollback to a generation closed by a deploy that had a version fills previousVersion with it.
func TestRolledBackOutcomeNamesThePreviousVersion(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeployV(t, e, h1, pcSHA1, "v1.2.3", "r1", nil); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	rep, err := pcDeployV(t, e, h2, pcSHA2, "v1.2.4", "r2", pcMetrics{e.names["a"] + "@3": true})
	o := pcRolledBack(t, rep, err)
	if o.PreviousCommit != pcSHA1 || o.PreviousVersion != "v1.2.3" {
		t.Fatalf("previous = %q %q, want %s v1.2.3 (not the failed v1.2.4)", o.PreviousCommit, o.PreviousVersion, pcSHA1)
	}
	if k := pcKeys(t, o); k["previousVersion"] != "v1.2.3" {
		t.Fatalf("json = %v", k)
	}
}

// An old generation without a recorded version keeps the commit and leaves the version out, with a log line.
func TestRolledBackOutcomeOmitsTheVersionOfAnOldGeneration(t *testing.T) {
	e, h1 := cbvService(t)
	if rep, err := pcDeploy(t, e, h1, pcSHA1, "r1", nil); err != nil {
		t.Fatalf("%v %+v", err, rep)
	}
	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	rd, wr, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = wr
	rep, err := pcDeployV(t, e, h2, pcSHA2, "v1.2.4", "r2", pcMetrics{e.names["a"] + "@3": true})
	os.Stdout = old
	_ = wr.Close()
	logged, _ := io.ReadAll(rd)
	o := pcRolledBack(t, rep, err)
	if o.PreviousCommit != pcSHA1 || o.PreviousVersion != "" {
		t.Fatalf("previous = %q %q, want the commit and no version", o.PreviousCommit, o.PreviousVersion)
	}
	if !strings.Contains(string(logged), "previousVersion omitted: the deploy of commit 1111111 recorded no release version") {
		t.Fatalf("no log line about it:\n%s", logged)
	}
}

// Functions that went back to the same commit but different versions: the commit stays, the version is left out and logged.
func TestRolledBackOutcomeOmitsThePreviousVersionWhenFunctionsWentBackToDifferentOnes(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.serverlessFn("b", "code-b")
	e.seedService()
	pk := func(base int64, a, b string) string {
		return e.uploadPkg(i64(base), pkgFn{key: "a", code: a}, pkgFn{key: "b", code: b})
	}
	// The same commit is deployed twice with different versions; each time it changes one function.
	for i, d := range []struct{ a, b, v, req string }{{"code-a2", "code-b", "v1", "r1"}, {"code-a", "code-b2", "v2", "r2"}} {
		if rep, err := pcDeployV(t, e, pk(int64(i+1), d.a, d.b), pcSHA1, d.v, d.req, nil); err != nil {
			t.Fatalf("deploy %s: %v %+v", d.req, err, rep)
		}
	}
	rd, wr, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = wr
	rep, err := pcDeployV(t, e, pk(3, "code-a3", "code-b3"), pcSHA3, "v3", "r3", pcMetrics{e.names["b"] + "@3": true})
	os.Stdout = old
	_ = wr.Close()
	logged, _ := io.ReadAll(rd)
	o := pcRolledBack(t, rep, err)
	if o.PreviousCommit != pcSHA1 || o.PreviousVersion != "" {
		t.Fatalf("previous = %q %q, want the commit and no version", o.PreviousCommit, o.PreviousVersion)
	}
	if !strings.Contains(string(logged), "previousVersion omitted: the rolled back functions went back to different versions") {
		t.Fatalf("no log line about it:\n%s", logged)
	}
}
