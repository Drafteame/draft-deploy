package aws

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
)

type fakeSSM struct {
	values map[string]string
	calls  [][]string
	err    error
}

func (f *fakeSSM) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	f.calls = append(f.calls, in.Names)
	if f.err != nil {
		return nil, f.err
	}
	if !awssdk.ToBool(in.WithDecryption) {
		return nil, errors.New("WithDecryption must be set")
	}
	out := &ssm.GetParametersOutput{}
	for _, name := range in.Names {
		value, ok := f.values[name]
		if !ok {
			out.InvalidParameters = append(out.InvalidParameters, name)
			continue
		}
		out.Parameters = append(out.Parameters, types.Parameter{Name: awssdk.String(name), Value: awssdk.String(value)})
	}
	return out, nil
}

func TestResolveSSMRefsResolvesServiceAndFunctionEnvs(t *testing.T) {
	client := &fakeSSM{values: map[string]string{"/dd/key": "dd-secret", "/db/pass": "db-secret"}}
	service := map[string]string{"DD_API_KEY": "ssm:/dd/key", "STAGE": "dev"}
	function := map[string]string{"DB_PASS": "ssm:/db/pass", "DD_API_KEY": "ssm:/dd/key"}

	if err := ResolveSSMRefs(context.Background(), client, service, function, nil); err != nil {
		t.Fatalf("ResolveSSMRefs() error = %v", err)
	}

	if service["DD_API_KEY"] != "dd-secret" || service["STAGE"] != "dev" {
		t.Fatalf("service env = %v", service)
	}
	if function["DB_PASS"] != "db-secret" || function["DD_API_KEY"] != "dd-secret" {
		t.Fatalf("function env = %v", function)
	}
	if len(client.calls) != 1 || strings.Join(client.calls[0], ",") != "/db/pass,/dd/key" {
		t.Fatalf("calls = %v, want one call with each distinct name once", client.calls)
	}
}

func TestResolveSSMRefsBatchesByTen(t *testing.T) {
	client := &fakeSSM{values: map[string]string{}}
	env := map[string]string{}
	for i := range 12 {
		name := fmt.Sprintf("/p/%02d", i)
		client.values[name] = "v"
		env[fmt.Sprintf("K%02d", i)] = ssmPrefix + name
	}

	if err := ResolveSSMRefs(context.Background(), client, env); err != nil {
		t.Fatalf("ResolveSSMRefs() error = %v", err)
	}
	if len(client.calls) != 2 || len(client.calls[0]) != 10 || len(client.calls[1]) != 2 {
		t.Fatalf("calls = %v, want batches of 10 and 2", client.calls)
	}
}

func TestResolveSSMRefsWithoutRefsSkipsSSM(t *testing.T) {
	client := &fakeSSM{}
	env := map[string]string{"STAGE": "dev"}

	if err := ResolveSSMRefs(context.Background(), client, env); err != nil {
		t.Fatalf("ResolveSSMRefs() error = %v", err)
	}
	if len(client.calls) != 0 {
		t.Fatalf("calls = %v, want none", client.calls)
	}
}

func TestResolveSSMRefsFailsOnInvalidParameter(t *testing.T) {
	client := &fakeSSM{values: map[string]string{"/ok": "v"}}
	env := map[string]string{"OK": "ssm:/ok", "MISSING": "ssm:/missing"}

	err := ResolveSSMRefs(context.Background(), client, env)
	if err == nil || !strings.Contains(err.Error(), "/missing") {
		t.Fatalf("ResolveSSMRefs() error = %v, want not-found error naming /missing", err)
	}
}

func TestResolveSSMRefsWrapsClientError(t *testing.T) {
	client := &fakeSSM{err: errors.New("throttled")}
	env := map[string]string{"K": "ssm:/p"}

	err := ResolveSSMRefs(context.Background(), client, env)
	if err == nil || !strings.Contains(err.Error(), "throttled") {
		t.Fatalf("ResolveSSMRefs() error = %v, want wrapped client error", err)
	}
}
