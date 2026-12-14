package plan_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
	planaction "github.com/Drafteame/draft-deploy/internal/actions/plan"
	"github.com/Drafteame/draft-deploy/internal/config"
)

const (
	flowLiveRule = "players-v2-dev-TriggersyncteamplayersEventsRuleSche-YBgZwsOWJRE4"
	flowLiveARN  = "arn:aws:lambda:us-east-2:123456789012:function:players-v2-dev-triggersyncteamplayers:live"
)

// errReachedBuild stops the deploy right after the guard: BuildAppConfig is the first step that follows it.
var errReachedBuild = errors.New("reached the build step: the guard let the deploy through")

// flowEndpoint plays AWS for the real clients plan and deploy build. EventBridge holds one live Serverless
// schedule rule; Lambda reports every function as missing; anything else is a test failure, so a new
// call before the guard cannot slip in unnoticed. Writes are recorded: the guard must stop before any.
type flowEndpoint struct {
	mu       sync.Mutex
	rules    int
	writes   []string
	unknown  []string
	lambdaOp int
	deny     string // EventBridge operation answered with AccessDeniedException
}

func (e *flowEndpoint) config() awssdk.Config {
	return awssdk.Config{
		Region:      "us-east-2",
		Credentials: credentials.NewStaticCredentialsProvider("AKIAFAKE", "fake", ""),
		HTTPClient:  &http.Client{Transport: e},
		Retryer:     func() awssdk.Retryer { return awssdk.NopRetryer{} },
	}
}

func flowResp(status int, header http.Header, body any) *http.Response {
	b, _ := json.Marshal(body)
	if header == nil {
		header = http.Header{}
	}
	header.Set("Content-Type", "application/x-amz-json-1.1")
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Header: header, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1}
}

func (e *flowEndpoint) RoundTrip(r *http.Request) (*http.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	host := r.URL.Host
	switch {
	case strings.HasPrefix(host, "events."):
		op := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AWSEvents.")
		if op != "" && op == e.deny {
			h := http.Header{}
			h.Set("X-Amzn-Errortype", "AccessDeniedException")
			return flowResp(400, h, map[string]string{"message": "User is not authorized to perform: events:" + op}), nil
		}
		switch op {
		case "ListRules":
			e.rules++
			return flowResp(200, nil, map[string]any{"Rules": []map[string]any{{"Name": flowLiveRule, "ScheduleExpression": "rate(1 hour)", "State": "ENABLED"}}}), nil
		case "ListTargetsByRule":
			return flowResp(200, nil, map[string]any{"Targets": []map[string]any{{"Id": "t1", "Arn": flowLiveARN}}}), nil
		case "DescribeRule": // read by plan for a declared rule
			return flowResp(200, nil, map[string]any{"Name": flowLiveRule, "ScheduleExpression": "rate(1 hour)", "State": "ENABLED"}), nil
		case "DescribeEventBus", "ListEventBuses", "ListRuleNamesByTarget":
			return flowResp(200, nil, map[string]any{}), nil
		default: // PutRule, PutTargets, RemoveTargets, DeleteRule, ...
			e.noteWrite(op)
			return flowResp(200, nil, map[string]any{}), nil
		}
	case strings.HasPrefix(host, "lambda."):
		e.lambdaOp++
		if r.Method != http.MethodGet {
			e.noteWrite("lambda " + r.Method + " " + r.URL.Path)
		}
		h := http.Header{}
		h.Set("X-Amzn-Errortype", "ResourceNotFoundException")
		return flowResp(404, h, map[string]string{"Message": "Function not found"}), nil
	}
	e.unknown = append(e.unknown, r.Method+" "+host+r.URL.Path)
	return flowResp(500, nil, map[string]string{"message": "unexpected request"}), nil
}

func (e *flowEndpoint) noteWrite(op string) { e.writes = append(e.writes, op) }

func flowService(ruleName string) *config.ServiceConfig {
	schedule := map[string]any{"name": "1", "rate": "rate(1 hour)"}
	if ruleName != "" {
		schedule["ruleName"] = ruleName
	}
	zero := 10
	return &config.ServiceConfig{
		Stage: "dev", Region: "us-east-2", Name: "players-v2", Role: "arn:aws:iam::123456789012:role/players-v2-dev-role",
		Runtime: "provided.al2023", Architecture: "arm64", Timeout: 30, MemorySize: 256, LogRetention: 14, Alias: "live",
		Environment: map[string]string{"LOG_LEVEL": "info"}, Tags: map[string]string{"service": "players-v2", "stage": "dev"},
		Functions: map[string]config.FunctionConfig{
			"triggersyncteamplayers": {Concurrency: &zero, AllowUnsafeDeploy: true, Events: []map[string]any{{"schedule": schedule}}},
			"plain":                  {Concurrency: &zero, AllowUnsafeDeploy: true},
		},
	}
}

func flowDeps(e *flowEndpoint, svc *config.ServiceConfig) deployaction.Deps {
	deps := deployaction.DefaultDeps()
	deps.LoadAWSConfig = func(context.Context, string) (awssdk.Config, error) { return e.config(), nil }
	deps.GetAccountID = func(context.Context, awssdk.Config) (string, error) { return "123456789012", nil }
	deps.LoadServiceConfig = func(context.Context, string, string, string, string) (*config.ServiceConfig, error) { return svc, nil }
	deps.BuildAppConfig = func(context.Context, string, string, string) error { return errReachedBuild }
	return deps
}

func flowServiceDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, p := range []string{"service.pkl", filepath.Join("cmd", "plain", "main.go"), filepath.Join("cmd", "triggersyncteamplayers", "main.go")} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "package main\n\nfunc main() {}\n"
		if p == "service.pkl" {
			body = ""
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// The real plan flow (plan.ExecWith) and the real deploy flow (deploy.ExecWith) run over the same fake
// EventBridge and Lambda: a live Serverless schedule rule that no event declares with its ruleName stops both
// with the same message, before any write; declared with its ruleName, neither is stopped by the guard.
func TestScheduleGuardStopsPlanAndDeployTheSameWay(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	dir := flowServiceDir(t)
	runPlan := func(ruleName string) (*flowEndpoint, string, error) {
		e := &flowEndpoint{}
		var out bytes.Buffer
		err := planaction.ExecWith(context.Background(), planaction.Options{ServiceDir: dir, Stage: "dev"}, &out, flowDeps(e, flowService(ruleName)))
		return e, out.String(), err
	}
	runDeploy := func(ruleName string) (*flowEndpoint, error) {
		e := &flowEndpoint{}
		err := deployaction.ExecWith(context.Background(), deployaction.Options{ServiceDir: dir, Stage: "dev"}, flowDeps(e, flowService(ruleName)))
		return e, err
	}
	const header = "live schedule rules created by Serverless are not declared:"
	wantLine := fmt.Sprintf("rule %s sends events to players-v2-dev-triggersyncteamplayers: declare it with `ruleName = %q` in a schedule event of that function, or a second schedule would run next to it", flowLiveRule, flowLiveRule)

	t.Run("undeclared: both fail with the same message before any write", func(t *testing.T) {
		pe, planOut, planErr := runPlan("")
		if planErr == nil {
			t.Fatalf("plan must fail, output:\n%s", planOut)
		}
		for _, want := range []string{header, wantLine} {
			if !strings.Contains(planOut, want) && !strings.Contains(planErr.Error(), want) {
				t.Errorf("plan output lacks %q\n--- error: %v\n--- output:\n%s", want, planErr, planOut)
			}
		}
		de, deployErr := runDeploy("")
		if deployErr == nil || errors.Is(deployErr, errReachedBuild) {
			t.Fatalf("deploy must stop at the guard, got %v", deployErr)
		}
		want := header + "\n  - " + wantLine
		if deployErr.Error() != want {
			t.Errorf("deploy error:\n%s\nwant:\n%s", deployErr, want)
		}
		if !strings.Contains(planOut+planErr.Error(), want) {
			t.Errorf("plan does not carry the exact message deploy returns:\n%s\n--- plan:\n%s", want, planOut)
		}
		for name, e := range map[string]*flowEndpoint{"plan": pe, "deploy": de} {
			if len(e.writes) != 0 || len(e.unknown) != 0 {
				t.Errorf("%s: writes=%v unexpected requests=%v", name, e.writes, e.unknown)
			}
			if e.rules == 0 {
				t.Errorf("%s never listed the rules: the guard did not run", name)
			}
		}
	})

	t.Run("declared with ruleName: neither is stopped by the guard", func(t *testing.T) {
		pe, planOut, planErr := runPlan(flowLiveRule)
		if strings.Contains(planOut+fmt.Sprint(planErr), header) {
			t.Errorf("plan reports the guard although the rule is declared:\n%s\n%v", planOut, planErr)
		}
		de, deployErr := runDeploy(flowLiveRule)
		if !errors.Is(deployErr, errReachedBuild) {
			t.Fatalf("deploy must pass the guard and reach the build step, got %v", deployErr)
		}
		for name, e := range map[string]*flowEndpoint{"plan": pe, "deploy": de} {
			if len(e.writes) != 0 || len(e.unknown) != 0 {
				t.Errorf("%s: writes=%v unexpected requests=%v", name, e.writes, e.unknown)
			}
			if e.rules == 0 {
				t.Errorf("%s never listed the rules: the guard did not run", name)
			}
		}
	})
}

// A denied ListRules or ListTargetsByRule stops plan and deploy before any write, and the message names
// the missing action and the policy that has to allow it.
func TestScheduleGuardFailsClosedWhenEventBridgeReadsAreDenied(t *testing.T) {
	t.Setenv("AWS_PROFILE", "")
	dir := flowServiceDir(t)
	for _, action := range []string{"ListRules", "ListTargetsByRule"} {
		t.Run(action, func(t *testing.T) {
			want := "events:" + action
			pe := &flowEndpoint{deny: action}
			var out bytes.Buffer
			planErr := planaction.ExecWith(context.Background(), planaction.Options{ServiceDir: dir, Stage: "dev"}, &out, flowDeps(pe, flowService("")))
			if planErr == nil {
				t.Fatalf("plan must fail, output:\n%s", out.String())
			}
			planText := out.String() + planErr.Error()
			de := &flowEndpoint{deny: action}
			deployErr := deployaction.ExecWith(context.Background(), deployaction.Options{ServiceDir: dir, Stage: "dev"}, flowDeps(de, flowService("")))
			if deployErr == nil || errors.Is(deployErr, errReachedBuild) {
				t.Fatalf("deploy must stop at the guard, got %v", deployErr)
			}
			for name, text := range map[string]string{"plan": planText, "deploy": deployErr.Error()} {
				if !strings.Contains(text, want) || !strings.Contains(text, "DraftDeployRecovery") {
					t.Errorf("%s message must name %s and the DraftDeployRecovery policy:\n%s", name, want, text)
				}
			}
			for name, e := range map[string]*flowEndpoint{"plan": pe, "deploy": de} {
				if len(e.writes) != 0 || len(e.unknown) != 0 {
					t.Errorf("%s: writes=%v unexpected requests=%v", name, e.writes, e.unknown)
				}
			}
		})
	}
}
