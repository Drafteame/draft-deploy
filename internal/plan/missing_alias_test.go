package plan

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/config"
)

// lambdaWithoutAlias is a function with versions and no alias: the qualified read is the one that 404s.
type lambdaWithoutAlias struct {
	LambdaAPI
}

func (lambdaWithoutAlias) GetFunction(_ context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	if in.Qualifier != nil {
		return nil, &types.ResourceNotFoundException{Message: aws.String("Function not found: arn:aws:lambda:us-east-2:636385746594:function:guestusers-feature-createGuestUser:live")}
	}
	return &lambda.GetFunctionOutput{Configuration: &types.FunctionConfiguration{MemorySize: aws.Int32(256), Timeout: aws.Int32(30), Runtime: types.RuntimeProvidedal2023, Role: aws.String("arn:role")}}, nil
}

func TestReadLambdaWithoutAliasIsAStateNotAnError(t *testing.T) {
	state, err := LambdaReader{Client: lambdaWithoutAlias{}}.ReadLambda(t.Context(), "guestusers-feature-createGuestUser", "live")
	if err != nil {
		t.Fatalf("a missing alias must not be a read error: %v", err)
	}
	if !state.Exists || !state.AliasMissing || state.Live != nil || state.LiveVersion != "" {
		t.Fatalf("state = %+v, want the function with no live alias", state)
	}
	if state.Latest == nil || state.Latest.MemorySize != 256 {
		t.Fatalf("$LATEST not read: %+v", state.Latest)
	}
}

func TestMissingAliasComparesTheFunctionAndCreatesTheAlias(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "guestusers-feature-createGuestUser", Alias: "live", MemorySize: 512, Role: "SharedLambdaRole-feature"}
	state := LambdaState{Exists: true, AliasMissing: true, Latest: &LambdaVersionState{MemorySize: 256, Role: "AddressesLambdaRole"}}
	change, warnings := CompareLambda(desired, nil, state)
	if len(warnings) != 0 || change.Action != Update || change.Resource.Type != "Lambda" {
		t.Fatalf("change = %+v, warnings = %v", change, warnings)
	}
	var memory, role bool
	for _, d := range change.Diffs {
		memory = memory || (d.Field == "memorySize" && d.Observed == 256 && d.Desired == 512)
		role = role || (d.Field == "execution role" && d.Observed == "AddressesLambdaRole")
	}
	if !memory || !role {
		t.Fatalf("diffs = %v: the first deploy's configuration changes must show", change.Diffs)
	}
	alias := AliasCreateOf(desired)
	if alias.Action != Create || alias.Resource.Type != "Lambda alias" || alias.Resource.Name != "guestusers-feature-createGuestUser:live" {
		t.Fatalf("alias = %+v", alias)
	}
}

func TestMappingsOnTheUnqualifiedFunctionAreMovedToTheAlias(t *testing.T) {
	desired := config.ResolvedFunction{AWSName: "fn", Alias: "live", Events: []map[string]any{
		{"sqs": map[string]any{"arn": "queue", "batchSize": 10}},
		{"sqs": map[string]any{"arn": "other", "batchSize": 10}},
	}}
	changes, warnings := CompareEventMappingsMovingTo(desired, []EventMapping{{SourceARN: "queue", BatchSize: 10}}, "fn:live")
	if len(warnings) != 0 {
		t.Fatalf("warnings = %v", warnings)
	}
	var moved, created bool
	for _, c := range changes {
		switch c.Resource.Name {
		case "fn <- queue":
			moved = c.Action == Update && len(c.Diffs) == 1 && c.Diffs[0].Field == "function" && c.Diffs[0].Desired == "fn:live"
		case "fn <- other":
			created = c.Action == Create
		}
	}
	if !moved || !created {
		t.Fatalf("changes = %+v: the queue must be moved to the alias and the other queue created", changes)
	}
}
