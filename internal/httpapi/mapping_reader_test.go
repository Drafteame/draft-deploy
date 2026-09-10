package httpapi

import (
	"context"
	"errors"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/apigatewayv2"
	apigatewaytypes "github.com/aws/aws-sdk-go-v2/service/apigatewayv2/types"
	"github.com/aws/smithy-go"
)

type mappingAPIFake struct {
	domainErr error
	pages     map[string]apigatewayv2.GetApiMappingsOutput
	tokens    []string
}

func (f *mappingAPIFake) GetDomainName(context.Context, *apigatewayv2.GetDomainNameInput, ...func(*apigatewayv2.Options)) (*apigatewayv2.GetDomainNameOutput, error) {
	if f.domainErr != nil {
		return nil, f.domainErr
	}
	return &apigatewayv2.GetDomainNameOutput{}, nil
}

func (f *mappingAPIFake) GetApiMappings(_ context.Context, in *apigatewayv2.GetApiMappingsInput, _ ...func(*apigatewayv2.Options)) (*apigatewayv2.GetApiMappingsOutput, error) {
	token := awssdk.ToString(in.NextToken)
	f.tokens = append(f.tokens, token)
	out := f.pages[token]
	return &out, nil
}

func TestReadDomainMappingsPaginatesAndMapsFields(t *testing.T) {
	fake := &mappingAPIFake{pages: map[string]apigatewayv2.GetApiMappingsOutput{
		"":     {Items: []apigatewaytypes.ApiMapping{{ApiMappingId: awssdk.String("m1"), ApiMappingKey: awssdk.String("other"), ApiId: awssdk.String("api-1"), Stage: awssdk.String("dev")}}, NextToken: awssdk.String("next")},
		"next": {Items: []apigatewaytypes.ApiMapping{{ApiMappingId: awssdk.String("m2"), ApiMappingKey: awssdk.String("platform-test"), ApiId: awssdk.String("api-2"), Stage: awssdk.String("$default")}}},
	}}
	mappings, err := readDomainMappings(context.Background(), fake, "api.dev.example")
	if err != nil {
		t.Fatal(err)
	}
	if len(mappings) != 2 || mappings[1].ID != "m2" || mappings[1].DomainName != "api.dev.example" {
		t.Fatalf("mappings = %#v", mappings)
	}
	if len(fake.tokens) != 2 || fake.tokens[0] != "" || fake.tokens[1] != "next" {
		t.Fatalf("tokens = %#v", fake.tokens)
	}
}

type apiError struct{ code string }

func (e apiError) Error() string                 { return e.code }
func (e apiError) ErrorCode() string             { return e.code }
func (e apiError) ErrorMessage() string          { return e.code }
func (e apiError) ErrorFault() smithy.ErrorFault { return smithy.FaultUnknown }

func TestMappingReadFailureKinds(t *testing.T) {
	for _, test := range []struct {
		code string
		kind MappingReadKind
	}{
		{"NotFoundException", MappingNotFound},
		{"AccessDeniedException", MappingDenied},
		{"ThrottlingException", MappingReadError},
	} {
		t.Run(test.code, func(t *testing.T) {
			fake := &mappingAPIFake{domainErr: apiError{code: test.code}}
			_, err := readDomainMappings(context.Background(), fake, "api.dev.example")
			var failure *MappingReadFailure
			if !errors.As(err, &failure) || failure.Kind != test.kind {
				t.Fatalf("error = %#v, want kind %q", err, test.kind)
			}
		})
	}
}
