package plan

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
)

func TestPlannedHTTPObservationShowsMissingOwnedStage(t *testing.T) {
	desired := httpapi.Desired{APIID: "api-1", Name: "orders-dev-http", Owned: true}
	changes, handled := plannedHTTPObservation(&desired, errors.Join(httpapi.ErrStageNotFound, errors.New("missing")))
	if !handled || len(changes) != 1 || changes[0].Action != coreplan.Create || changes[0].Resource.Type != "HTTP stage" {
		t.Fatalf("changes=%v handled=%t", changes, handled)
	}
}

func TestPlannedHTTPObservationUsesStageErrorAPIID(t *testing.T) {
	err := &httpapi.StageNotFoundError{APIID: "api-42", Stage: string(httpapi.DefaultStage)}
	desired := httpapi.Desired{Owned: true, Mapping: &httpapi.MappingSpec{}}
	changes, handled := plannedHTTPObservation(&desired, err)
	if !handled || desired.APIID != "api-42" || desired.Mapping.APIID != "api-42" || len(changes) != 1 || changes[0].Resource.Name != "api-42/"+string(httpapi.DefaultStage) {
		t.Fatalf("desired=%+v changes=%v handled=%t", desired, changes, handled)
	}
}

// --check-rollout prints one `<file>:<stage>: <message>` line per problem of every stage, and counts them.
func TestCheckRolloutPrintsEveryProblemOfEveryStage(t *testing.T) {
	sec := func(v int) *int { return &v }
	load := func(stage string) (*config.RolloutSettings, error) {
		if stage == "prod" {
			return &config.RolloutSettings{StepSeconds: sec(10)}, nil
		}
		return &config.RolloutSettings{Strategy: "gradual", StepSeconds: sec(120), PingSpacingSeconds: sec(2)}, nil
	}
	var out strings.Builder
	n := checkRollout("services/orders/service.pkl", []string{"dev", "prod"}, load, &out)
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if n != len(lines) || n != 4 {
		t.Fatalf("n=%d, output:\n%s", n, out.String())
	}
	for i, prefix := range []string{"services/orders/service.pkl:dev: ", "services/orders/service.pkl:dev: ", "services/orders/service.pkl:prod: ", "services/orders/service.pkl:prod: "} {
		if !strings.HasPrefix(lines[i], prefix) {
			t.Errorf("line %d = %q, want prefix %q", i, lines[i], prefix)
		}
	}
	out.Reset()
	if n := checkRollout("s.pkl", []string{"dev"}, func(string) (*config.RolloutSettings, error) { return nil, nil }, &out); n != 0 || out.Len() != 0 {
		t.Fatalf("a valid block: n=%d %q", n, out.String())
	}
	if n := checkRollout("s.pkl", []string{"dev"}, func(string) (*config.RolloutSettings, error) {
		return nil, errors.New("pkl eval failed:\n  line 3")
	}, &out); n != 1 || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("a pkl error is one line: n=%d %q", n, out.String())
	}
}

func TestMappingConflictEndsThePlanWithExit1(t *testing.T) {
	conflict := coreplan.Result{Warnings: []coreplan.Warning{{Code: coreplan.MappingConflictCode, Message: `mapping key "orders" on api-origin.dev.example already points to API api-2 (legacy) stage $default; it will not be overwritten`}}}
	err := mappingConflict(conflict)
	var exit ExitError
	if !errors.As(err, &exit) || exit.Code != 1 || !strings.Contains(err.Error(), "api-2 (legacy)") {
		t.Fatalf("err = %v, want exit 1 naming the owner", err)
	}
	other := coreplan.Result{Warnings: []coreplan.Warning{{Code: "cors-unverified", Message: "x"}}}
	if err := mappingConflict(other); err != nil {
		t.Fatalf("another warning ended the plan: %v", err)
	}
}
