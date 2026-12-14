package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// adoptEnv is the CI environment of a recoverable deploy.
func adoptEnv(extra map[string]string) func(string) string {
	env := map[string]string{"GITHUB_RUN_ID": "4822", "GITHUB_RUN_ATTEMPT": "1", "GITHUB_ACTOR": "octocat", "GITHUB_SHA": testGitSHA}
	for k, v := range extra {
		env[k] = v
	}
	return func(k string) string { return env[k] }
}

type adoptCalls struct {
	order   []string
	req     recover.AdoptDriftRequest
	factory int
}

type identityFake struct {
	recovery.ClientFactory
}

func (identityFake) Identity(context.Context) (string, string, error) {
	return "123456789012", "us-east-1", nil
}

// hook builds a Recovery whose collaborators record the order of the calls.
func adoptHook(c *adoptCalls, env func(string) string, adopt func(context.Context, recover.AdoptDeps, recover.AdoptDriftRequest) (recover.AdoptDriftResult, error)) *Recovery {
	return &Recovery{
		Flags: recovery.Config{StateTable: "t", PackageBucket: "b", RequestID: "req-1"}, Getenv: env,
		NewFactory: func(awssdk.Config, string) recovery.IdentityClientFactory {
			c.factory++
			return identityFake{ClientFactory: fakeClients{}}
		},
		Package: func(context.Context, Options, PackageRequest) (string, error) {
			c.order = append(c.order, "package")
			return "hash", nil
		},
		Deploy: func(context.Context, run.Deps, run.Input) (run.Report, error) {
			c.order = append(c.order, "deploy")
			return run.Report{Result: "SUCCEEDED"}, nil
		},
		AdoptDrift: func(ctx context.Context, d recover.AdoptDeps, req recover.AdoptDriftRequest) (recover.AdoptDriftResult, error) {
			c.order = append(c.order, "adopt")
			c.req = req
			if adopt != nil {
				return adopt(ctx, d, req)
			}
			return recover.AdoptDriftResult{Adopted: true, AdoptResult: recover.AdoptResult{Generation: 4, OperationID: "op-a"}}, nil
		},
	}
}

type fakeClients struct{}

func (fakeClients) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	return fault.NewDynamoDB("t"), nil
}

func (fakeClients) NewS3(context.Context) (awsapi.S3, error) {
	s := fakes.NewS3(nil)
	s.CreateBucket("b", false)
	return s, nil
}

func adoptRun(opts Options) recoveryRun {
	return recoveryRun{
		opts: opts, cfg: awssdk.Config{Region: "us-east-1"}, accountID: "123456789012",
		svcCfg: &config.ServiceConfig{Name: "svc", Stage: "dev"}, policy: &deployer.RolloutConfig{},
	}
}

func execAdopt(h *Recovery, opts Options) error {
	return h.exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, adoptRun(opts))
}

// Rule: --adopt-drift needs a reason and the CI actor; the reason alone means
// nothing; and none of it reaches a client, `prepare` or the deploy.
func TestAdoptDriftFlagsAreValidatedBeforeAnyClient(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		opts Options
		want string
	}{
		"no reason":    {nil, Options{AdoptDrift: true}, "--reason"},
		"blank reason": {nil, Options{AdoptDrift: true, AdoptReason: "   "}, "--reason"},
		"no actor":     {map[string]string{"GITHUB_ACTOR": ""}, Options{AdoptDrift: true, AdoptReason: "x"}, "GITHUB_ACTOR"},
		"reason alone": {nil, Options{AdoptReason: "x"}, "--adopt-drift"},
		"newline":      {nil, Options{AdoptDrift: true, AdoptReason: "x\nINJECT"}, "single line"},
		"bidi":         {nil, Options{AdoptDrift: true, AdoptReason: "a\u202eb"}, "formatting character"},
		"zero width":   {nil, Options{AdoptDrift: true, AdoptReason: "a\u200bb"}, "formatting character"},
		"tab":          {nil, Options{AdoptDrift: true, AdoptReason: "a\tb"}, "control character"},
	} {
		t.Run(name, func(t *testing.T) {
			c := &adoptCalls{}
			err := execAdopt(adoptHook(c, adoptEnv(tc.env), nil), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err=%v, want %q", err, tc.want)
			}
			if len(c.order) != 0 || c.factory != 0 {
				t.Fatalf("calls %v, factory %d", c.order, c.factory)
			}
		})
	}
}

// Rule: with a reason it adopts FIRST (before `prepare`, so the package reads the new
// generation) and then deploys; who and why come from the flag and GITHUB_ACTOR.
func TestAdoptDriftAdoptsBeforePrepareAndDeploy(t *testing.T) {
	c := &adoptCalls{}
	if err := execAdopt(adoptHook(c, adoptEnv(nil), nil), Options{AdoptDrift: true, AdoptReason: " alias moved by hand "}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.order, ","); got != "adopt,package,deploy" {
		t.Fatalf("order %s", got)
	}
	r := c.req
	if r.Actor != "octocat" || r.Reason != "alias moved by hand" || r.Service != "svc" || r.Stage != "dev" ||
		r.PK != "SERVICE#123456789012#us-east-1#svc#dev" || r.RequestHash != store.RequestHash("req-1") || r.Owner.RunID != "4822/1" {
		t.Fatalf("request %+v", r)
	}
}

// Rule: when there is nothing to adopt (no drift, a re-run) the deploy goes on; when
// adopting fails the deploy does NOT start.
func TestAdoptDriftOutcomeDecidesWhetherTheDeployStarts(t *testing.T) {
	t.Run("nothing adopted", func(t *testing.T) {
		c := &adoptCalls{}
		h := adoptHook(c, adoptEnv(nil), func(context.Context, recover.AdoptDeps, recover.AdoptDriftRequest) (recover.AdoptDriftResult, error) {
			return recover.AdoptDriftResult{Reason: "AWS matches the baseline: no drift to adopt"}, nil
		})
		if err := execAdopt(h, Options{AdoptDrift: true, AdoptReason: "x"}); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(c.order, ","); got != "adopt,package,deploy" {
			t.Fatalf("order %s", got)
		}
	})
	t.Run("adopting fails", func(t *testing.T) {
		c := &adoptCalls{}
		boom := errors.New("service is blocked")
		h := adoptHook(c, adoptEnv(nil), func(context.Context, recover.AdoptDeps, recover.AdoptDriftRequest) (recover.AdoptDriftResult, error) {
			return recover.AdoptDriftResult{}, boom
		})
		err := execAdopt(h, Options{AdoptDrift: true, AdoptReason: "x"})
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "did not start") {
			t.Fatalf("err=%v", err)
		}
		if got := strings.Join(c.order, ","); got != "adopt" {
			t.Fatalf("order %s: the package or the deploy ran after a failed adoption", got)
		}
	})
}

// Without the flags the recoverable deploy does not adopt anything.
func TestNoAdoptFlagsNeverAdopt(t *testing.T) {
	c := &adoptCalls{}
	if err := execAdopt(adoptHook(c, adoptEnv(nil), nil), Options{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(c.order, ","); got != "package,deploy" {
		t.Fatalf("order %s", got)
	}
}

// --adopt-drift (or its reason) in the classic mode is refused before ANY dependency
// is touched.
func TestAdoptDriftWithoutRecoveryFailsBeforeAnyCall(t *testing.T) {
	boom := func() { t.Fatal("a dependency was called before the refusal") }
	deps := Deps{LoadAWSConfig: func(context.Context, string) (awssdk.Config, error) { boom(); return awssdk.Config{}, nil }}
	for name, opts := range map[string]Options{
		"adopt-drift": {AdoptDrift: true},
		"reason only": {AdoptReason: "x"},
		"both":        {AdoptDrift: true, AdoptReason: "x"},
	} {
		err := ExecWith(t.Context(), opts, deps)
		if err == nil || !strings.Contains(err.Error(), "--adopt-drift needs --state-table and --package-bucket") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// A refused --adopt-drift is reported like a refused deploy: G1's exit code (2 blocked,
// 5 busy, 1 otherwise) and the result file C3 reads; the deploy does not start.
func TestAdoptDriftFailureKeepsTheExitCodeAndWritesTheResultFile(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		code       int
		result     string
		reason, op string
	}{
		"blocked": {&recover.AdoptBlockedError{Service: "svc", Stage: "dev", OpID: "op-9", Reason: model.BlockDrift}, run.ExitBlocked, "BLOCKED", "DRIFT", "op-9"},
		"busy":    {&recover.AdoptBusyError{OpID: "op-7", RunID: "5/1"}, run.ExitBusy, "BUSY", "", "op-7"},
		"other":   {errors.New("boom"), run.ExitFailed, "FAILED", "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "result.json")
			c := &adoptCalls{}
			h := adoptHook(c, adoptEnv(map[string]string{run.EnvResultFile: file}), func(context.Context, recover.AdoptDeps, recover.AdoptDriftRequest) (recover.AdoptDriftResult, error) {
				return recover.AdoptDriftResult{}, tc.err
			})
			err := execAdopt(h, Options{AdoptDrift: true, AdoptReason: "x"})
			var exit *ExitError
			if !errors.As(err, &exit) || exit.Code != tc.code || !errors.Is(err, tc.err) {
				t.Fatalf("err=%v (code %v)", err, exit)
			}
			if got := strings.Join(c.order, ","); got != "adopt" {
				t.Fatalf("order %s: the deploy started", got)
			}
			b, rerr := os.ReadFile(file)
			if rerr != nil {
				t.Fatal(rerr)
			}
			var rep map[string]any
			if err := json.Unmarshal(b, &rep); err != nil {
				t.Fatal(err)
			}
			if rep["result"] != tc.result || rep["schemaVersion"] != float64(1) || rep["reason"] != orNil(tc.reason) || rep["operationId"] != orNil(tc.op) {
				t.Fatalf("result file %s", b)
			}
		})
	}
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// The actor is who triggered this run, then who started the workflow, and it must be a
// GitHub login.
func TestAdoptDriftActorPreference(t *testing.T) {
	r := func(env map[string]string) *Recovery { return &Recovery{Getenv: adoptEnv(env)} }
	got, err := r(map[string]string{"GITHUB_TRIGGERING_ACTOR": "rerunner"}).adoptDriftArgs(Options{AdoptDrift: true, AdoptReason: "x"})
	if err != nil || got.actor != "rerunner" {
		t.Fatalf("triggering actor: %+v %v", got, err)
	}
	if got, err = r(nil).adoptDriftArgs(Options{AdoptDrift: true, AdoptReason: "x"}); err != nil || got.actor != "octocat" {
		t.Fatalf("fallback: %+v %v", got, err)
	}
	if _, err = r(map[string]string{"GITHUB_TRIGGERING_ACTOR": "bad actor!"}).adoptDriftArgs(Options{AdoptDrift: true, AdoptReason: "x"}); err == nil {
		t.Fatal("an actor that is not a login was accepted")
	}
}
