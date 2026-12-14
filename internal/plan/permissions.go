package plan

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/httpapi"
)

// CompareHTTPPermissions compares the API Gateway invoke permission of each
// function. It returns the changes, the warnings and the permissions that
// already allow the API.
func CompareHTTPPermissions(desired httpapi.Desired, policies map[string][]byte) ([]Change, []Warning, []ResourceIdentity) {
	seen := map[string]bool{}
	var changes []Change
	var unchanged []ResourceIdentity
	for _, route := range desired.Routes {
		key := route.FunctionName + ":" + strings.TrimPrefix(route.FunctionARN, "arn:aws:lambda:")
		if seen[key] {
			continue
		}
		seen[key] = true
		id := ResourceIdentity{Type: "HTTP permission", Name: route.FunctionName + ":" + desired.Stage + " " + route.Key}
		policy, ok := policies[route.FunctionName]
		if !ok {
			changes = append(changes, Change{Resource: id, Action: Create})
			continue
		}
		if !equivalentPermission(policy, route.FunctionARN, desired) {
			changes = append(changes, Change{Resource: id, Action: Create})
		} else {
			unchanged = append(unchanged, id)
		}
	}
	return changes, nil, unchanged
}

func equivalentPermission(data []byte, functionARN string, desired httpapi.Desired) bool {
	var policy struct {
		Statement []struct {
			Action    any `json:"Action"`
			Principal any `json:"Principal"`
			Resource  any `json:"Resource"`
			Condition struct {
				ArnLike   map[string]any `json:"ArnLike"`
				ArnEquals map[string]any `json:"ArnEquals"`
			} `json:"Condition"`
		} `json:"Statement"`
	}
	if json.Unmarshal(data, &policy) != nil {
		return false
	}
	for _, statement := range policy.Statement {
		if !containsString(statement.Action, "lambda:InvokeFunction") || !principalIsAPI(statement.Principal) || !containsString(statement.Resource, functionARN) {
			continue
		}
		for _, condition := range []map[string]any{statement.Condition.ArnLike, statement.Condition.ArnEquals} {
			if source, ok := condition["AWS:SourceArn"]; ok && sourceMatches(source, desired) {
				return true
			}
		}
	}
	return false
}

func containsString(value any, expected string) bool {
	switch v := value.(type) {
	case string:
		return v == expected
	case []any:
		for _, item := range v {
			if containsString(item, expected) {
				return true
			}
		}
	}
	return false
}
func principalIsAPI(value any) bool {
	if s, ok := value.(string); ok {
		return s == "apigateway.amazonaws.com"
	}
	if m, ok := value.(map[string]any); ok {
		return containsString(m["Service"], "apigateway.amazonaws.com")
	}
	return false
}
func sourceMatches(value any, desired httpapi.Desired) bool {
	s, ok := value.(string)
	if !ok {
		return false
	}
	expected := "arn:aws:execute-api:" + desired.Region + ":" + desired.AccountID + ":" + desired.APIID + "/*/*"
	return s == expected || s == "arn:aws:execute-api:*:*:"+desired.APIID+"/*/*"
}

func permissionError(function string, err error) ReadError {
	return ReadError{Resource: &ResourceIdentity{Type: "HTTP permission", Name: function}, Operation: "Lambda alias policy", Err: fmt.Errorf("%w", err)}
}
