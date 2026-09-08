package plan

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

func TestCompareHTTPPermissionsIgnoresSid(t *testing.T) {
	desired := httpapi.Desired{APIID: "api", AccountID: "123", Region: "us-east-2", Stage: "dev", Routes: []httpapi.Route{{Key: "GET /x", FunctionName: "fn", FunctionARN: "arn:aws:lambda:us-east-2:123:function:fn:live"}}}
	policy := []byte(`{"Statement":[{"Sid":"unrelated-id","Action":"lambda:InvokeFunction","Principal":{"Service":"apigateway.amazonaws.com"},"Resource":"arn:aws:lambda:us-east-2:123:function:fn:live","Condition":{"ArnLike":{"AWS:SourceArn":"arn:aws:execute-api:*:*:api/*/*"}}}]}`)
	changes, _ := CompareHTTPPermissions(desired, map[string][]byte{"fn": policy})
	if len(changes) != 0 {
		t.Fatalf("equivalent permission produced changes: %v", changes)
	}
}
