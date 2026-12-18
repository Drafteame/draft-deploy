package deployer

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

type configRecorder struct {
	awsclient.LambdaAPI
	updates []*lambda.UpdateFunctionConfigurationInput
}

func (c *configRecorder) UpdateFunctionConfiguration(_ context.Context, in *lambda.UpdateFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	c.updates = append(c.updates, in)
	return &lambda.UpdateFunctionConfigurationOutput{}, nil
}

// The classic deploy sends the tracing mode only when the service sets it.
func TestUpdateConfigurationSendsTracingOnlyWhenSet(t *testing.T) {
	rec := &configRecorder{}
	d := &Deployer{lambda: rec}
	if err := d.updateConfiguration(t.Context(), DeployParams{FunctionName: "fn"}); err != nil {
		t.Fatal(err)
	}
	if rec.updates[0].TracingConfig != nil {
		t.Fatalf("tracing = %+v, want none", rec.updates[0].TracingConfig)
	}
	if err := d.updateConfiguration(t.Context(), DeployParams{FunctionName: "fn", Tracing: "Active"}); err != nil {
		t.Fatal(err)
	}
	if got := rec.updates[1].TracingConfig; got == nil || got.Mode != types.TracingModeActive {
		t.Fatalf("tracing = %+v, want Active", got)
	}
}

func TestTracingConfig(t *testing.T) {
	if tracingConfig("") != nil {
		t.Fatal("empty mode must not produce a TracingConfig")
	}
	if got := tracingConfig("PassThrough"); got == nil || got.Mode != types.TracingModePassThrough {
		t.Fatalf("got %+v", got)
	}
}
