package regression

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const goldenOutEnv = "REG1_GOLDEN_OUT"

var fixedNow = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

const testRole = "arn:aws:iam::123456789012:role/svc-dev-role"

type scenario struct {
	name  string
	seed  func(t *testing.T, l *fakes.Lambda, e *awsEndpoint)
	setup func(p *deployer.DeployParams, e *awsEndpoint)
	// preflight runs before Deploy, the way Exec checks the execution role. It
	// returns what to record and whether to go on to Deploy.
	preflight func(ctx context.Context, d *deployer.Deployer) (string, bool)
}

// seedFunction creates fn with `versions` published versions and, when alias is
// non-empty, that alias pointing at the last one. It talks to the fake directly,
// so none of it is recorded.
func seedFunction(t *testing.T, l *fakes.Lambda, e *awsEndpoint, fn string, zip []byte, versions int, alias string) {
	t.Helper()
	ctx := context.Background()
	_, err := l.CreateFunction(ctx, &lambda.CreateFunctionInput{
		FunctionName: aws.String(fn), Runtime: types.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String(testRole), Code: &types.FunctionCode{ZipFile: zip},
		Timeout: aws.Int32(30), MemorySize: aws.Int32(256),
		Environment: &types.Environment{Variables: map[string]string{"LOG_LEVEL": "info"}},
		Tags:        map[string]string{"service": "svc", "stage": "dev"},
	})
	if err != nil {
		t.Fatalf("seed CreateFunction: %v", err)
	}
	for i := 1; i <= versions; i++ {
		// Lambda only publishes a new version when something changed.
		if i > 1 {
			if _, err := l.UpdateFunctionConfiguration(ctx, &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(fn), Description: aws.String(fmt.Sprintf("seed %d", i))}); err != nil {
				t.Fatalf("seed UpdateFunctionConfiguration: %v", err)
			}
		}
		out, err := l.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(fn)})
		if err != nil {
			t.Fatalf("seed PublishVersion: %v", err)
		}
		if alias != "" && i == versions {
			if _, err := l.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fn), Name: aws.String(alias), FunctionVersion: out.Version}); err != nil {
				t.Fatalf("seed CreateAlias: %v", err)
			}
			e.trackAlias(fn, alias)
		}
	}
}

const fnName = "svc-dev-handler"

func baseParams() deployer.DeployParams {
	return deployer.DeployParams{
		FunctionName: fnName,
		Stage:        "dev",
		ZipFile:      []byte("zip-v2"),
		Alias:        "live",
		Timeout:      30,
		MemorySize:   256,
		Role:         testRole,
		Runtime:      "provided.al2023",
		Architecture: "arm64",
		Environment:  map[string]string{"LOG_LEVEL": "info"},
		Tags:         map[string]string{"service": "svc", "stage": "dev"},
		KeepVersions: 5,
		Logf:         func(string, ...any) {},
		// A fast policy: the real defaults wait minutes between steps.
		RolloutPolicy: &deployer.RolloutConfig{
			Steps: []int{50, 100}, Interval: 20 * time.Millisecond, Bake: 0,
			EvaluationWindow: time.Second, MetricsDelay: 0,
			ErrorRateThreshold: 0.01, MinInvocations: 50,
		},
		RolloutStrategy: deployer.RolloutStrategyGradual,
		HealthEnabled:   true,
	}
}

var scenarios = []scenario{
	{
		name: "new-function-creates-alias",
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			c := 10
			p.Concurrency = &c
			p.LogRetentionDays = 14
		},
	},
	{
		name: "existing-function-code-config-alias-gradual",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 1, "live")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			p.Environment = map[string]string{"LOG_LEVEL": "debug", "FEATURE": "on"}
			p.Tags = map[string]string{"service": "svc", "stage": "dev", "team": "core"}
			p.MemorySize = 512
		},
	},
	{
		name: "existing-function-config-only-direct",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v2"), 1, "live")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			p.RolloutStrategy = deployer.RolloutStrategyDirect
			p.HealthEnabled = false
			p.Timeout = 60
			p.MemorySize = 1024
			p.Environment = map[string]string{"LOG_LEVEL": "warn"}
			p.Destinations = &config.Destinations{OnFailure: "arn:aws:sqs:us-east-1:123456789012:dlq"}
		},
	},
	{
		name: "existing-function-canary-with-health",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 2, "live")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			p.RolloutStrategy = deployer.RolloutStrategyCanary
			p.RolloutPolicy.Steps = []int{10, 100}
			c := 5
			p.Concurrency = &c
		},
	},
	{
		name: "existing-function-without-alias",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 1, "")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {},
	},
	{
		name: "existing-function-provisioned-concurrency",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 1, "live")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			pc := 2
			p.ProvisionedConcurrency = &pc
		},
	},
	{
		name: "existing-function-prunes-old-versions",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 8, "live")
		},
		setup: func(p *deployer.DeployParams, _ *awsEndpoint) {
			p.RolloutStrategy = deployer.RolloutStrategyDirect
			p.HealthEnabled = false
			p.KeepVersions = 3
		},
	},
	{
		name: "green-preflight-fails-before-alias-moves",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 1, "live")
		},
		setup: func(_ *deployer.DeployParams, e *awsEndpoint) {
			// The green version published by this deploy is 2.
			e.unhealthy["2"] = true
		},
	},
	{
		name: "alias-healthcheck-fails-after-shift-and-rolls-back",
		seed: func(t *testing.T, l *fakes.Lambda, e *awsEndpoint) {
			seedFunction(t, l, e, fnName, []byte("zip-v1"), 1, "live")
		},
		setup: func(_ *deployer.DeployParams, e *awsEndpoint) {
			e.unhealthy["live"] = true
		},
	},
}

// runScenario executes one scenario against a fresh fake Lambda and returns
// what the deploy did.
func runScenario(t *testing.T, sc scenario) Golden {
	t.Helper()
	l := fakes.NewLambda(func() time.Time { return fixedNow })
	e := newEndpoint(l)
	l.SetProvisionedReadyAfter(0)
	if sc.seed != nil {
		sc.seed(t, l, e)
	}
	p := baseParams()
	if sc.setup != nil {
		sc.setup(&p, e)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	d := deployer.New(e.config())
	g := Golden{Scenario: sc.name}
	if sc.preflight != nil {
		note, proceed := sc.preflight(ctx, d)
		g.Preflight = note
		if !proceed {
			g.Calls = e.recorded()
			return g
		}
	}
	res, err := d.Deploy(ctx, p)

	g.Calls = e.recorded()
	if res != nil {
		g.Result = toMap(res)
	}
	if err != nil {
		g.Error = err.Error()
	}
	return g
}

func marshalGolden(g Golden) []byte {
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		panic(err)
	}
	return append(b, '\n')
}

func goldenPath(name string) string { return filepath.Join("testdata", "golden", name+".json") }

// checkScenarios runs every scenario and compares it with the golden captured
// from origin/main. With REG1_GOLDEN_OUT set it writes the files there instead:
// that is the mode regen-golden.sh uses on a main worktree.
func checkScenarios(t *testing.T) {
	t.Helper()
	out := os.Getenv(goldenOutEnv)
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			got := marshalGolden(runScenario(t, sc))
			if out != "" {
				if err := os.MkdirAll(out, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(out, sc.name+".json"), got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(goldenPath(sc.name))
			if err != nil {
				t.Fatalf("missing golden (generate it from origin/main with regen-golden.sh): %v", err)
			}
			if string(got) != string(want) {
				t.Errorf("deploy without recovery flags differs from origin/main for %q:\n%s", sc.name, firstDiff(string(want), string(got)))
			}
		})
	}
}

func firstDiff(want, got string) string {
	w, g := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(w) || i < len(g); i++ {
		var wl, gl string
		if i < len(w) {
			wl = w[i]
		}
		if i < len(g) {
			gl = g[i]
		}
		if wl != gl {
			lo := max(0, i-6)
			return fmt.Sprintf("first difference at line %d\n  main (golden): %q\n  this tree:     %q\ncontext (golden):\n%s", i+1, wl, gl, strings.Join(w[lo:min(len(w), i+3)], "\n"))
		}
	}
	return "no difference"
}
