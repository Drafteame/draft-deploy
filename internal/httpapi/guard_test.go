package httpapi

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func routes(keys ...string) []Route {
	var out []Route
	for _, key := range keys {
		out = append(out, Route{Key: key, FunctionName: "handler", FunctionARN: "arn:aws:lambda:us-east-2:123:function:handler:live"})
	}
	return out
}

func live(auth map[string]string, keys ...string) []ObservedRoute {
	var out []ObservedRoute
	for _, key := range keys {
		out = append(out, ObservedRoute{RouteKey: key, Target: "integrations/i", AuthorizationType: auth[key]})
	}
	return out
}

func TestCheckReimportSafe(t *testing.T) {
	adopted := func(keys ...string) Desired { return Desired{APIID: "api-1", Adopted: true, Routes: routes(keys...)} }
	tests := []struct {
		name        string
		desired     Desired
		observed    Observed
		authorizers []ObservedAuthorizer
		want        []string // substrings of the error; nil means proceed
	}{
		{name: "no authorizers and equal routes proceeds", desired: adopted("GET /a", "POST /b"), observed: Observed{APIID: "api-1", Routes: live(nil, "GET /a", "POST /b")}},
		{name: "route authorization NONE or empty proceeds", desired: adopted("GET /a"), observed: Observed{APIID: "api-1", Routes: live(map[string]string{"GET /a": "NONE"}, "GET /a")}},
		{name: "new routes in the PKL proceed", desired: adopted("GET /a", "GET /new"), observed: Observed{APIID: "api-1", Routes: live(nil, "GET /a")}},
		{name: "authorizer present", desired: adopted("GET /a"), observed: Observed{APIID: "api-1", Routes: live(nil, "GET /a")}, authorizers: []ObservedAuthorizer{{ID: "z1", Name: "jwt", Type: "JWT"}}, want: []string{"authorizers: jwt (JWT)"}},
		{name: "route with AWS_IAM", desired: adopted("GET /a"), observed: Observed{APIID: "api-1", Routes: live(map[string]string{"GET /a": "AWS_IAM"}, "GET /a")}, want: []string{"routes with authorization: GET /a (AWS_IAM)"}},
		{name: "route guarded by an authorizer id", desired: adopted("GET /a"), observed: Observed{APIID: "api-1", Routes: []ObservedRoute{{RouteKey: "GET /a", AuthorizerID: "z1"}}}, want: []string{"GET /a (NONE)"}},
		{name: "undeclared live route", desired: adopted("GET /a"), observed: Observed{APIID: "api-1", Routes: live(nil, "GET /a", "GET /old")}, want: []string{"live routes not declared in service.pkl: GET /old"}},
		{
			name: "every offender is listed once", desired: adopted("GET /a"),
			observed:    Observed{APIID: "api-1", Routes: live(map[string]string{"GET /a": "JWT"}, "GET /a", "GET /x", "GET /y")},
			authorizers: []ObservedAuthorizer{{Name: "one", Type: "JWT"}, {ID: "z2", Type: "REQUEST"}},
			want:        []string{"authorizers: one (JWT), z2 (REQUEST)", "routes with authorization: GET /a (JWT)", "live routes not declared in service.pkl: GET /x, GET /y"},
		},
		{name: "an API draft-deploy owns is not guarded", desired: Desired{APIID: "api-1", Routes: routes("GET /a")}, observed: Observed{APIID: "api-1", Routes: live(map[string]string{"GET /old": "JWT"}, "GET /a", "GET /old")}, authorizers: []ObservedAuthorizer{{Name: "jwt", Type: "JWT"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckReimportSafe(tt.observed, tt.authorizers, tt.desired)
			if tt.want == nil {
				if err != nil {
					t.Fatalf("err = %v, want proceed", err)
				}
				return
			}
			var blocked *ReimportBlockedError
			if !errors.As(err, &blocked) {
				t.Fatalf("err = %v, want ReimportBlockedError", err)
			}
			if !strings.HasPrefix(err.Error(), "refusing to reimport HTTP API api-1: ") {
				t.Fatalf("message = %q", err)
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("message = %q, want it to contain %q", err, want)
				}
			}
		})
	}
}

type guardFake struct {
	reconcileFake
	routes      []ObservedRoute
	authorizers []ObservedAuthorizer
	authErr     error
	pages       int
}

func (f *guardFake) ListRoutes(context.Context, string, string) (RoutePage, error) {
	f.order = append(f.order, "list-routes")
	return RoutePage{Items: f.routes}, nil
}

func (f *guardFake) ListAuthorizers(_ context.Context, _, token string) (AuthorizerPage, error) {
	f.order = append(f.order, "list-authorizers")
	if f.authErr != nil {
		return AuthorizerPage{}, f.authErr
	}
	if f.pages > 1 {
		// one authorizer per page
		i := 0
		if token != "" {
			i = 1
		}
		next := ""
		if i == 0 {
			next = "p2"
		}
		return AuthorizerPage{Items: f.authorizers[i : i+1], Next: next}, nil
	}
	return AuthorizerPage{Items: f.authorizers}, nil
}

func (f *guardFake) GetIntegration(context.Context, string, string) (ObservedIntegration, error) {
	return ObservedIntegration{ID: "i"}, nil
}

func newGuardFake(routes []ObservedRoute, authorizers ...ObservedAuthorizer) *guardFake {
	return &guardFake{reconcileFake: reconcileFake{stage: Observed{APIID: "api-1", Name: "svc", Stage: "$default", ActiveDeployment: "dep-old"}}, routes: routes, authorizers: authorizers}
}

func adoptedDesired(keys ...string) Desired {
	return Desired{APIID: "api-1", Name: "svc", Adopted: true, Routes: routes(keys...), OpenAPI: []byte(`{}`), Hash: "h"}
}

func TestCheckReimportFailsClosed(t *testing.T) {
	desired := adoptedDesired("GET /a")
	observed := Observed{APIID: "api-1", Routes: live(nil, "GET /a")}
	t.Run("read error", func(t *testing.T) {
		fake := newGuardFake(nil)
		fake.authErr = errors.New("AccessDenied")
		err := CheckReimport(context.Background(), fake, observed, desired)
		if err == nil || !strings.Contains(err.Error(), "reading authorizers of HTTP API api-1") || !strings.Contains(err.Error(), "AccessDenied") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("client without authorizer reader", func(t *testing.T) {
		err := CheckReimport(context.Background(), &reconcileFake{}, observed, desired)
		if err == nil || !strings.Contains(err.Error(), "authorizer reader is unavailable") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("authorizers on a second page are read", func(t *testing.T) {
		fake := newGuardFake(nil, ObservedAuthorizer{Name: "a", Type: "JWT"}, ObservedAuthorizer{Name: "b", Type: "REQUEST"})
		fake.pages = 2
		err := CheckReimport(context.Background(), fake, observed, desired)
		if err == nil || !strings.Contains(err.Error(), "a (JWT), b (REQUEST)") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("not adopted reads nothing", func(t *testing.T) {
		fake := newGuardFake(nil)
		if err := CheckReimport(context.Background(), fake, observed, Desired{APIID: "api-1"}); err != nil || len(fake.order) != 0 {
			t.Fatalf("err = %v order = %v", err, fake.order)
		}
	})
}

func TestReconcileRefusesBeforeAnyWrite(t *testing.T) {
	fake := newGuardFake(live(map[string]string{"GET /a": "AWS_IAM"}, "GET /a", "GET /old"), ObservedAuthorizer{Name: "jwt", Type: "JWT"})
	_, err := Reconcile(context.Background(), fake, fake, adoptedDesired("GET /a"), "rev-1", func(context.Context, Desired) error {
		fake.order = append(fake.order, "complete-lambdas")
		return nil
	})
	var blocked *ReimportBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("err = %v, want ReimportBlockedError", err)
	}
	for _, step := range fake.order {
		switch step {
		case "complete-lambdas", "disable-autodeploy", "add-permission", "reimport", "create-deployment", "promote":
			t.Fatalf("a write ran before the guard refused: %v", fake.order)
		}
	}
}

func TestReconcileProceedsWhenTheAdoptedAPIHasNothingToLose(t *testing.T) {
	fake := newGuardFake(live(nil, "GET /a"))
	result, err := Reconcile(context.Background(), fake, fake, adoptedDesired("GET /a", "GET /new"), "rev-1", func(context.Context, Desired) error { return nil })
	if err != nil || !result.StagePromoted || !result.DefinitionReimported {
		t.Fatalf("result = %+v err = %v", result, err)
	}
}

func TestPreflightRefusesAnAdoptedAPIBeforeFunctionsDeploy(t *testing.T) {
	fake := newGuardFake(live(nil, "GET /old"))
	_, err := Preflight(context.Background(), fake, adoptedDesired("GET /a"))
	var blocked *ReimportBlockedError
	if !errors.As(err, &blocked) || !reflect.DeepEqual(blocked.UndeclaredRoutes, []string{"GET /old"}) {
		t.Fatalf("err = %v, want the undeclared route listed", err)
	}
}

// Plan calls CheckReimport after Observe; deploy calls it from Preflight and
// Reconcile. The three must return the same message for the same API.
func TestPlanAndDeployRefuseWithTheSameMessage(t *testing.T) {
	build := func() *guardFake {
		return newGuardFake(live(map[string]string{"GET /a": "JWT"}, "GET /a", "GET /old"), ObservedAuthorizer{Name: "jwt", Type: "JWT"})
	}
	desired := adoptedDesired("GET /a")
	planFake := build()
	observed, err := Observe(context.Background(), planFake, desired)
	if err != nil {
		t.Fatal(err)
	}
	planErr := CheckReimport(context.Background(), planFake, observed, desired)
	_, preflightErr := Preflight(context.Background(), build(), desired)
	_, reconcileErr := Reconcile(context.Background(), build(), build(), desired, "rev", nil)
	if planErr == nil || preflightErr == nil || reconcileErr == nil {
		t.Fatalf("plan=%v preflight=%v reconcile=%v", planErr, preflightErr, reconcileErr)
	}
	if planErr.Error() != preflightErr.Error() || planErr.Error() != reconcileErr.Error() {
		t.Fatalf("messages differ:\nplan: %v\npreflight: %v\nreconcile: %v", planErr, preflightErr, reconcileErr)
	}
}

func TestRouteDiff(t *testing.T) {
	unchanged, created, lost := RouteDiff(Desired{Routes: routes("GET /a", "GET /new")}, Observed{Routes: live(nil, "GET /a", "GET /old")})
	if !reflect.DeepEqual(unchanged, []string{"GET /a"}) || !reflect.DeepEqual(created, []string{"GET /new"}) || !reflect.DeepEqual(lost, []string{"GET /old"}) {
		t.Fatalf("unchanged=%v created=%v lost=%v", unchanged, created, lost)
	}
}

func withRouteRemoval(d Desired) Desired {
	d.AllowRouteRemoval = true
	return d
}

// --allow-route-removal lets the undeclared live routes go, and only them.
func TestAllowRouteRemovalPassesUndeclaredRoutesOnly(t *testing.T) {
	desired := withRouteRemoval(adoptedDesired("GET /a"))
	t.Run("undeclared routes are listed and pass", func(t *testing.T) {
		fake := newGuardFake(live(nil, "GET /a", "GET /old", "GET /older"))
		got, err := Preflight(context.Background(), fake, desired)
		if err != nil {
			t.Fatalf("err = %v, want proceed", err)
		}
		if want := []string{"GET /old", "GET /older"}; !reflect.DeepEqual(got.RoutesToRemove, want) {
			t.Fatalf("RoutesToRemove = %v, want %v", got.RoutesToRemove, want)
		}
	})
	t.Run("an authorizer still blocks", func(t *testing.T) {
		fake := newGuardFake(live(nil, "GET /a", "GET /old"), ObservedAuthorizer{Name: "jwt", Type: "JWT"})
		_, err := Preflight(context.Background(), fake, desired)
		var blocked *ReimportBlockedError
		if !errors.As(err, &blocked) || !reflect.DeepEqual(blocked.Authorizers, []string{"jwt (JWT)"}) || len(blocked.UndeclaredRoutes) != 0 {
			t.Fatalf("err = %v, want only the authorizer", err)
		}
	})
	t.Run("a route with authorization still blocks, even the one being removed", func(t *testing.T) {
		fake := newGuardFake(live(map[string]string{"GET /old": "AWS_IAM", "GET /a": "JWT"}, "GET /a", "GET /old"))
		_, err := Preflight(context.Background(), fake, desired)
		var blocked *ReimportBlockedError
		if !errors.As(err, &blocked) || !reflect.DeepEqual(blocked.AuthorizedRoutes, []string{"GET /a (JWT)", "GET /old (AWS_IAM)"}) || len(blocked.UndeclaredRoutes) != 0 {
			t.Fatalf("err = %v, want the authorized routes only", err)
		}
	})
	t.Run("without the flag the undeclared route blocks", func(t *testing.T) {
		fake := newGuardFake(live(nil, "GET /a", "GET /old"))
		_, err := Preflight(context.Background(), fake, adoptedDesired("GET /a"))
		var blocked *ReimportBlockedError
		if !errors.As(err, &blocked) || !reflect.DeepEqual(blocked.UndeclaredRoutes, []string{"GET /old"}) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an API draft-deploy owns ignores the flag", func(t *testing.T) {
		d := Desired{APIID: "api-1", Name: "svc", AllowRouteRemoval: true, Routes: routes("GET /a")}
		if got := RoutesToRemove(Observed{Routes: live(nil, "GET /a", "GET /old")}, d); got != nil {
			t.Fatalf("RoutesToRemove = %v, want none for an owned API", got)
		}
	})
}

func TestReconcileWithRouteRemovalReimportsAndLogsTheRoutes(t *testing.T) {
	fake := newGuardFake(live(nil, "GET /a", "GET /old"))
	var logs []string
	result, err := reconcile(context.Background(), fake, fake, withRouteRemoval(adoptedDesired("GET /a")), "rev-1", func(context.Context, Desired) error { return nil },
		func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) })
	if err != nil || !result.DefinitionReimported {
		t.Fatalf("result = %+v err = %v", result, err)
	}
	if !strings.Contains(strings.Join(logs, "\n"), "removes 1 live route(s) the PKL does not declare: GET /old") {
		t.Fatalf("logs = %q, want the removed route listed", logs)
	}
}

func TestReconcileWithRouteRemovalStillRefusesAnAuthorizerBeforeAnyWrite(t *testing.T) {
	fake := newGuardFake(live(nil, "GET /a", "GET /old"), ObservedAuthorizer{Name: "jwt", Type: "JWT"})
	_, err := Reconcile(context.Background(), fake, fake, withRouteRemoval(adoptedDesired("GET /a")), "rev-1", func(context.Context, Desired) error {
		fake.order = append(fake.order, "complete-lambdas")
		return nil
	})
	var blocked *ReimportBlockedError
	if !errors.As(err, &blocked) {
		t.Fatalf("err = %v, want ReimportBlockedError", err)
	}
	for _, step := range fake.order {
		switch step {
		case "complete-lambdas", "disable-autodeploy", "add-permission", "reimport", "create-deployment", "promote":
			t.Fatalf("a write ran before the guard refused: %v", fake.order)
		}
	}
}
