package run

import (
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// execInput is an Input with a healthcheck (the gradual rollout: the fake has no
// CloudWatch datapoints, which X6 reads as low traffic, where the healthcheck decides).
func (e *env) execInput(hash, owner string) Input {
	in := e.input(hash, owner)
	in.Health = alias.Health{Enabled: true}
	in.KeepVersions = 5
	// Short waits: the virtual clock is shared with the lease, and the waits of the
	// default policy (minutes per step and function) would age the lease of a test
	// that is only a few lines long.
	in.Rollout = deployer.DefaultRolloutConfig()
	in.Rollout.Steps = []int{50, 100}
	in.Rollout.Interval, in.Rollout.Bake = 5*time.Second, 5*time.Second
	return in
}

// execute runs Run and Execute and registers Finish.
func execute(t *testing.T, e *env, in Input) (*Session, *Result, error) {
	t.Helper()
	s, err := Run(t.Context(), e.execDeps(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	return s, res, err
}

// steps lists the ledger of the operation.
func (e *env) steps(t *testing.T, opID string) []model.Step {
	t.Helper()
	rows, err := e.store.ListSteps(t.Context(), rPK, opID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func stepKinds(rows []model.Step) []model.StepKind {
	out := make([]model.StepKind, len(rows))
	for i, r := range rows {
		out[i] = r.Kind
	}
	return out
}

func (e *env) aliasVersion(t *testing.T, key string) string {
	t.Helper()
	out, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: ptr(e.names[key]), Name: ptr("live")})
	if err != nil {
		t.Fatal(err)
	}
	if out.FunctionVersion == nil {
		return ""
	}
	return *out.FunctionVersion
}

func requireKinds(t *testing.T, got, want []model.StepKind) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("steps = %v\nwant    %v", got, want)
	}
}

func requireAllConfirmed(t *testing.T, rows []model.Step) {
	t.Helper()
	for _, r := range rows {
		if r.Status != model.StepConfirmed {
			t.Fatalf("step %s (%s) is %s", r.SK, r.Kind, r.Status)
		}
	}
}

// failHealth makes every invocation of the given version of a function fail (the
// function ran and returned an error).
func (e *env) failHealth(key, version string) {
	e.lam.SetInvokeHandler(e.names[key], version, func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
	})
}

// blockHealth makes every invocation of the given version of a function answer "function busy"
// (ResourceConflictException) until the engine gives up (ErrRetriesExhausted): the PREFLIGHT step is
// FAILED but the result is NOT a definite rejection (a busy function says nothing about the call),
// so a deploy with no alias moved still BLOCKS. (Throttling that runs out IS a definite rejection.) Fixtures that need a BLOCKED operation use this; a failed
// healthcheck (failHealth) now ends FAILED.
func (e *env) blockHealth(key, version string) {
	e.lam.SetInvokeHandler(e.names[key], version, func(string, []byte) (fakes.InvokeResult, error) {
		return fakes.InvokeResult{}, &smithy.GenericAPIError{Code: "ResourceConflictException", Message: "chaos: busy", Fault: smithy.FaultClient}
	})
}

// mustRunExec is Run with the Lambda client that reports real code hashes.
func mustRunExec(t *testing.T, e *env, in Input) *Session {
	t.Helper()
	s, err := Run(t.Context(), e.execDeps(), in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	return s
}
