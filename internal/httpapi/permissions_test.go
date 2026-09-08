package httpapi

import (
	"context"
	"testing"
)

type permissionFake struct {
	policy []byte
	adds   int
	err    error
}

func (f *permissionFake) GetAliasPolicy(context.Context, string, string) ([]byte, error) {
	return f.policy, f.err
}
func (f *permissionFake) AddAPIGatewayPermission(context.Context, string, string, string, string) error {
	f.adds++
	return f.err
}

func TestEnsureLambdaPermissionIsIdempotent(t *testing.T) {
	fake := &permissionFake{policy: []byte(`{"Statement":[{"Sid":"unrelated","Action":"s3:GetObject"}]}`)}
	for i := 0; i < 2; i++ {
		if err := EnsureLambdaPermission(context.Background(), fake, "fn", "live", "api-1"); err != nil {
			t.Fatal(err)
		}
		// The fake does not persist writes; the second call models a policy read
		// containing the permission in the next reconciliation.
		fake.policy = []byte(`{"Statement":[{"Sid":"draft-deploy-httpapi-api-1","Action":"lambda:InvokeFunction","Principal":{"Service":"apigateway.amazonaws.com"},"Resource":"arn:aws:lambda:us-east-2:123:function:fn:live","Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:execute-api:*:*:api-1/*/*"}}}]}`)
	}
	if fake.adds != 1 {
		t.Fatalf("adds = %d, want 1", fake.adds)
	}
}

func TestEnsureLambdaPermissionRejectsIncompatibleStatement(t *testing.T) {
	fake := &permissionFake{policy: []byte(`{"Statement":[{"Sid":"draft-deploy-httpapi-api-1","Action":"lambda:InvokeFunction","Principal":"apigateway.amazonaws.com"}]}`)}
	if err := EnsureLambdaPermission(context.Background(), fake, "fn", "live", "api-1"); err == nil {
		t.Fatal("expected incompatible permission error")
	}
}

func TestEnsureLambdaPermissionUsesConcreteAWSLocation(t *testing.T) {
	fake := &permissionFake{policy: []byte(`{"Statement":[{"Sid":"draft-deploy-httpapi-api-1","Action":"lambda:InvokeFunction","Principal":{"Service":"apigateway.amazonaws.com"},"Resource":"arn:aws:lambda:us-east-2:123:function:fn:live","Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:execute-api:us-east-2:123456789012:api-1/*/*"}}}]}`)}
	if err := EnsureLambdaPermission(context.Background(), fake, "fn", "live", "api-1", "us-east-2", "123456789012"); err != nil {
		t.Fatalf("concrete AWS location was not accepted: %v", err)
	}
	if fake.adds != 0 {
		t.Fatalf("adds = %d, want 0", fake.adds)
	}
}
