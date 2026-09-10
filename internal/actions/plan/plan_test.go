package plan

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
)

func TestPlannedHTTPObservationShowsMissingOwnedStage(t *testing.T) {
	changes, handled := plannedHTTPObservation(httpapi.Desired{APIID: "api-1", Name: "orders-dev-http", Owned: true}, errors.Join(httpapi.ErrStageNotFound, errors.New("missing")))
	if !handled || len(changes) != 1 || changes[0].Action != coreplan.Create || changes[0].Resource.Type != "HTTP stage" {
		t.Fatalf("changes=%v handled=%t", changes, handled)
	}
}
