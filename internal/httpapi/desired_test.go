package httpapi

import (
	_ "embed"
	"encoding/json"
	"github.com/Drafteame/draft-deploy/internal/config"
	"strings"
	"testing"
)

//go:embed testdata/platform-test.json
var platformTestFixture []byte

func TestCompileRejectsDuplicateRoutes(t *testing.T) {
	service := &config.ServiceConfig{Name: "platform-test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{"one": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}}, "two": {Events: []map[string]any{{"httpApi": map[string]any{"path": "trace", "method": "get"}}}}}}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected duplicate route error")
	}
}

func TestCompileGeneratesImportableHTTPAPI(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "platform-test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::776658659836:role/test",
		HTTPAPI: &config.HTTPAPIConfig{},
		Functions: map[string]config.FunctionConfig{
			"tracehttp": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}},
		},
	}
	desired, err := Compile(service)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(desired.OpenAPI, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	if _, ok := doc["tags"]; ok {
		t.Fatal("OpenAPI must not contain API tags; those are reconciled separately")
	}
	if title := doc["info"].(map[string]any)["title"]; title != "dev-platform-test" {
		t.Errorf("OpenAPI title = %#v, want existing API name", title)
	}
	operation := doc["paths"].(map[string]any)["/trace"].(map[string]any)["get"].(map[string]any)
	integration := operation["x-amazon-apigateway-integration"].(map[string]any)
	for key, want := range map[string]any{
		"type": "aws_proxy", "payloadFormatVersion": "2.0", "httpMethod": "POST",
		"connectionType": "INTERNET", "timeoutInMillis": float64(30000),
	} {
		if got := integration[key]; got != want {
			t.Errorf("integration[%q] = %#v, want %#v", key, got, want)
		}
	}
	if got := operation["responses"].(map[string]any)["default"].(map[string]any)["description"]; got != "Default response for GET /trace" {
		t.Errorf("default response description = %#v", got)
	}
}

func TestCompilePreservesRootPath(t *testing.T) {
	service := &config.ServiceConfig{Name: "root", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{"handler": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/", "method": "GET"}}}}}}
	desired, err := Compile(service)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	if len(desired.Routes) != 1 || desired.Routes[0].Path != "/" {
		t.Fatalf("root route = %#v, want path /", desired.Routes)
	}
}

func TestCompileRejectsUnsupportedMethod(t *testing.T) {
	service := &config.ServiceConfig{Name: "test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{"handler": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "TRACE"}}}}}}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected unsupported method error")
	}
}

func TestCompileRejectsEquivalentPathParameters(t *testing.T) {
	service := &config.ServiceConfig{Name: "test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{
		"one": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/pets/{id}", "method": "GET"}}}},
		"two": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/pets/{name}", "method": "GET"}}}},
	}}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected ambiguous parameter route error")
	}
}

func TestCompileUsesConfiguredAlias(t *testing.T) {
	service := &config.ServiceConfig{Name: "test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", Alias: "stable", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{"handler": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}}}}
	desired, err := Compile(service)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(desired.Routes[0].FunctionARN, ":stable") {
		t.Fatalf("route target = %s", desired.Routes[0].FunctionARN)
	}
}

func TestCompileRejectsHTTPEventWithoutServiceConfig(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "platform-test", Stage: "dev", Region: "us-east-2",
		Functions: map[string]config.FunctionConfig{
			"trace": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}},
		},
	}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected missing service.httpApi error")
	}
}

func TestCompileCarriesHTTPAPIConfig(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "platform-test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test",
		HTTPAPI:   &config.HTTPAPIConfig{APIID: "api-123", CORS: map[string]any{"allowOrigins": []any{"*"}}},
		Functions: map[string]config.FunctionConfig{"trace": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}}},
	}
	desired, err := Compile(service)
	if err != nil {
		t.Fatal(err)
	}
	if desired.APIID != "api-123" || desired.CORS["allowOrigins"] == nil {
		t.Fatalf("config not carried: %+v", desired)
	}
}

func TestCompileDefaultsHTTPAPIStageToDefault(t *testing.T) {
	service := &config.ServiceConfig{Name: "orders", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{}, Functions: map[string]config.FunctionConfig{"trace": {Events: []map[string]any{{"httpApi": map[string]any{"path": "/trace", "method": "GET"}}}}}}
	desired, err := Compile(service)
	if err != nil || desired.Stage != "$default" {
		t.Fatalf("desired=%+v err=%v", desired, err)
	}
}

func TestCompileUsesOwnedAPIIdentityAndAllowsMappingWithoutID(t *testing.T) {
	service := &config.ServiceConfig{Name: "orders", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{DomainName: "api.dev.example", MappingKey: "orders"}, Resources: &config.ResourcesConfig{HTTPAPI: &config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "http"}}}
	desired, err := Compile(service)
	if err != nil || desired.Name != "orders-dev-http" || desired.Mapping == nil || desired.Mapping.APIID != "" || desired.Stage != "$default" {
		t.Fatalf("desired=%+v err=%v", desired, err)
	}
}

func TestCompileRejectsUnsupportedHTTPStage(t *testing.T) {
	service := &config.ServiceConfig{Name: "orders", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: &config.HTTPAPIConfig{Stage: "dev"}}
	if _, err := Compile(service); err == nil || !strings.Contains(err.Error(), "only $default") {
		t.Fatalf("err=%v, want unsupported stage error", err)
	}
}

func TestCompileCarriesAPIMappingAndBasePathFallback(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "platform-test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test",
		HTTPAPI: &config.HTTPAPIConfig{APIID: "api-123", DomainName: "api.dev.example", BasePath: "platform-test", Stage: "$default"},
	}
	desired, err := Compile(service)
	if err != nil {
		t.Fatal(err)
	}
	if desired.Mapping == nil || desired.Mapping.Key != "platform-test" || desired.Mapping.Stage != "$default" {
		t.Fatalf("mapping = %#v", desired.Mapping)
	}
}

func TestCompileRejectsAmbiguousMappingKeys(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test",
		HTTPAPI: &config.HTTPAPIConfig{APIID: "api-123", DomainName: "api.dev.example", BasePath: "old", MappingKey: "new", Stage: "$default"},
	}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected conflicting basePath/mappingKey error")
	}
}

func TestCompileRejectsIncompleteAPIMapping(t *testing.T) {
	service := &config.ServiceConfig{
		Name: "test", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test",
		HTTPAPI: &config.HTTPAPIConfig{DomainName: "api.dev.example", MappingKey: "test"},
	}
	if _, err := Compile(service); err == nil {
		t.Fatal("expected incomplete mapping error")
	}
}

func TestPlatformTestFixtureMatchesConfigModel(t *testing.T) {
	service, err := config.Parse(platformTestFixture)
	if err != nil {
		t.Fatal(err)
	}
	desired, err := Compile(service)
	if err != nil {
		t.Fatal(err)
	}
	if desired.APIID != "api-test" || len(desired.Routes) != 1 || desired.Routes[0].Key != "GET /trace" {
		t.Fatalf("unexpected fixture desired state: %+v", desired)
	}
}

// The routes of a function the stage disables are not compiled, so the API definition holds none of them.
func TestCompileOmitsRoutesOfFunctionsDisabledForTheStage(t *testing.T) {
	raw := `{"stage":"%s","name":"svc","region":"us-east-2","role":"arn:aws:iam::123:role/test","alias":"live","httpApi":{},"functions":{
		"tracehttp":{"events":[{"httpApi":{"path":"/trace","method":"GET"}}]},
		"valkeyload":{"enabled":{"dev":true,"prod":false},"events":[{"httpApi":{"path":"/valkey","method":"POST"}}]}}}`
	routes := func(stage string) []string {
		svc, err := config.Parse([]byte(strings.ReplaceAll(raw, "%s", stage)))
		if err != nil {
			t.Fatal(err)
		}
		d, err := Compile(svc)
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for _, r := range d.Routes {
			keys = append(keys, r.Key)
		}
		return keys
	}
	if got := routes("dev"); len(got) != 2 {
		t.Fatalf("dev routes = %v", got)
	}
	if got := routes("prod"); len(got) != 1 || got[0] != "GET /trace" {
		t.Fatalf("prod routes = %v", got)
	}
}

func TestCompileMarksAnAPIGivenByIDAsAdopted(t *testing.T) {
	base := func(api *config.HTTPAPIConfig, resources *config.ResourcesConfig) *config.ServiceConfig {
		return &config.ServiceConfig{Name: "orders", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::123:role/test", HTTPAPI: api, Resources: resources}
	}
	tests := []struct {
		name    string
		service *config.ServiceConfig
		want    bool
	}{
		{"apiId in the config", base(&config.HTTPAPIConfig{APIID: "abc123"}, nil), true},
		{"name only", base(&config.HTTPAPIConfig{}, nil), false},
		{"API owned by draft-deploy", base(&config.HTTPAPIConfig{}, &config.ResourcesConfig{HTTPAPI: &config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "http"}}), false},
	}
	for _, tt := range tests {
		desired, err := Compile(tt.service)
		if err != nil || desired.Adopted != tt.want {
			t.Fatalf("%s: adopted=%v err=%v, want %v", tt.name, desired.Adopted, err, tt.want)
		}
	}
}

func anyMethodService(events ...map[string]any) *config.ServiceConfig {
	return &config.ServiceConfig{
		Name: "any-probe", Stage: "dev", Region: "us-east-2", Role: "arn:aws:iam::776658659836:role/test",
		HTTPAPI: &config.HTTPAPIConfig{},
		Functions: map[string]config.FunctionConfig{
			"catchall": {Events: events},
		},
	}
}

func compiledPaths(t *testing.T, service *config.ServiceConfig) (Desired, map[string]map[string]any) {
	t.Helper()
	desired, err := Compile(service)
	if err != nil {
		t.Fatalf("Compile() error = %v", err)
	}
	var doc struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(desired.OpenAPI, &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	return desired, doc.Paths
}

// An ANY route is declared with the x-amazon-apigateway-any-method extension;
// `any` is not an OpenAPI operation and must never be emitted.
func TestCompileEmitsAnyRouteAsAmazonAnyMethodExtension(t *testing.T) {
	_, paths := compiledPaths(t, anyMethodService(map[string]any{"httpApi": map[string]any{"path": "/x", "method": "ANY"}}))
	item := paths["/x"]
	if _, bad := item["any"]; bad {
		t.Fatalf("path item must not contain an `any` operation: %v", item)
	}
	if len(item) != 1 {
		t.Fatalf("path item = %v, want only the any-method extension", item)
	}
	operation, ok := item["x-amazon-apigateway-any-method"].(map[string]any)
	if !ok {
		t.Fatalf("path item = %v, want x-amazon-apigateway-any-method", item)
	}
	integration := operation["x-amazon-apigateway-integration"].(map[string]any)
	if integration["type"] != "aws_proxy" || integration["payloadFormatVersion"] != "2.0" {
		t.Errorf("integration = %v", integration)
	}
	if got := operation["responses"].(map[string]any)["default"].(map[string]any)["description"]; got != "Default response for ANY /x" {
		t.Errorf("default response description = %#v", got)
	}
}

// ANY next to a specific method on the same path: both are declared. API
// Gateway routes a request to the most specific route, so GET /x keeps going to
// its own integration and every other method falls to ANY /x.
func TestCompileDeclaresAnyNextToSpecificMethodOnTheSamePath(t *testing.T) {
	_, paths := compiledPaths(t, anyMethodService(
		map[string]any{"httpApi": map[string]any{"path": "/x", "method": "ANY"}},
		map[string]any{"httpApi": map[string]any{"path": "/x", "method": "GET"}},
	))
	item := paths["/x"]
	if _, ok := item["get"]; !ok {
		t.Errorf("path item = %v, want get", item)
	}
	if _, ok := item["x-amazon-apigateway-any-method"]; !ok {
		t.Errorf("path item = %v, want x-amazon-apigateway-any-method", item)
	}
	if len(item) != 2 {
		t.Errorf("path item = %v, want exactly get and the extension", item)
	}
}

// Documents of services without ANY routes are byte for byte what they were
// before ANY was supported: the lowercase operation name is unchanged.
func TestCompileKeepsLowercaseOperationsForOtherMethods(t *testing.T) {
	service := anyMethodService()
	service.Functions = map[string]config.FunctionConfig{}
	for i, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"} {
		service.Functions["fn"+method] = config.FunctionConfig{Events: []map[string]any{{"httpApi": map[string]any{"path": "/m" + string(rune('a'+i)), "method": method}}}}
	}
	desired, paths := compiledPaths(t, service)
	for i, method := range []string{"get", "post", "put", "patch", "delete", "head", "options"} {
		path := "/m" + string(rune('a'+i))
		if _, ok := paths[path][method]; !ok || len(paths[path]) != 1 {
			t.Errorf("%s = %v, want only %q", path, paths[path], method)
		}
	}
	if strings.Contains(string(desired.OpenAPI), "x-amazon-apigateway-any-method") {
		t.Error("document without ANY routes must not carry the any-method extension")
	}
	want := `"/ma":{"get":{"responses":{"default":{"description":"Default response for GET /ma"}},"x-amazon-apigateway-integration":{`
	if !strings.Contains(string(desired.OpenAPI), want) {
		t.Errorf("GET operation serialization changed:\n%s", desired.OpenAPI)
	}
}
