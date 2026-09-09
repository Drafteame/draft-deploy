package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

const apiGatewayPrincipal = "apigateway.amazonaws.com"

func permissionStatementID(apiID string) string {
	return "draft-deploy-httpapi-" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' {
			return r
		}
		return '-'
	}, apiID)
}

// EnsureLambdaPermission preserves unrelated statements and only adds the
// controller's deterministic API Gateway invoke permission when needed.
func EnsureLambdaPermission(ctx context.Context, client LambdaPermissions, functionName, alias, apiID string, location ...string) error {
	policy, err := client.GetAliasPolicy(ctx, functionName, alias)
	if err != nil {
		return fmt.Errorf("reading policy for %s:%s: %w", functionName, alias, err)
	}
	statements, err := policyStatements(policy)
	if err != nil {
		return fmt.Errorf("parsing policy for %s:%s: %w", functionName, alias, err)
	}
	region, account := "", ""
	if len(location) > 0 {
		region = location[0]
	}
	if len(location) > 1 {
		account = location[1]
	}
	wantSource := "arn:aws:execute-api:*:*:" + apiID + "/*/*"
	if region != "" && account != "" {
		wantSource = "arn:aws:execute-api:" + region + ":" + account + ":" + apiID + "/*/*"
	}
	wantID := permissionStatementID(apiID)
	for _, statement := range statements {
		if fmt.Sprint(statement["Sid"]) == wantID {
			if permissionMatches(statement, functionName, alias, wantSource) {
				return nil
			}
			return fmt.Errorf("permission %s exists but is incompatible", wantID)
		}
		if permissionMatches(statement, functionName, alias, wantSource) {
			return nil
		}
	}
	if err := client.AddAPIGatewayPermission(ctx, functionName, alias, apiID, wantID); err != nil {
		return fmt.Errorf("adding permission %s: %w", wantID, err)
	}
	return nil
}

func policyStatements(data []byte) ([]map[string]any, error) {
	var document struct {
		Statement json.RawMessage `json:"Statement"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, err
	}
	var list []map[string]any
	if err := json.Unmarshal(document.Statement, &list); err == nil {
		return list, nil
	}
	var one map[string]any
	if err := json.Unmarshal(document.Statement, &one); err != nil {
		return nil, err
	}
	return []map[string]any{one}, nil
}

func permissionMatches(statement map[string]any, functionName, alias, sourceArn string) bool {
	if principalService(statement["Principal"]) != apiGatewayPrincipal || statement["Action"] != "lambda:InvokeFunction" {
		return false
	}
	resource, _ := statement["Resource"].(string)
	if !strings.HasSuffix(resource, ":function:"+functionName+":"+alias) {
		return false
	}
	condition, _ := statement["Condition"].(map[string]any)
	arnLike, _ := condition["ArnLike"].(map[string]any)
	return arnLike["AWS:SourceArn"] == sourceArn
}

func principalService(value any) string {
	switch principal := value.(type) {
	case string:
		return principal
	case map[string]any:
		service, _ := principal["Service"].(string)
		return service
	default:
		return ""
	}
}
