package deploy

import (
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
)

func TestRouteRemovalWarningNamesTheDeployThatDeclaredTheRoute(t *testing.T) {
	res := &httpapi.Resolution{
		Removable: []string{"GET /old"},
		Declared: map[string]httpapi.Declaration{"GET /old": {
			Routes: []string{"GET /old"}, Origin: httpapi.Origin{Branch: "rd/x", Trigger: "manual"}, Revision: "abc", Epoch: 3,
		}},
	}
	d := httpapi.Desired{Adopted: true, RoutesToRemove: []string{"GET /old"}, Resolved: res}
	got := routeRemovalWarning(d, run.Input{})
	for _, want := range []string{"GET /old", `branch="rd/x"`, `revision="abc"`, "automatic, no flag"} {
		if !strings.Contains(got, want) {
			t.Fatalf("warning %q lacks %q", got, want)
		}
	}
}

func TestRouteRemovalWarningFlaggedNamesTheReason(t *testing.T) {
	d := httpapi.Desired{Adopted: true, AllowRouteRemoval: true, RoutesToRemove: []string{"GET /old"}}
	got := routeRemovalWarning(d, run.Input{RouteRemovalReason: "retire the probe"})
	if !strings.Contains(got, `reason="retire the probe"`) || !strings.Contains(got, "GET /old") {
		t.Fatalf("flagged warning %q lacks the reason or the route", got)
	}
}
