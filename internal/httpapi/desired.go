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
	APIID     string
	AccountID string
	Region    string
	Name      string
	Stage     string
	Owned     bool
	// Adopted is true when the config names an existing API by id (httpApi.apiId
	// or a resource ref) that draft-deploy does not own. Its live routes and
	// authorizers are not draft-deploy's, so the reimport guard applies.
	Adopted bool
	// AllowRouteRemoval (deploy --allow-route-removal --reason) lets the reimport
	// drop the live routes the PKL does not declare. Authorizers and routes with an
	// authorizationType other than NONE still block, always.
	AllowRouteRemoval bool
	// RoutesToRemove is what Preflight found that the reimport will drop, when
	// AllowRouteRemoval is set (for the log and the audit; not an input).
	RoutesToRemove []string
	// Owner says which deploy declared the live routes the PKL does not declare.
	// Preflight asks it once, and only when there are such routes and no
	// AllowRouteRemoval. Nil: nothing is removed without AllowRouteRemoval.
	Owner Owner
	// Resolved is Owner's answer for the routes Preflight found to drop. Nil: not asked.
	Resolved *Resolution
	// Preflighted is true once Preflight has checked this state against AWS, so the
	// recoverable steps take it as it is instead of checking it again.
	Preflighted bool
	AutoDeploy  bool
	Metrics     bool
	Routes      []Route
	CORS        map[string]any
	OpenAPI     []byte
	Hash        string
	Mapping     *MappingSpec
}

// MappingSpec identifies an API Gateway API mapping. DomainName is an
// existing custom domain; draft-deploy never manages its certificate or DNS.
type MappingSpec struct {
	DomainName string
	Key        string
	APIID      string
	Stage      string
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
	apiID := service.HTTPAPI.APIID
	apiName := service.Stage + "-" + service.Name
	owned := false
	if resource := service.Resources; resource != nil && resource.HTTPAPI != nil {
		if resource.HTTPAPI.Ref != "" {
			apiID = resource.HTTPAPI.Ref
		} else if resource.HTTPAPI.Name != "" {
			apiName = service.ResourceName(resource.HTTPAPI.Name)
			owned = true
		}
	}
	apiStage := service.HTTPAPI.Stage
	if apiStage == "" {
		apiStage = string(DefaultStage)
	}
	if apiStage != string(DefaultStage) {
		return Desired{}, fmt.Errorf("httpApi.stage %q is unsupported; only $default is supported", apiStage)
	}
	d := Desired{APIID: apiID, AccountID: account, Region: service.Region, Name: apiName, Stage: apiStage, Owned: owned, Adopted: apiID != "" && !owned, Metrics: service.HTTPAPI.Metrics, CORS: service.HTTPAPI.CORS}
	if service.HTTPAPI.DomainName != "" {
		key := service.HTTPAPI.EffectiveMappingKey()
		if service.HTTPAPI.MappingKey != "" && service.HTTPAPI.BasePath != "" && service.HTTPAPI.MappingKey != service.HTTPAPI.BasePath {
			return Desired{}, fmt.Errorf("httpApi.mappingKey and httpApi.basePath must match when both are set")
		}
		canCreateAPI := service.Resources != nil && service.Resources.HTTPAPI != nil && service.Resources.HTTPAPI.Ref == ""
		if (!canCreateAPI && apiID == "") || key == "" || apiStage == "" {
			return Desired{}, fmt.Errorf("httpApi domain mapping requires domainName, mappingKey (or basePath), and stage")
		}
		d.Mapping = &MappingSpec{DomainName: service.HTTPAPI.DomainName, Key: key, APIID: apiID, Stage: apiStage}
	}
	alias := service.Alias
	if alias == "" {
		alias = "live"
	}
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
			if err := validateRoute(method, path); err != nil {
				return Desired{}, fmt.Errorf("function %q: invalid httpApi route: %w", function, err)
			}
			canonical := method + " " + canonicalPath(path)
			key := method + " " + path
			if previous, exists := seen[canonical]; exists {
				return Desired{}, fmt.Errorf("duplicate HTTP API route %q declared by %q and %q", key, previous, function)
			}
			seen[canonical] = function
			name := service.FunctionAWSName(function)
			arn := fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s:%s", service.Region, account, name, alias)
			d.Routes = append(d.Routes, Route{Key: key, Method: method, Path: path, FunctionName: name, FunctionARN: arn})
		}
	}
	sort.Slice(d.Routes, func(i, j int) bool { return d.Routes[i].Key < d.Routes[j].Key })
	d.OpenAPI = openAPI(d, service.HTTPAPI.CORS, service.Region)
	sum := sha256.Sum256(d.OpenAPI)
	d.Hash = hex.EncodeToString(sum[:])
	return d, nil
}

type StageName string

const DefaultStage StageName = "$default"

var validMethods = map[string]bool{
	"GET": true, "POST": true, "PUT": true, "PATCH": true,
	"DELETE": true, "HEAD": true, "OPTIONS": true, "ANY": true,
}

func validateRoute(method, path string) error {
	if method == "" || path == "" {
		return fmt.Errorf("method and path are required")
	}
	if !validMethods[method] {
		return fmt.Errorf("unsupported method %q", method)
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("path must start with /")
	}
	for _, segment := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if strings.HasPrefix(segment, "{") || strings.HasSuffix(segment, "}") {
			if len(segment) < 3 || segment[0] != '{' || segment[len(segment)-1] != '}' || strings.ContainsAny(segment[1:len(segment)-1], "{}/") {
				return fmt.Errorf("invalid path parameter")
			}
		}
	}
	return nil
}

func canonicalPath(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if strings.HasPrefix(part, "{") && strings.HasSuffix(part, "}") {
			parts[i] = "{}"
		}
	}
	return strings.Join(parts, "/")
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

// anyMethodExtension is how an OpenAPI document declares the catch-all route
// `ANY /path` of an HTTP API. `any` is not an OpenAPI operation, so the
// document must carry the extension instead of a lowercase operation name.
const anyMethodExtension = "x-amazon-apigateway-any-method"

func operationName(method string) string {
	if method == "ANY" {
		return anyMethodExtension
	}
	return strings.ToLower(method)
}

func openAPI(d Desired, cors map[string]any, region string) []byte {
	paths := map[string]map[string]any{}
	for _, r := range d.Routes {
		if paths[r.Path] == nil {
			paths[r.Path] = map[string]any{}
		}
		paths[r.Path][operationName(r.Method)] = map[string]any{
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
