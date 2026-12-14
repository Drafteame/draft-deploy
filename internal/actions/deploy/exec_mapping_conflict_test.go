package deploy

// A mapping key that another API holds refuses the deploy before anything is written, in the default deploy and in the
// recoverable one. The tests run ExecWith over the in-process AWS endpoint of exec_seam_test.go and play API Gateway: the
// API reads answer, any other call to it, to IAM, to Lambda or to the recovery clients is a write that must not happen.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	runpkg "github.com/Drafteame/draft-deploy/internal/recovery/run"
)

// gatewayPlaying is an API Gateway where the key "orders" of the domain belongs to another API.
type gatewayPlaying struct {
	mu       sync.Mutex
	requests []string
}

func (g *gatewayPlaying) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.requests...)
}

func (g *gatewayPlaying) handle(req *http.Request) (*http.Response, error) {
	line := req.Method + " " + req.URL.Path
	g.mu.Lock()
	g.requests = append(g.requests, line)
	g.mu.Unlock()
	if req.Method != http.MethodGet {
		return nil, errors.New("API Gateway write reached the endpoint: " + line)
	}
	switch p := req.URL.Path; {
	case p == "/v2/apis":
		return seamResp(200, map[string]any{"items": []any{}}), nil // the owned API does not exist yet
	case p == "/v2/apis/api-other":
		return seamResp(200, map[string]any{"apiId": "api-other", "name": "dev-orders-legacy"}), nil
	case strings.HasSuffix(p, "/apimappings"):
		return seamResp(200, map[string]any{"items": []any{map[string]any{"apiMappingId": "m-1", "apiId": "api-other", "apiMappingKey": "orders", "stage": "$default"}}}), nil
	case strings.HasPrefix(p, "/v2/domainnames/"):
		return seamResp(200, map[string]any{"domainName": "api-origin.dev.draftea.com"}), nil
	}
	return nil, errors.New("API Gateway request the test does not play: " + line)
}

// orderedService is the service of runSeam with an HTTP API of its own (created by draft-deploy), mapped on a domain under
// the key "orders", and a role it manages: if the deploy got as far as writing, the role would be the first write.
func orderedService(d *Deps) {
	load := d.LoadServiceConfig
	d.LoadServiceConfig = func(ctx context.Context, dir, stage, account, region string) (*config.ServiceConfig, error) {
		svc, err := load(ctx, dir, stage, account, region)
		if svc == nil {
			return svc, err
		}
		svc.Role = ""
		svc.HTTPAPI = &config.HTTPAPIConfig{DomainName: "api-origin.dev.draftea.com", MappingKey: "orders", Stage: "$default"}
		svc.Resources = &config.ResourcesConfig{
			HTTPAPI: &config.ResourceSpec{ManagedBy: "draft-deploy", Name: "http"},
			Role:    &config.RoleConfig{Resource: config.ResourceSpec{ManagedBy: "draft-deploy", Name: "lambda"}, TrustServices: []string{"lambda.amazonaws.com"}},
		}
		fn := svc.Functions["handler"]
		fn.Events = []map[string]any{{"httpApi": map[string]any{"path": "/orders", "method": "GET"}}}
		svc.Functions["handler"] = fn
		return svc, err
	}
}

func requireNothingWritten(t *testing.T, run seamRun, gw *gatewayPlaying) {
	t.Helper()
	if len(gw.seen()) == 0 {
		t.Fatal("API Gateway was not read: the check would pass vacuously")
	}
	for _, host := range []string{"iam.", "dynamodb.", "s3.", "s3-"} {
		if n := run.e.seen(host); n != 0 {
			t.Errorf("%d request(s) to %s*: something was written before the conflict was reported", n, host)
		}
	}
	for _, op := range run.e.operations() {
		switch op {
		case "CreateFunction", "PublishVersion", "CreateAlias", "PutFunctionConcurrency", "TagResource":
			t.Errorf("Lambda was changed (%s) before the conflict was reported", op)
		}
	}
	for _, step := range run.order {
		if step == "BuildAppConfig" || step == "NewBuilder" {
			t.Errorf("%s ran before the conflict was reported", step)
		}
	}
	for _, line := range gw.seen() {
		if !strings.HasPrefix(line, "GET ") {
			t.Errorf("API Gateway was written: %s", line)
		}
	}
}

func wantConflict(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("the deploy of a service whose mapping key is taken must fail")
	}
	for _, part := range []string{`mapping key "orders"`, "api-origin.dev.draftea.com", "api-other (dev-orders-legacy)"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q lacks %q", err, part)
		}
	}
}

func TestTakenMappingKeyFailsTheDefaultDeployBeforeTheFirstWrite(t *testing.T) {
	gw := &gatewayPlaying{}
	run := runSeamWith(t, gw.handle, orderedService)
	wantConflict(t, run.err)
	requireNothingWritten(t, run, gw)
}

func TestTakenMappingKeyFailsTheRecoverableDeployBeforeTheFirstWrite(t *testing.T) {
	gw := &gatewayPlaying{}
	var c seamCounting
	prepared, deployed := false, false
	env := map[string]string{"GITHUB_RUN_ID": "4821", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_SHA": testGitSHA}
	run := runSeamWith(t, gw.handle, func(d *Deps) {
		orderedService(d)
		d.Recovery = &Recovery{
			Flags: recovery.Config{StateTable: "state", PackageBucket: "bucket", RequestID: "req-1"}, Getenv: func(k string) string { return env[k] }, NewFactory: c.newFactory,
			Package: func(context.Context, Options, PackageRequest) (string, error) {
				prepared = true
				return "h", nil
			},
			Deploy: func(context.Context, runpkg.Deps, runpkg.Input) (runpkg.Report, error) {
				deployed = true
				return runpkg.Report{}, nil
			},
		}
	})
	wantConflict(t, run.err)
	if prepared || deployed || c.total() != 0 {
		t.Errorf("the recoverable run went on: package prepared %v, deployed %v, recovery clients %d", prepared, deployed, c.total())
	}
	requireNothingWritten(t, run, gw)
}
