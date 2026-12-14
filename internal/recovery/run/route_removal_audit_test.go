package run

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	httpapisteps "github.com/Drafteame/draft-deploy/internal/recovery/steps/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// The OP records who removed routes and why only when --allow-route-removal is set AND the reimport has routes to
// remove, and only once.
func TestRouteRemovalAudit(t *testing.T) {
	desired := func(allow bool, routes ...string) *httpapisteps.ReconcileInput {
		return &httpapisteps.ReconcileInput{Desired: httpapi.Desired{AllowRouteRemoval: allow, RoutesToRemove: routes}}
	}
	for name, tc := range map[string]struct {
		in   Input
		op   model.Op
		want int
	}{
		"flag and routes":       {Input{HTTPAPI: desired(true, "GET /old"), RouteRemovalReason: "drop /old", RouteRemovalActor: telemetry.ActorHash("octocat")}, model.Op{}, 2},
		"flag, nothing to drop": {Input{HTTPAPI: desired(true), RouteRemovalReason: "drop /old"}, model.Op{}, 0},
		"routes, no flag":       {Input{HTTPAPI: desired(false, "GET /old")}, model.Op{}, 0},
		"no HTTP API":           {Input{RouteRemovalReason: "x"}, model.Op{}, 0},
		"already recorded":      {Input{HTTPAPI: desired(true, "GET /old"), RouteRemovalReason: "drop /old"}, model.Op{RouteRemovalReason: "drop /old"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			x := &executor{r: &runner{in: tc.in}, s: &Session{Op: tc.op}}
			if got := x.routeRemovalAudit(); len(got) != tc.want {
				t.Fatalf("changes = %d, want %d", len(got), tc.want)
			}
		})
	}
}

func TestResumeRestoresTheRouteRemovalAuthorization(t *testing.T) {
	in := Input{HTTPAPI: &httpapisteps.ReconcileInput{Desired: httpapi.Desired{Adopted: true}}}
	got := withRecordedRouteRemoval(in, model.Op{RouteRemovalReason: "drop /old"})
	if !got.HTTPAPI.Desired.AllowRouteRemoval || got.RouteRemovalReason != "drop /old" {
		t.Fatalf("authorization not restored: %+v", got.HTTPAPI.Desired)
	}
	if in.HTTPAPI.Desired.AllowRouteRemoval {
		t.Fatal("the caller's input was modified")
	}
	if got := withRecordedRouteRemoval(in, model.Op{}); got.HTTPAPI.Desired.AllowRouteRemoval {
		t.Fatal("an OP without the audit must not authorize")
	}
}
