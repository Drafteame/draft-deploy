package run

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
)

func ledgerRow(kind model.StepKind, status model.StepStatus, function, result string) model.Step {
	return model.Step{Kind: kind, Status: status, Function: function, Result: result}
}

// The version a function's alias must serve after a rollout is the one of ITS last CONFIRMED PUBLISH_VERSION: not another
// function's, not an earlier one, not one that did not finish.
func TestPublishedVersionIsTheLastConfirmedOneOfTheFunction(t *testing.T) {
	rows := []model.Step{
		ledgerRow(model.StepPublishVersion, model.StepConfirmed, "fa", `{"version":"2"}`),
		ledgerRow(model.StepPublishVersion, model.StepConfirmed, "fb", `{"version":"7"}`),
		ledgerRow(model.StepPublishVersion, model.StepConfirmed, "fa", `{"version":"3"}`),
		ledgerRow(model.StepPublishVersion, model.StepFailed, "fa", `{"version":"9"}`),
		ledgerRow(model.StepPublishVersion, model.StepConfirmed, "fb", `{"version":"8"}`),
		ledgerRow(model.StepUpdateAlias, model.StepConfirmed, "fa", `{"version":"5"}`),
	}
	for fn, want := range map[string]string{"fa": "3", "fb": "8"} {
		if got, ok := publishedVersions(rows, fn); !ok || got != want {
			t.Errorf("%s: published %q (%v), want %q", fn, got, ok, want)
		}
	}
	if got, ok := publishedVersions(rows, "fc"); ok {
		t.Errorf("fc: published %q, want none", got)
	}
}

// A step that ended FAILED and never ran again is a real failure of ITS lane: the CONFIRMED step of the same kind of another
// function does not make up for it.
func TestFailedStepIsRerunOnlyByTheSameLane(t *testing.T) {
	x := &executor{plan: &Plan{}}
	failedA := ledgerRow(model.StepUpdateCode, model.StepFailed, "fa", "")
	for name, tc := range map[string]struct {
		rows    []model.Step
		refused bool
	}{
		"never run again":                  {[]model.Step{failedA}, true},
		"another lane confirmed the kind":  {[]model.Step{failedA, ledgerRow(model.StepUpdateCode, model.StepConfirmed, "fb", "")}, true},
		"the lane ran it again":            {[]model.Step{failedA, ledgerRow(model.StepUpdateCode, model.StepConfirmed, "fa", "")}, false},
		"the lane confirmed it BEFORE":     {[]model.Step{ledgerRow(model.StepUpdateCode, model.StepConfirmed, "fa", ""), failedA}, true},
		"the lane confirmed another kind":  {[]model.Step{failedA, ledgerRow(model.StepPublishVersion, model.StepConfirmed, "fa", "")}, true},
		"a validation is run again anyway": {[]model.Step{ledgerRow(model.StepValidateService, model.StepFailed, "fa", "")}, false},
	} {
		t.Run(name, func(t *testing.T) {
			err := x.checkRolloutProven(tc.rows)
			if _, ok := err.(*RestoredLedgerError); ok != tc.refused {
				t.Fatalf("err = %v, want refused=%v", err, tc.refused)
			}
		})
	}
}

// The validation is complete only when EVERY function it covers has its own CONFIRMED, passed row.
func TestValidationIsCompleteOnlyWhenEveryFunctionPassed(t *testing.T) {
	x := &executor{plan: &Plan{Steps: []PlanStep{{Kind: model.StepValidateService, Spec: StepSpec{ValidateService: []alias.Params{{Function: "fa"}, {Function: "fb"}}}}}},
		keyOfName: map[string]string{"fa": "a", "fb": "b"}}
	passed := func(fn string) model.Step {
		return ledgerRow(model.StepValidateService, model.StepConfirmed, fn, `{"healthcheck":"passed"}`)
	}
	skipped := ledgerRow(model.StepValidateService, model.StepConfirmed, "fb", `{"healthcheck":"skipped"}`)
	for name, tc := range map[string]struct {
		rows []model.Step
		want bool
	}{
		"both passed":           {[]model.Step{passed("fa"), passed("fb")}, true},
		"only one passed":       {[]model.Step{passed("fa")}, false},
		"one only skipped":      {[]model.Step{passed("fa"), skipped}, false},
		"one FAILED":            {[]model.Step{passed("fa"), ledgerRow(model.StepValidateService, model.StepFailed, "fb", `{"healthcheck":"passed"}`)}, false},
		"another function":      {[]model.Step{passed("fa"), passed("fc")}, false},
		"nothing in the ledger": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := x.validationComplete(tc.rows); got != tc.want {
				t.Fatalf("validationComplete = %v, want %v", got, tc.want)
			}
		})
	}
}
