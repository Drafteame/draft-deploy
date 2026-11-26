//go:build parity

package parity

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"
	"github.com/aws/smithy-go/middleware"
)

func TestParityGuardRefusesForeignFunctions(t *testing.T) {
	g := newGuard(false, "us-east-2", "123456789012")
	own := Prefix + "abcd1234-x"
	g.register(own)
	cases := []struct {
		op     string
		params any
		ok     bool
	}{
		{"DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String(own)}, true},
		{"TagResource", &lambda.TagResourceInput{Resource: aws.String("arn:aws:lambda:us-east-2:123456789012:function:" + own)}, true},
		{"TagResource", &lambda.TagResourceInput{Resource: aws.String("arn:aws:lambda:us-east-2:999999999999:function:" + own)}, false}, // other account
		{"TagResource", &lambda.TagResourceInput{Resource: aws.String("arn:aws:lambda:eu-west-1:123456789012:function:" + own)}, false}, // other region
		{"TagResource", &lambda.TagResourceInput{Resource: aws.String("arn:aws:s3:us-east-2:123456789012:function:" + own)}, false},     // other service
		{"DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String(strings.ToUpper(own))}, false},                          // prefix is case sensitive
		{"ListEventSourceMappings", &lambda.ListFunctionsInput{}, false},
		{"GetAccountSettings", &lambda.ListFunctionsInput{}, false},
		{"DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String("api-prod-users")}, false},
		{"DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String(Prefix + "other-run")}, false},
		{"UpdateFunctionCode", &lambda.UpdateFunctionCodeInput{FunctionName: aws.String("arn:aws:lambda:us-east-2:1:function:svc")}, false},
		{"DeleteFunction", &lambda.DeleteFunctionInput{}, false},
		{"ListFunctions", &lambda.ListFunctionsInput{}, false},
		{"DeleteLayerVersion", &lambda.DeleteFunctionInput{FunctionName: aws.String(own)}, false},
	}
	for _, c := range cases {
		err := g.check(c.op, c.params)
		if (err == nil) != c.ok {
			t.Errorf("%s: ok=%v err=%v", c.op, c.ok, err)
		}
	}
	s := newGuard(true, "us-east-2", "123456789012")
	if err := s.check("ListFunctions", &lambda.ListFunctionsInput{}); err != nil {
		t.Errorf("sweep ListFunctions: %v", err)
	}
	if err := s.check("DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String("api-prod-users")}); err == nil {
		t.Error("sweep must still refuse names without the prefix")
	}
}

func TestParityAWSHalfIsOptIn(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if _, err := loadAWSEnv(env(nil), nil); err == nil || !strings.Contains(err.Error(), envEnable) {
		t.Fatalf("nothing set must fail naming %s: %v", envEnable, err)
	}
	good := map[string]string{
		envEnable: "1", "AWS_PROFILE": "dev-sandbox", "AWS_REGION": "us-east-2",
		envRole: "arn:aws:iam::123456789012:role/parity", envAccount: "123456789012",
	}
	if _, err := loadAWSEnv(env(good), nil); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for k, v := range map[string]string{"AWS_PROFILE": "", envRole: "", envAccount: "", "AWS_REGION": ""} {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		if _, err := loadAWSEnv(env(m), keysOf(m)); err == nil {
			t.Errorf("missing %s must fail", k)
		}
	}
	for name, mod := range map[string]map[string]string{
		"prod profile":  {"AWS_PROFILE": "platform-prod"},
		"static keys":   {"AWS_ACCESS_KEY_ID": "AKIA"},
		"other account": {envAccount: "999999999999"},
		"enable=true":   {envEnable: "true"},
	} {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		for a, b := range mod {
			m[a] = b
		}
		if _, err := loadAWSEnv(env(m), keysOf(m)); err == nil {
			t.Errorf("%s must fail", name)
		}
	}
}

func TestParityErrInfo(t *testing.T) {
	var apiErr smithy.APIError = &types.ResourceConflictException{}
	wrapped := &smithy.OperationError{ServiceID: "Lambda", OperationName: "X", Err: apiErr}
	for _, err := range []error{apiErr, fmt.Errorf("w: %w", wrapped)} {
		if code, status := errInfo(err); code != "ResourceConflictException" || status != 409 {
			t.Errorf("got %s/%d", code, status)
		}
	}
	if code, _ := errInfo(errNotModeled); code != "NOT_MODELED" {
		t.Error(code)
	}
	if code, _ := errInfo(nil); code != "ok" {
		t.Error(code)
	}
}

func keysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestParityRejectsUnsafeEnvironment(t *testing.T) {
	good := map[string]string{
		envEnable: "1", "AWS_PROFILE": "dev-sandbox", "AWS_REGION": "us-east-2",
		envRole: "arn:aws:iam::123456789012:role/parity", envAccount: "123456789012",
	}
	with := func(mod map[string]string) error {
		m := map[string]string{}
		for k, v := range good {
			m[k] = v
		}
		for k, v := range mod {
			m[k] = v
		}
		_, err := loadAWSEnv(func(k string) string { return m[k] }, keysOf(m))
		return err
	}
	if err := with(nil); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for name, mod := range map[string]map[string]string{
		"default profile":     {"AWS_PROFILE": "default"},
		"Default profile":     {"AWS_PROFILE": "Default"},
		"prod profile":        {"AWS_PROFILE": "platform-PROD"},
		"web identity":        {"AWS_WEB_IDENTITY_TOKEN_FILE": "/tmp/token"},
		"AWS_ROLE_ARN":        {"AWS_ROLE_ARN": "arn:aws:iam::1:role/x"},
		"session token":       {"AWS_SESSION_TOKEN": "x"},
		"short account":       {envAccount: "12345", envRole: "arn:aws:iam::12345:role/parity"},
		"non-digit account":   {envAccount: "12345678901a", envRole: "arn:aws:iam::12345678901a:role/parity"},
		"prod role":           {envRole: "arn:aws:iam::123456789012:role/prod-exec"},
		"denied account":      {envDeny: "111111111111, 123456789012"},
		"role in denied acct": {envDeny: "123456789012"},
		"endpoint url":        {"AWS_ENDPOINT_URL": "http://localhost:4566"},
		"endpoint url sts":    {"AWS_ENDPOINT_URL_STS": "http://localhost:4566"},
		"endpoint url lambda": {"AWS_ENDPOINT_URL_LAMBDA": "http://localhost:4566"},
		"config file":         {"AWS_CONFIG_FILE": "/tmp/c"},
		"credentials file":    {"AWS_SHARED_CREDENTIALS_FILE": "/tmp/c"},
		"container full":      {"AWS_CONTAINER_CREDENTIALS_FULL_URI": "http://x"},
		"container relative":  {"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "/x"},
		"ca bundle":           {"AWS_CA_BUNDLE": "/tmp/ca"},
		"fips":                {"AWS_USE_FIPS_ENDPOINT": "true"},
		"dualstack":           {"AWS_USE_DUALSTACK_ENDPOINT": "true"},
	} {
		if err := with(mod); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
	if err := with(map[string]string{envDeny: "111111111111"}); err != nil {
		t.Errorf("a deny list that does not match must pass: %v", err)
	}
}

func TestParityRejectsUnsafeIdentity(t *testing.T) {
	env := &awsEnv{Account: "123456789012", Deny: []string{"555555555555"}}
	ok := "arn:aws:sts::123456789012:assumed-role/dev-admin/me"
	if err := checkIdentity(env, ok, "123456789012"); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string][2]string{
		"other account": {ok, "999999999999"},
		"prod arn":      {"arn:aws:sts::123456789012:assumed-role/Prod-Admin/me", "123456789012"},
		"denied":        {ok, "555555555555"},
	} {
		e := env
		if name == "denied" {
			e = &awsEnv{Account: "555555555555", Deny: []string{"555555555555"}}
		}
		if err := checkIdentity(e, c[0], c[1]); err == nil {
			t.Errorf("%s must be rejected", name)
		}
	}
}

func TestParityDeleteOnlyOwnTag(t *testing.T) {
	for name, c := range map[string]struct {
		tags  map[string]string
		sweep bool
		want  bool
	}{
		"this run":        {map[string]string{TagKey: "run1"}, false, true},
		"other run":       {map[string]string{TagKey: "run2"}, false, false},
		"no tag":          {nil, false, false},
		"sweep other run": {map[string]string{TagKey: "run2"}, true, true},
		"sweep no tag":    {map[string]string{"x": "y"}, true, false},
	} {
		if got := mayDelete(c.tags, "run1", c.sweep); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func obs(kv ...string) *Obs {
	o := &Obs{}
	for i := 0; i < len(kv); i += 2 {
		o.Rec(kv[i], kv[i+1])
	}
	return o
}

func TestParityKnownDivergenceMustPinTheFakeValue(t *testing.T) {
	base := Scenario{
		Name:      "s",
		Expect:    map[string]Expectation{"a": ex("Pending")},
		KnownFake: map[string]Known{"a": {FakeVal: "Active", Reason: "r"}},
	}
	if _, problems, _ := compare(base, obs("a", "Active"), nil); len(problems) != 0 {
		t.Fatalf("declared divergence must pass: %v", problems)
	}
	if _, problems, _ := compare(base, obs("a", "Zzz"), nil); len(problems) == 0 {
		t.Errorf("a fake value other than the declared one must fail: %v", problems)
	}
	if _, problems, _ := compare(base, obs("a", "Pending"), nil); len(problems) != 1 {
		t.Errorf("a divergence that disappeared must fail (stale declaration): %v", problems)
	}
	if _, problems, _ := compare(base, obs("a", "Active"), obs("a", "Active")); len(problems) != 1 {
		t.Errorf("fake and AWS agree: the declaration is stale: %v", problems)
	}
	if _, problems, _ := compare(base, obs("a", "Active"), obs("a", "Pending")); len(problems) != 0 {
		t.Errorf("declared and confirmed against AWS must pass: %v", problems)
	}
	undeclared := Scenario{Name: "s", Expect: map[string]Expectation{"a": ex("Pending")}}
	if _, problems, _ := compare(undeclared, obs("a", "Active"), nil); len(problems) != 1 {
		t.Errorf("an undeclared divergence must fail: %v", problems)
	}
	if _, problems, _ := compare(undeclared, obs("a", "Active"), obs("a", "Pending")); len(problems) != 1 {
		t.Errorf("an undeclared fake-vs-AWS divergence must fail: %v", problems)
	}
}

func TestParityNotModeledIsPerStep(t *testing.T) {
	sc := Scenario{Name: "s", NotModeled: []string{"add", "remove"}, Expect: map[string]Expectation{"add.err": ex("ok"), "add.http": ex("409"), "remove.err": ex("ok")}}
	if _, problems, _ := compare(sc, obs("add.err", "NOT_MODELED", "remove.err", "NOT_MODELED"), nil); len(problems) != 0 {
		t.Fatalf("gap must pass: %v", problems)
	}
	// The fake models AddPermission but not RemovePermission: the scenario must fail.
	if _, problems, _ := compare(sc, obs("add.err", "ok", "remove.err", "NOT_MODELED"), nil); len(problems) == 0 {
		t.Error("the fake now models a declared step: it must fail until that step is removed from NotModeled")
	}
	// A missing key of a step that is not declared is not a known gap.
	if _, problems, _ := compare(Scenario{Name: "s", NotModeled: []string{"add"}}, obs("x.err", "ok"), obs("x.err", "ok", "other.err", "ok")); len(problems) == 0 {
		t.Error("a key missing in the fake outside the declared steps must be a new divergence")
	}
}

// stubHTTP counts the requests that actually leave the SDK.
type stubHTTP struct{ calls int }

func (s *stubHTTP) Do(r *http.Request) (*http.Response, error) {
	s.calls++
	return &http.Response{StatusCode: 404, Header: http.Header{"X-Amzn-Errortype": {"ResourceNotFoundException"}}, Body: io.NopCloser(strings.NewReader(`{"Message":"stub"}`)), Request: r}, nil
}

// The real wiring: a real SDK client with the guard as API option and a stub
// HTTP client. Nothing leaves the process; the stub proves what would have.
func TestParityGuardIsWiredIntoTheSDKClient(t *testing.T) {
	g := newGuard(false, "us-east-2", "123456789012")
	own := Prefix + "abcd1234-x"
	g.register(own)
	stub := &stubHTTP{}
	cl := lambda.New(lambda.Options{
		Region: "us-east-2", Credentials: aws.AnonymousCredentials{}, HTTPClient: stub,
		RetryMaxAttempts: 1, APIOptions: []func(*middleware.Stack) error{g.apiOption},
	})
	ctx := context.Background()
	refused := map[string]func() error{
		"foreign name": func() error {
			_, e := cl.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String("api-prod-users")})
			return e
		},
		"foreign get": func() error {
			_, e := cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String("api-prod-users")})
			return e
		},
		"name:qualifier": func() error {
			_, e := cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String("api-prod-users:live")})
			return e
		},
		"partial ARN": func() error {
			_, e := cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String("123456789012:function:" + own)})
			return e
		},
		"other account ARN": func() error {
			_, e := cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String("arn:aws:lambda:us-east-2:999999999999:function:" + own)})
			return e
		},
		"event source mapping": func() error {
			_, e := cl.ListEventSourceMappings(ctx, &lambda.ListEventSourceMappingsInput{})
			return e
		},
		"account settings": func() error { _, e := cl.GetAccountSettings(ctx, &lambda.GetAccountSettingsInput{}); return e },
		"list functions":   func() error { _, e := cl.ListFunctions(ctx, &lambda.ListFunctionsInput{}); return e },
		"unregistered prefix": func() error {
			_, e := cl.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(Prefix + "other-run")})
			return e
		},
	}
	for name, call := range refused {
		if err := call(); err == nil || !strings.Contains(err.Error(), "parity guard") {
			t.Errorf("%s: want a guard refusal, got %v", name, err)
		}
	}
	if stub.calls != 0 {
		t.Fatalf("%d request(s) left the SDK for refused calls", stub.calls)
	}
	// An owned function does reach the HTTP layer (so the guard is not just failing everything).
	if _, err := cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(own)}); err == nil || stub.calls != 1 {
		t.Errorf("owned call: err=%v calls=%d, want a stubbed 404 and exactly one request", err, stub.calls)
	}
}
