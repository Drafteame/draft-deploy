package plan

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

type mappingsClient struct {
	LambdaAPI
	items []types.EventSourceMappingConfiguration
}

func (c mappingsClient) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return &lambda.ListEventSourceMappingsOutput{EventSourceMappings: c.items}, nil
}

func TestReadUnqualifiedEventMappingsKeepsOnlyEnabledOnesOfTheFunctionItself(t *testing.T) {
	const arn = "arn:aws:lambda:us-east-2:123456789012:function:fn"
	reader := LambdaReader{Client: mappingsClient{items: []types.EventSourceMappingConfiguration{
		{EventSourceArn: aws.String("queue-enabled"), FunctionArn: aws.String(arn), State: aws.String("Enabled")},
		{EventSourceArn: aws.String("queue-disabled"), FunctionArn: aws.String(arn), State: aws.String("Disabled")},
		{EventSourceArn: aws.String("queue-alias"), FunctionArn: aws.String(arn + ":live"), State: aws.String("Enabled")},
	}}}
	got, err := reader.ReadUnqualifiedEventMappings(t.Context(), "fn")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SourceARN != "queue-enabled" {
		t.Fatalf("got %+v, want only queue-enabled", got)
	}
}
