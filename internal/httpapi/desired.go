package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
)

type Route struct{ Key, Method, Path, FunctionName, FunctionARN string }
type Desired struct {
	APIID      string
	Name       string
	Stage      string
	AutoDeploy bool
	Routes     []Route
	CORS       map[string]any
	OpenAPI    []byte
	Hash       string
}

// Compile validates routes before AWS is touched and generates the normalized
// OpenAPI import document. Integrations always target the live Lambda alias.
func Compile(service *config.ServiceConfig) (Desired, error) {
	if service.HTTPAPI == nil {
		for function, cfg := range service.Functions {
			for _, event := range cfg.Events {
				if _, ok := event["httpApi"]; ok {
					return Desired{}, fmt.Errorf("function %q declares httpApi but service.httpApi is missing", function)
				}
			}
		}
		return Desired{}, nil
	}
	account, err := accountFromRole(service.Role)
	if err != nil {
		return Desired{}, err
	}
	// API Gateway uses info.title as the API name on ReimportApi. Keep the
	// existing stage-service convention rather than renaming adopted APIs.
	d := Desired{APIID: service.HTTPAPI.APIID, Name: service.Stage + "-" + service.Name, Stage: service.Stage, CORS: service.HTTPAPI.CORS}
	seen := map[string]string{}
	for function, cfg := range service.Functions {
		for _, event := range cfg.Events {
			raw, ok := event["httpApi"].(map[string]any)
			if !ok {
				continue
			}
			path, _ := raw["path"].(string)
			method, _ := raw["method"].(string)
			path = normalizePath(path)
			method = strings.ToUpper(strings.TrimSpace(method))
			key := method + " " + path
			if path == "" || method == "" {
				return Desired{}, fmt.Errorf("function %q: httpApi requires method and path", function)
			}
			if previous, exists := seen[key]; exists {
				return Desired{}, fmt.Errorf("duplicate HTTP API route %q declared by %q and %q", key, previous, function)
			}
			seen[key] = function
			name := service.FunctionAWSName(function)
			arn := fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s:live", service.Region, account, name)
			d.Routes = append(d.Routes, Route{Key: key, Method: method, Path: path, FunctionName: name, FunctionARN: arn})
		}
	}
	sort.Slice(d.Routes, func(i, j int) bool { return d.Routes[i].Key < d.Routes[j].Key })
	d.OpenAPI = openAPI(d, service.HTTPAPI.CORS, service.Region)
	sum := sha256.Sum256(d.OpenAPI)
	d.Hash = hex.EncodeToString(sum[:])
	return d, nil
}
func normalizePath(path string) string {
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if path != "/" {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}
func accountFromRole(role string) (string, error) {
	parts := strings.Split(role, ":")
	if len(parts) < 5 || parts[4] == "" {
		return "", fmt.Errorf("service role %q is not an ARN", role)
	}
	return parts[4], nil
}
func openAPI(d Desired, cors map[string]any, region string) []byte {
	paths := map[string]map[string]any{}
	for _, r := range d.Routes {
		if paths[r.Path] == nil {
			paths[r.Path] = map[string]any{}
		}
		paths[r.Path][strings.ToLower(r.Method)] = map[string]any{
			"responses": map[string]any{
				"default": map[string]any{
					"description": fmt.Sprintf("Default response for %s", r.Key),
				},
			},
			"x-amazon-apigateway-integration": map[string]any{
				"type":                 "aws_proxy",
				"payloadFormatVersion": "2.0",
				"httpMethod":           "POST",
				"connectionType":       "INTERNET",
				"timeoutInMillis":      30000,
				"uri":                  "arn:aws:apigateway:" + region + ":lambda:path/2015-03-31/functions/" + r.FunctionARN + "/invocations",
			},
		}
	}
	doc := map[string]any{"openapi": "3.0.1", "info": map[string]string{"title": d.Name, "version": "1"}, "paths": paths}
	if cors != nil {
		doc["x-amazon-apigateway-cors"] = cors
	}
	out, _ := json.Marshal(doc)
	return out
}
