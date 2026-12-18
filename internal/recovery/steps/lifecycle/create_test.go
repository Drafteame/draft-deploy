package lifecycle_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/lifecycle"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

func failing(context.Context) (string, error) {
	return "", &lambdatypes.InvalidParameterValueException{Message: aws.String("rejected")}
}

func deleteInput(name string) *lambda.DeleteFunctionInput {
	return &lambda.DeleteFunctionInput{FunctionName: aws.String(name)}
}

func TestCreateFunctionCreatesItFromS3WithoutPublishing(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	res, err := e.steps.CreateFunction(t.Context(), createInput())
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != model.StepConfirmed || !e.exists(fnName) {
		t.Fatalf("res = %+v", res)
	}
	got := e.lam.creates[0]
	if got.Publish || got.Code == nil || aws.ToString(got.Code.S3Bucket) != "pkgs" || aws.ToString(got.Code.S3Key) != "svc/dev/h.zip" ||
		aws.ToString(got.Code.S3ObjectVersion) != "v7" || got.Code.ZipFile != nil {
		t.Fatalf("code / publish: %+v", got)
	}
	if got.Architectures[0] != lambdatypes.ArchitectureArm64 || aws.ToInt32(got.MemorySize) != 256 || aws.ToInt32(got.Timeout) != 30 ||
		got.Environment.Variables["TOKEN"] != secret || len(got.Layers) != 1 || got.PackageType != lambdatypes.PackageTypeZip {
		t.Fatalf("configuration: %+v", got)
	}
	if got.Tags != nil {
		t.Fatal("tags, concurrency and async belong to the out-of-version steps (X4)")
	}
	step := e.ledger()[0]
	if step.Kind != model.StepCreateFunction || step.Status != model.StepConfirmed {
		t.Fatalf("ledger: %+v", step)
	}
}

// The ledger lives in DynamoDB: it must hold names and digests, never the value
// of an environment variable (it may be a resolved secret).
func TestCreateLedgerDoesNotStoreEnvironmentValues(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.CreateFunction(t.Context(), createInput()); err != nil {
		t.Fatal(err)
	}
	step := e.ledger()[0]
	if strings.Contains(step.Desired, secret) || strings.Contains(step.Result, secret) {
		t.Fatalf("the secret reached the ledger: %q %q", step.Desired, step.Result)
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(step.Desired), &d); err != nil {
		t.Fatal(err)
	}
	if d["function"] != fnName || d["envKeys"] == nil {
		t.Fatalf("desired: %s", step.Desired)
	}
	// Canonical: keys sorted, no whitespace.
	if strings.ContainsAny(step.Desired, " \n") {
		t.Fatalf("not canonical: %s", step.Desired)
	}
}

func TestCreateWaitsUntilTheFunctionIsActive(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.pending = 3
	rec, ctx := telemetrytest.NewRecorder(t)
	res, err := e.steps.CreateFunction(ctx, createInput())
	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	step := rec.One(t, telemetry.SpanStep)
	step.RequireAttr(t, "step.kind", "CREATE_FUNCTION")
	step.RequireAttr(t, "step.function", fnName)
	step.RequireAttr(t, "step.wait.polls", 4)
	step.RequireAttr(t, "lambda.memory_mb", 256)
	step.RequireAttr(t, "lambda.timeout_s", 30)
	var wait telemetrytest.Span
	for _, c := range rec.Children(step) {
		if c.Name == telemetry.SpanStepWait.String() {
			wait = c
		}
	}
	if wait.Name == "" {
		t.Fatal("the wait for Active must be a recovery.step.wait span")
	}
	telemetrytest.AssertNoValue(t, rec, secret)
}

func TestCreateThatNeverBecomesActiveLeavesTheStepUnknown(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.pending = 1 << 20
	_, err := e.steps.CreateFunction(t.Context(), createInput())
	if !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v, want the result unknown", err)
	}
	if got := e.ledger()[0].Status; got != model.StepUnknown {
		t.Fatalf("status = %s, want UNKNOWN: the function exists but is not ready", got)
	}
}

func TestCreateLostResponseIsConfirmedByVerify(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.LoseResponse("CreateFunction", 1)
	res, err := e.steps.CreateFunction(t.Context(), createInput())
	if err != nil {
		t.Fatalf("verify must close the step: %v", err)
	}
	if res.Status != model.StepConfirmed || !res.AlreadyApplied {
		t.Fatalf("res = %+v", res)
	}
	if e.lam.CallCount("CreateFunction") != 1 {
		t.Fatal("the create must not be repeated")
	}
}

// A repeated create never duplicates: the second attempt gets a conflict, and
// the verify finds the function exactly as asked.
func TestRepeatedCreateDoesNotDuplicate(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.CreateFunction(t.Context(), createInput()); err != nil {
		t.Fatal(err)
	}
	res, err := e.steps.CreateFunction(t.Context(), createInput())
	if err != nil || res.Status != model.StepConfirmed || !res.AlreadyApplied {
		t.Fatalf("res = %+v err = %v", res, err)
	}
}

func TestCreateOverAForeignFunctionIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.seed(fnName) // another function with that name, other code and memory
	_, err := e.steps.CreateFunction(t.Context(), createInput())
	if !errors.Is(err, engine.ErrNotApplied) {
		t.Fatalf("err = %v, want ErrNotApplied", err)
	}
	if got := e.ledger()[0].Status; got != model.StepFailed {
		t.Fatalf("status = %s", got)
	}
}

func TestCreateRejectedByLambdaIsFailedWithItsClass(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.RejectNext("CreateFunction", &lambdatypes.InvalidParameterValueException{Message: aws.String("bad role " + secret)})
	rec, ctx := telemetrytest.NewRecorder(t)
	res, err := e.steps.CreateFunction(ctx, createInput())
	if err == nil || res.Status != model.StepFailed {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	rec.One(t, telemetry.SpanStep).RequireError(t, telemetry.ClassValidation)
}

func TestCreateFailedStateIsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.lam.state = lambdatypes.StateFailed
	_, err := e.steps.CreateFunction(t.Context(), createInput())
	if !errors.Is(err, lifecycle.ErrCreateFailed) {
		t.Fatalf("err = %v, want ErrCreateFailed", err)
	}
	if got := e.ledger()[0].Status; got != model.StepFailed {
		t.Fatalf("status = %s", got)
	}
}

func TestCreateInputIsValidated(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for name, mut := range map[string]func(*lifecycle.CreateInput){
		"no name":        func(i *lifecycle.CreateInput) { i.Name = "" },
		"a qualified":    func(i *lifecycle.CreateInput) { i.Name = "f:live" },
		"no role":        func(i *lifecycle.CreateInput) { i.Role = "" },
		"no runtime":     func(i *lifecycle.CreateInput) { i.Runtime = "" },
		"no handler":     func(i *lifecycle.CreateInput) { i.Handler = "" },
		"no code":        func(i *lifecycle.CreateInput) { i.Code = lifecycle.Code{} },
		"no memory":      func(i *lifecycle.CreateInput) { i.MemoryMB = 0 },
		"no timeout":     func(i *lifecycle.CreateInput) { i.TimeoutSec = 0 },
		"bad arch":       func(i *lifecycle.CreateInput) { i.Architecture = "mips" },
		"no object ver.": func(i *lifecycle.CreateInput) { i.Code.ObjectVersion = "" },
	} {
		in := createInput()
		mut(&in)
		if _, err := e.steps.CreateFunction(t.Context(), in); !errors.Is(err, lifecycle.ErrInvalidInput) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if len(e.lam.creates) != 0 || len(e.ledger()) != 0 {
		t.Fatal("an invalid input must not write a step nor call AWS")
	}
}

func TestCreateFromManifest(t *testing.T) {
	t.Parallel()
	fn := model.ManifestFunction{
		Name: fnName, ZipKey: "svc/dev/h.zip", ZipSHA256: strings.Repeat("ab", 32),
		Config: map[string]model.ManifestField{
			"runtime":      {Action: model.FieldSet, Value: "provided.al2023"},
			"role":         {Action: model.FieldSet, Value: "arn:aws:iam::123456789012:role/r"},
			"memorySize":   {Action: model.FieldSet, Value: float64(512)},
			"timeout":      {Action: model.FieldSet, Value: 15},
			"layers":       {Action: model.FieldSet, Value: []any{"l1", "l2"}},
			"environment":  {Action: model.FieldSet, Value: map[string]any{"A": "1", "N": 2}},
			"vpcSubnetIds": {Action: model.FieldSet, Value: []string{"s2", "s1"}},
			"tags":         {Action: model.FieldSet, Value: map[string]any{"k": "v"}},
			"concurrency":  {Action: model.FieldSet, Value: 5},
		},
	}
	in, err := lifecycle.CreateFromManifest(fn, lifecycle.Code{Bucket: "b", Key: "svc/dev/h.zip", ObjectVersion: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	if in.Name != fnName || in.Handler != "bootstrap" || in.Architecture != "arm64" || in.MemoryMB != 512 || in.TimeoutSec != 15 ||
		len(in.Layers) != 2 || in.Env["N"] != "2" || len(in.SubnetIDs) != 2 || in.CodeSHA256 != fn.ZipSHA256 {
		t.Fatalf("input: %+v", in)
	}
	fn.Config["environment"] = model.ManifestField{Action: model.FieldSet, Ref: "ssm:/x"}
	if _, err := lifecycle.CreateFromManifest(fn, lifecycle.Code{Bucket: "b", Key: "k", ObjectVersion: "v"}); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("unresolved reference: %v", err)
	}
	delete(fn.Config, "environment")
	delete(fn.Config, "role")
	if _, err := lifecycle.CreateFromManifest(fn, lifecycle.Code{Bucket: "b", Key: "k", ObjectVersion: "v"}); !errors.Is(err, lifecycle.ErrInvalidInput) {
		t.Fatalf("a function cannot be created without role: %v", err)
	}
}

func TestCreateFunctionSendsTheTracingModeOnlyWhenSet(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if _, err := e.steps.CreateFunction(t.Context(), createInput()); err != nil {
		t.Fatal(err)
	}
	if got := e.lam.creates[0]; got.TracingConfig != nil {
		t.Fatalf("tracing = %+v, want none: AWS keeps its default", got.TracingConfig)
	}
	e = newEnv(t)
	in := createInput()
	in.Tracing = "Active"
	if _, err := e.steps.CreateFunction(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if got := e.lam.creates[0]; got.TracingConfig == nil || got.TracingConfig.Mode != lambdatypes.TracingModeActive {
		t.Fatalf("tracing = %+v, want Active", got.TracingConfig)
	}
}
