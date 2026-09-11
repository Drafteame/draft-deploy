package httpapi

import (
	"context"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
)

func TestFunctionARNFromURI(t *testing.T) {
	for _, test := range []struct {
		uri, want string
	}{
		{"arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:123:function:handler:live/invocations", "arn:aws:lambda:us-east-1:123:function:handler:live"},
		{"invalid", ""},
	} {
		if got := functionARNFromURI(test.uri); got != test.want {
			t.Fatalf("functionARNFromURI(%q) = %q, want %q", test.uri, got, test.want)
		}
	}
}

type taggerFake struct {
	arn  string
	tags map[string]string
}

func (f *taggerFake) TagResource(_ context.Context, input *apigatewayv2.TagResourceInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.TagResourceOutput, error) {
	f.arn = *input.ResourceArn
	f.tags = input.Tags
	return &apigatewayv2.TagResourceOutput{}, nil
}

func TestTagAPIUsesStableOwnershipTag(t *testing.T) {
	fake := new(taggerFake)
	if err := tagAPI(context.Background(), fake, "us-east-2", "br89a0tyk8"); err != nil {
		t.Fatal(err)
	}
	if fake.arn != "arn:aws:apigateway:us-east-2::/apis/br89a0tyk8" {
		t.Fatalf("tag ARN = %q", fake.arn)
	}
	if fake.tags["managedBy"] != config.ManagedBy {
		t.Fatalf("managedBy tag = %q", fake.tags["managedBy"])
	}
}
