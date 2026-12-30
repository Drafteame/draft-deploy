package deploy

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/httpapi"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// guardAPI is a read-only HTTP API client: any write counts.
type guardAPI struct {
	routes      []httpapi.ObservedRoute
	authorizers []httpapi.ObservedAuthorizer
	writes      int
}

func (g *guardAPI) ListAPIs(context.Context, string) (httpapi.APIPage, error) {
	return httpapi.APIPage{Items: []httpapi.API{{ID: "api-1", Name: "dev-svc"}}}, nil
}
func (g *guardAPI) GetStage(context.Context, string, string) (httpapi.Observed, error) {
	return httpapi.Observed{APIID: "api-1", Stage: "$default", ActiveDeployment: "dep"}, nil
}
func (g *guardAPI) ListRoutes(context.Context, string, string) (httpapi.RoutePage, error) {
	return httpapi.RoutePage{Items: g.routes}, nil
}
func (g *guardAPI) ListAuthorizers(context.Context, string, string) (httpapi.AuthorizerPage, error) {
	return httpapi.AuthorizerPage{Items: g.authorizers}, nil
}
func (g *guardAPI) GetIntegration(context.Context, string, string) (httpapi.ObservedIntegration, error) {
	return httpapi.ObservedIntegration{ID: "i"}, nil
}
func (g *guardAPI) UpdateStageAutoDeploy(context.Context, string, string, bool, string) error {
	g.writes++
	return nil
}
func (g *guardAPI) ReimportAPI(context.Context, string, []byte) ([]string, error) {
	g.writes++
	return nil, nil
}
func (g *guardAPI) CreateDeployment(context.Context, string, string) (string, error) {
	g.writes++
	return "", nil
}
func (g *guardAPI) PromoteStage(context.Context, string, string, string) error {
	g.writes++
	return nil
}

func liveRoutes(keys ...string) []httpapi.ObservedRoute {
	var out []httpapi.ObservedRoute
	for _, k := range keys {
		out = append(out, httpapi.ObservedRoute{RouteKey: k, Target: "integrations/i"})
	}
	return out
}

type guardRun struct {
	err                          error
	factories, packages, deploys int
	api                          *guardAPI
	deployedInput                runpkg.Input
}

// execGuard runs Recovery.exec of an adopted HTTP API whose live API is api, up to the first
// step that writes: the client factory, the package and run.Deploy count as "wrote".
func execGuard(t *testing.T, api *guardAPI, opts Options, resume bool) guardRun {
	t.Helper()
	return execGuardOwned(t, api, opts, resume, httpapi.NewOwnership(httpapi.Origin{}, nil, true))
}

// execGuardOwned is execGuard with the ledger's record of which deploy declared each route.
func execGuardOwned(t *testing.T, api *guardAPI, opts Options, resume bool, own *httpapi.Ownership) guardRun {
	t.Helper()
	var c seamCounting
	out := guardRun{api: api}
	r := &Recovery{
		Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket"}, Getenv: adoptEnv(nil), NewFactory: c.newFactory,
		HTTPClient: func(awssdk.Config, string) httpapi.APIGatewayV2 { return api },
		Package: func(context.Context, Options, PackageRequest) (string, error) {
			out.packages++
			return "h", errors.New("stop at the package")
		},
		Deploy: func(_ context.Context, _ runpkg.Deps, in runpkg.Input) (runpkg.Report, error) {
			out.deploys++
			out.deployedInput = in
			return runpkg.Report{}, nil
		},
		DeferSplitAlias: resume,
		// No ledger in these tests: an empty, complete record (nothing declared, so nothing is removed automatically).
		RouteOwnership: func(context.Context, recovery.Config, recoveryRun) (*httpapi.Ownership, error) {
			return own, nil
		},
	}
	svc := &config.ServiceConfig{Name: "svc", Stage: "dev", Region: "us-east-1", HTTPAPI: &config.HTTPAPIConfig{}}
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	desired := httpapi.Desired{APIID: "api-1", Name: "dev-svc", Adopted: true, Routes: []httpapi.Route{{Key: "GET /a", FunctionName: "handler"}}, OpenAPI: []byte(`{}`)}
	desired, reason, err := applyRouteRemoval(opts, desired)
	if err != nil {
		out.err = err
		return out
	}
	_ = reason
	rr := recoveryRun{opts: opts, cfg: awssdk.Config{Region: "us-east-1"}, accountID: "123456789012", svcCfg: svc, policy: &deployer.RolloutConfig{}, httpAPI: desired, serviceDir: dir}
	out.err = r.exec(t.Context(), recovery.Config{StateTable: "state", PackageBucket: "bucket"}, rr)
	out.factories = c.factories
	return out
}

func TestRecoverableDeployRefusesAnUnsafeAdoptedAPIBeforeAnyWrite(t *testing.T) {
	for name, api := range map[string]*guardAPI{
		"undeclared route": {routes: liveRoutes("GET /a", "GET /old")},
		"authorizer":       {routes: liveRoutes("GET /a"), authorizers: []httpapi.ObservedAuthorizer{{Name: "jwt", Type: "JWT"}}},
	} {
		t.Run(name, func(t *testing.T) {
			got := execGuard(t, api, Options{}, false)
			var blocked *httpapi.ReimportBlockedError
			if !errors.As(got.err, &blocked) {
				t.Fatalf("err = %v, want ReimportBlockedError", got.err)
			}
			if got.factories != 0 || got.packages != 0 || got.deploys != 0 || api.writes != 0 {
				t.Fatalf("something was written before the refusal: factories=%d packages=%d deploys=%d api writes=%d", got.factories, got.packages, got.deploys, api.writes)
			}
		})
	}
}

func TestRecoverableDeployWithRouteRemovalPassesRoutesButNotAuthorizers(t *testing.T) {
	opts := Options{AllowRouteRemoval: true, AdoptReason: "drop /old, replaced by /a"}
	got := execGuard(t, &guardAPI{routes: liveRoutes("GET /a", "GET /old")}, opts, false)
	if got.err == nil || !strings.Contains(got.err.Error(), "stop at the package") || got.packages != 1 {
		t.Fatalf("err = %v packages = %d: the guard should have let the deploy reach the package", got.err, got.packages)
	}
	if got.api.writes != 0 {
		t.Fatalf("the preflight wrote %d times", got.api.writes)
	}

	blocked := execGuard(t, &guardAPI{routes: liveRoutes("GET /a", "GET /old"), authorizers: []httpapi.ObservedAuthorizer{{Name: "jwt", Type: "JWT"}}}, opts, false)
	var e *httpapi.ReimportBlockedError
	if !errors.As(blocked.err, &e) || len(e.Authorizers) != 1 || len(e.UndeclaredRoutes) != 0 || blocked.packages != 0 || blocked.factories != 0 {
		t.Fatalf("err = %v packages=%d factories=%d, want the authorizer to block before any write", blocked.err, blocked.packages, blocked.factories)
	}
}

func TestInputCarriesTheRouteRemovalAudit(t *testing.T) {
	r := &Recovery{Getenv: adoptEnv(nil)}
	rr := recoveryRun{opts: Options{AllowRouteRemoval: true, AdoptReason: "  drop /old  "}, svcCfg: &config.ServiceConfig{Name: "svc", Stage: "dev"}, policy: &deployer.RolloutConfig{}}
	in, err := r.input(t.Context(), rr, store.Owner{Name: "1/1/x", RunID: "1/1"}, 1, "req")
	if err != nil || in.RouteRemovalReason != "drop /old" || !strings.HasPrefix(in.RouteRemovalActor.String(), "sha256:") || strings.Contains(in.RouteRemovalActor.String(), "octocat") {
		t.Fatalf("reason=%q actor=%q err=%v", in.RouteRemovalReason, in.RouteRemovalActor, err)
	}
}

func TestRouteRemovalFlagValidation(t *testing.T) {
	adopted := httpapi.Desired{Adopted: true}
	for name, tc := range map[string]struct {
		opts    Options
		desired httpapi.Desired
		want    string
	}{
		"no reason":        {Options{AllowRouteRemoval: true}, adopted, "needs --reason"},
		"multi line":       {Options{AllowRouteRemoval: true, AdoptReason: "a\nb"}, adopted, "single line"},
		"with adopt-drift": {Options{AllowRouteRemoval: true, AdoptDrift: true, AdoptReason: "x"}, adopted, "cannot be combined"},
		"with iam removal": {Options{AllowRouteRemoval: true, AllowIAMRemoval: true, AdoptReason: "x"}, adopted, "cannot be combined"},
		"api owned by us":  {Options{AllowRouteRemoval: true, AdoptReason: "x"}, httpapi.Desired{}, "referenced by apiId"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := applyRouteRemoval(tc.opts, tc.desired)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	got, reason, err := applyRouteRemoval(Options{AllowRouteRemoval: true, AdoptReason: " why "}, adopted)
	if err != nil || !got.AllowRouteRemoval || reason != "why" {
		t.Fatalf("got %+v %q %v", got, reason, err)
	}
	if got, _, err := applyRouteRemoval(Options{}, adopted); err != nil || got.AllowRouteRemoval {
		t.Fatalf("no flag: %+v %v", got, err)
	}
}

// A resume does not run the pre-write guard (its operation may already have moved aliases); the guard of the
// RECONCILE_HTTP_API step still applies with the authorization of the OP.
func TestResumeSkipsThePreWriteGuard(t *testing.T) {
	got := execGuard(t, &guardAPI{routes: liveRoutes("GET /a", "GET /old")}, Options{}, true)
	if got.packages != 1 {
		t.Fatalf("err = %v packages = %d, want the resume to reach the package", got.err, got.packages)
	}
}

// A route main declared and the PKL no longer does is removed by a main deploy without the flag: the guard lets the
// deploy reach the package.
func TestRecoverableMainDeployRemovesARouteTheLedgerProvesDeclared(t *testing.T) {
	mainDeclared := httpapi.Declaration{Routes: []string{"GET /old"}, Origin: httpapi.Origin{Branch: "main", Trigger: "merge"}, Epoch: 1}
	own := httpapi.NewOwnership(httpapi.Origin{Branch: "main", Trigger: "merge"}, []httpapi.Declaration{mainDeclared}, true)
	got := execGuardOwned(t, &guardAPI{routes: liveRoutes("GET /a", "GET /old")}, Options{}, false, own)
	if got.err == nil || !strings.Contains(got.err.Error(), "stop at the package") || got.packages != 1 {
		t.Fatalf("err = %v packages = %d: the owned route should not block", got.err, got.packages)
	}
}

// A branch deploy does not remove a route main declared: the guard still refuses it, before any write.
func TestRecoverableBranchDeployDoesNotRemoveMainRoutes(t *testing.T) {
	mainDeclared := httpapi.Declaration{Routes: []string{"GET /old"}, Origin: httpapi.Origin{Branch: "main", Trigger: "merge"}, Epoch: 1}
	own := httpapi.NewOwnership(httpapi.Origin{Branch: "feat/y", Trigger: "manual"}, []httpapi.Declaration{mainDeclared}, true)
	api := &guardAPI{routes: liveRoutes("GET /a", "GET /old")}
	got := execGuardOwned(t, api, Options{}, false, own)
	var blocked *httpapi.ReimportBlockedError
	if !errors.As(got.err, &blocked) || len(blocked.UndeclaredRoutes) != 1 || blocked.UndeclaredRoutes[0] != "GET /old" {
		t.Fatalf("err = %v, want GET /old blocked", got.err)
	}
	if got.factories != 0 || got.packages != 0 || got.deploys != 0 || api.writes != 0 {
		t.Fatalf("something was written before the refusal")
	}
}
