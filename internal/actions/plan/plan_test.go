package plan

import (
	"errors"
	"testing"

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
