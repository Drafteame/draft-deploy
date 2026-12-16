package run

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// chiWithEventsDeployed leaves the service at a generation whose deploy synchronized the triggers of function a: the queue mapping
// (batch 10) and a schedule. The mapping is the one a previous deploy created, or one adopted from Serverless (owned false).
func chiWithEventsDeployed(t *testing.T, owned bool) *chiSvc {
	t.Helper()
	c, _ := chiAtValidation(t, "fail", chiPreviousBatch)
	if owned {
		c.w.tagMapping("uuid-prev")
	}
	if res, err := c.rollback(t); err != nil || res.Status != model.OpRolledBack {
		t.Fatalf("setup rollback: %v (%+v)", err, res)
	}
	cfg := baseConfig()
	cfg["events"] = set([]any{
		map[string]any{"sqs": map[string]any{"arn": chiQueue, "batchSize": 10}},
		map[string]any{"schedule": map[string]any{"name": "nightly", "rate": "rate(1 day)"}},
	})
	h := c.e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3", config: cfg})
	in := c.withService(c.e.execInput(h, "x2"))
	in.RequestID = "req-2"
	if rep, err := Deploy(t.Context(), c.deps(), in); err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("setup deploy with events: %v (%+v)", err, rep)
	}
	return c
}

func (c *chiSvc) deployWithoutEvents(t *testing.T, base int64, code, exec string) (Report, error) {
	t.Helper()
	h := c.e.uploadPkg(i64(base), pkgFn{key: "a", code: code, config: baseConfig()})
	in := c.withService(c.e.execInput(h, exec))
	in.RequestID = "req-" + exec
	return Deploy(t.Context(), c.deps(), in)
}

func (c *chiSvc) syncSteps(t *testing.T) (n int) {
	t.Helper()
	ops, err := c.e.store.ListOpsClosedAt(t.Context(), rPK, c.e.state(t).Generation)
	if err != nil || len(ops) != 1 {
		t.Fatalf("closing operation: %v (%d)", err, len(ops))
	}
	for _, r := range c.e.steps(t, strings.TrimPrefix(ops[0].SK, "OP#")) {
		if r.Kind == model.StepSyncTriggers {
			n++
		}
	}
	return n
}

// The events of a function become empty: the mapping draft-deploy created is deleted, in the same deploy.
func TestDeployThatEmptiesTheEventsRemovesTheMappingsDraftDeployCreated(t *testing.T) {
	c := chiWithEventsDeployed(t, true)

	rep, err := c.deployWithoutEvents(t, 3, "code-a4", "x3")

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if got := c.w.snapshot().Mappings; len(got) != 0 {
		t.Fatalf("mappings = %v, want none", got)
	}
}

// A mapping with no owner tag (adopted from Serverless) stays and the report says so.
func TestDeployThatEmptiesTheEventsKeepsUntaggedMappingsAndSaysSo(t *testing.T) {
	c := chiWithEventsDeployed(t, false)

	rep, err := c.deployWithoutEvents(t, 3, "code-a4", "x3")

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if got := c.w.snapshot().Mappings; !reflect.DeepEqual(got, []string{chiQueue + "/10"}) {
		t.Fatalf("mappings = %v, want the untagged one to stay", got)
	}
	found := false
	for _, w := range rep.Warnings {
		found = found || strings.Contains(w, "no draft-deploy owner tag")
	}
	if !found {
		t.Fatalf("warnings %q do not say the untagged mapping stays", rep.Warnings)
	}
}

// Only the deploy right after the change visits the function: later deploys with no events make no trigger step and no call.
func TestDeployWithoutEventsAfterTheClearingMakesNoTriggerCall(t *testing.T) {
	c := chiWithEventsDeployed(t, true)
	if rep, err := c.deployWithoutEvents(t, 3, "code-a4", "x3"); err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("clearing deploy: %v (%+v)", err, rep)
	}
	lists := c.w.count("ListEventSourceMappings")
	tags := c.w.count("ListTags")

	rep, err := c.deployWithoutEvents(t, 4, "code-a5", "x4")

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("next deploy: %v (%+v)", err, rep)
	}
	if got := c.w.count("ListEventSourceMappings") - lists; got != 0 || c.w.count("ListTags") != tags {
		t.Fatalf("a deploy of a function that never had events listed mappings %d time(s)", got)
	}
	if n := c.syncSteps(t); n != 0 {
		t.Fatalf("%d SYNC_TRIGGERS step(s) in a deploy with no events", n)
	}
}
