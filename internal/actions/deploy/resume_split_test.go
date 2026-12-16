package deploy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/resources"
)

// lambdaAlias plays the Lambda API for the preflight: one function whose alias is the one the dev smoke found after a kill.
type lambdaAlias struct {
	split bool
	role  string // the role of the live version; empty: the one the configuration asks for
}

func (l lambdaAlias) RoundTrip(r *http.Request) (*http.Response, error) {
	role := l.role
	if role == "" {
		role = "arn:aws:iam::123456789012:role/r"
	}
	body := `{"Configuration":{"FunctionName":"svc-dev-handler","Role":"` + role + `","Version":"358"}}`
	if strings.Contains(r.URL.Path, "/aliases/") {
		body = `{"Name":"live","FunctionVersion":"358"}`
		if l.split {
			body = `{"Name":"live","FunctionVersion":"358","RoutingConfig":{"AdditionalVersionWeights":{"357":0.9}}}`
		}
	}
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func splitDeps(t *testing.T, split bool, deferral bool, deployed *bool) (Deps, Options) {
	return splitDepsOf(t, lambdaAlias{split: split}, deferral, deployed)
}

func splitDepsOf(t *testing.T, lam lambdaAlias, deferral bool, deployed *bool) (Deps, Options) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "service.pkl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "cmd", "handler"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cmd", "handler", "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := adoptHook(&adoptCalls{}, adoptEnv(nil), nil)
	h.DeferSplitAlias = deferral
	h.Deploy = func(context.Context, run.Deps, run.Input) (run.Report, error) {
		*deployed = true
		return run.Report{Result: "SUCCEEDED"}, nil
	}
	h.Flags = recovery.Config{StateTable: "t", PackageBucket: "b"}
	deps := Deps{
		LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) {
			return awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""),
				HTTPClient: &http.Client{Transport: lam}}, nil
		},
		GetAccountID:  func(context.Context, awssdk.Config) (string, error) { return "123456789012", nil },
		NewRoleReader: func(awssdk.Config) resources.IAM { return noRoles{} },
		LoadServiceConfig: func(context.Context, string, string, string, string) (*config.ServiceConfig, error) {
			return &config.ServiceConfig{
				Stage: "dev", Region: "us-east-1", Name: "svc", Role: "arn:aws:iam::123456789012:role/r", Runtime: "provided.al2023", Alias: "live",
				Functions: map[string]config.FunctionConfig{"handler": {AllowUnsafeDeploy: true}},
			}, nil
		},
		Recovery: h,
	}
	return deps, Options{ServiceDir: dir, Stage: "dev"}
}

// The preflight refuses an alias that splits traffic, as always, unless the command is a resume: then the refusal is deferred to
// the ledger (run.CheckSplitAliases), which refuses with the same message when no step of the operation explains the split.
func TestPreflightOfSplitAliasIsDeferredOnlyByResume(t *testing.T) {
	const msg = "svc-dev-handler: alias live already splits traffic; gradual rollout is blocked"
	for name, tc := range map[string]struct {
		split, deferral bool
		wantErr         bool
		wantDeploy      bool
	}{
		"deploy refuses a split":                   {split: true, wantErr: true},
		"resume with no ledger still refuses it":   {split: true, deferral: true, wantErr: true},
		"resume with no split goes on":             {deferral: true, wantDeploy: true},
		"deploy with no split goes on (unchanged)": {wantDeploy: true},
	} {
		t.Run(name, func(t *testing.T) {
			var deployed bool
			deps, opts := splitDeps(t, tc.split, tc.deferral, &deployed)
			err := ExecWith(t.Context(), opts, deps)
			if tc.wantErr {
				var ce deployer.RoleCompatibilityError
				if !errors.As(err, &ce) || !strings.HasPrefix(err.Error(), msg) {
					t.Fatalf("err = %v, want %q", err, msg)
				}
				// A deploy tells what to run; a resume refuses with the bare message (it is the command that was run).
				if hint := strings.Contains(err.Error(), "draft-deploy resume --service-name svc --stage dev"); hint == tc.deferral {
					t.Fatalf("err = %v: the resume/rollback hint must be present exactly when the command is a deploy", err)
				}
			} else if err != nil {
				t.Fatalf("err = %v", err)
			}
			if deployed != tc.wantDeploy {
				t.Fatalf("deployed = %v, want %v", deployed, tc.wantDeploy)
			}
		})
	}
}

// Only the split alias is deferred to the ledger: any other refusal of the preflight (here, the role of the live version is not the
// one the configuration asks for) stops the resume as it stops a deploy, and nothing is deployed.
func TestResumeDefersOnlyTheSplitAliasRefusal(t *testing.T) {
	var deployed bool
	deps, opts := splitDepsOf(t, lambdaAlias{role: "arn:aws:iam::123456789012:role/other"}, true, &deployed)
	err := ExecWith(t.Context(), opts, deps)
	if err == nil || !strings.Contains(err.Error(), "new execution role") || !strings.Contains(err.Error(), "does not exist") || deployed {
		t.Fatalf("err = %v (deployed %v), want the role change refused by the preflight: the new role does not exist", err, deployed)
	}
}

// A deploy that began as canary before the strategy was retired is resumed from the checkout of its release: when that
// checkout (service.pkl) or the command (--rollout) still says canary, the resume is refused before anything runs, with the
// replacement and the way out (rollback). The ledger does not record the strategy, so nothing else is read from old rows.
func TestResumeOfAnOperationThatBeganAsCanaryIsRefusedBeforeItRuns(t *testing.T) {
	for name, fromFlag := range map[string]bool{"flag": true, "pkl": false} {
		t.Run(name, func(t *testing.T) {
			var deployed bool
			deps, opts := splitDeps(t, false, true, &deployed) // a resume: the split alias refusal is deferred
			if fromFlag {
				opts.Rollout = "canary"
			}
			load := deps.LoadServiceConfig
			deps.LoadServiceConfig = func(ctx context.Context, dir, stage, acct, region string) (*config.ServiceConfig, error) {
				c, err := load(ctx, dir, stage, acct, region)
				if err == nil && !fromFlag {
					c.Rollout = &config.RolloutSettings{Strategy: "canary"}
				}
				return c, err
			}
			err := ExecWith(t.Context(), opts, deps)
			if err == nil || !strings.Contains(err.Error(), "use gradual") || !strings.Contains(err.Error(), "run rollback") || deployed {
				t.Fatalf("err = %v (deployed %v), want the refusal of the retired canary", err, deployed)
			}
		})
	}
}

// noRoles is an IAM reader with no roles: every role is missing.
type noRoles struct{}

func (noRoles) GetRole(context.Context, string) (resources.Role, error) {
	return resources.Role{}, resources.ErrNotFound
}
func (noRoles) CreateRole(context.Context, string, []string, string, map[string]string) (resources.Role, error) {
	return resources.Role{}, errors.New("not used")
}
func (noRoles) UpdateTrust(context.Context, string, []string) error { return errors.New("not used") }
func (noRoles) PutPolicy(context.Context, string, string, map[string]any) error {
	return errors.New("not used")
}
