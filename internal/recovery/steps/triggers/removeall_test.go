package triggers_test

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

const otherQueue = "arn:aws:sqs:us-east-1:123456789012:other"

func emptyInput() triggers.SyncInput {
	return triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, RemoveAll: true}
}

// The mappings a Sync creates carry the owner tag, and the step result says which mapping it created and what an updated one had.
func TestSyncTagsTheMappingsItCreatesAndRecordsWhatItChanged(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(otherQueue, 25) // exists already: it is updated, never tagged
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: []map[string]any{
		{"sqs": map[string]any{"arn": queue, "batchSize": 5}},
		{"sqs": map[string]any{"arn": otherQueue, "batchSize": 7}},
	}}
	if _, err := e.steps(e.engine()).Sync(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	var created *int
	for i, c := range e.aws.created {
		if c.Tags[triggers.OwnerTagKey] != triggers.OwnerTagValue {
			t.Fatalf("created mapping %d has no owner tag: %v", i, c.Tags)
		}
		created = &i
	}
	if created == nil || len(e.aws.created) != 1 {
		t.Fatalf("created = %d", len(e.aws.created))
	}
	var row model.Step
	for _, r := range e.ledger() {
		if r.Kind == model.StepSyncTriggers {
			row = r
		}
	}
	var res struct {
		Mappings []triggers.MappingChange `json:"mappings"`
	}
	if err := json.Unmarshal([]byte(row.Result), &res); err != nil || len(res.Mappings) != 2 {
		t.Fatalf("result %q: %v", row.Result, err)
	}
	made, updated := res.Mappings[0], res.Mappings[1]
	if !made.Created || made.UUID == "" || made.Source != "sqs" {
		t.Fatalf("created = %+v", made)
	}
	if updated.Created || updated.UUID == "" || updated.PreviousBatchSize == nil || *updated.PreviousBatchSize != 25 {
		t.Fatalf("updated = %+v", updated)
	}
}

// An events list with nothing left to manage removes what draft-deploy created and nothing else.
func TestRemoveStaleOfAnEmptyListRemovesOnlyWhatDraftDeployCreated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 10) // created by draft-deploy
	e.aws.seedMapping(otherQueue, 10) // adopted or somebody else's: no owner tag
	e.aws.seedRule(fn + "-eb-orders") // a rule draft-deploy built
	e.aws.seedRule("serverless-rule") // a rule it did not build
	en := e.engine()
	e.validate(en, `{"healthcheck":"passed"}`)
	res, err := e.steps(en).RemoveStale(t.Context(), emptyInput())
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if got := e.aws.mappingArns(); !reflect.DeepEqual(got, []string{otherQueue}) {
		t.Fatalf("mappings = %v", got)
	}
	if got := e.aws.ruleNames(); !slices.Equal(got, []string{"serverless-rule"}) {
		t.Fatalf("rules = %v", got)
	}
	if ok, _, err := e.steps(en).VerifyRemoveStale(emptyInput())(t.Context()); !ok || err != nil {
		t.Fatalf("verify: %v, %v", ok, err)
	}
}

// Without RemoveAll an empty events list is what it always was: nothing to do, no step.
func TestRemoveStaleOfAnEmptyListWithoutRemoveAllDoesNothing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 10)
	en := e.engine()
	e.validate(en, `{"healthcheck":"passed"}`)
	in := emptyInput()
	in.RemoveAll = false
	if _, err := e.steps(en).RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if e.aws.count("DeleteEventSourceMapping") != 0 || e.aws.count("ListEventSourceMappings") != 0 || len(e.aws.mappingArns()) != 1 {
		t.Fatal("an empty list without RemoveAll touched AWS")
	}
}
