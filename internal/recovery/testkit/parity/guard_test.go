//go:build parity

package parity

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"
)

func TestParityGuardRefusesForeignFunctions(t *testing.T) {
	g := newGuard(false)
	own := Prefix + "abcd1234-x"
	g.register(own)
	cases := []struct {
		op     string
		params any
		ok     bool
	}{
		{"DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String(own)}, true},
		{"TagResource", &lambda.TagResourceInput{Resource: aws.String("arn:aws:lambda:us-east-2:123456789012:function:" + own)}, true},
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
	s := newGuard(true)
	if err := s.check("ListFunctions", &lambda.ListFunctionsInput{}); err != nil {
		t.Errorf("sweep ListFunctions: %v", err)
	}
	if err := s.check("DeleteFunction", &lambda.DeleteFunctionInput{FunctionName: aws.String("api-prod-users")}); err == nil {
		t.Error("sweep must still refuse names without the prefix")
	}
}

func TestParityAWSHalfIsOptIn(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if _, err := loadAWSEnv(env(nil)); err == nil || !strings.Contains(err.Error(), envEnable) {
		t.Fatalf("nothing set must fail naming %s: %v", envEnable, err)
	}
	good := map[string]string{
		envEnable: "1", "AWS_PROFILE": "dev-sandbox", "AWS_REGION": "us-east-2",
		envRole: "arn:aws:iam::123456789012:role/parity", envAccount: "123456789012",
	}
	if _, err := loadAWSEnv(env(good)); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for k, v := range map[string]string{"AWS_PROFILE": "", envRole: "", envAccount: "", "AWS_REGION": ""} {
		m := map[string]string{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		if _, err := loadAWSEnv(env(m)); err == nil {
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
		if _, err := loadAWSEnv(env(m)); err == nil {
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

func TestParityKnownPatterns(t *testing.T) {
	sc := Scenario{KnownFake: map[string]string{"x.*": "r", "exact": "e"}}
	for k, want := range map[string]bool{"x.err": true, "exact": true, "exactly": false, "y.err": false} {
		if _, ok := known(sc, k); ok != want {
			t.Errorf("known(%q)=%v", k, ok)
		}
	}
}
