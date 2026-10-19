package deploy

import (
	"context"
	"errors"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

type fakeKeySSM struct {
	values map[string]string
	calls  int
}

func (f *fakeKeySSM) GetParameters(_ context.Context, in *ssm.GetParametersInput, _ ...func(*ssm.Options)) (*ssm.GetParametersOutput, error) {
	f.calls++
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

func TestEJSONKeyPrefersEnvironment(t *testing.T) {
	t.Setenv(ejsonKeyEnv, "from-env")
	client := &fakeKeySSM{values: map[string]string{"/service/ejson/dev/PRIVATE_KEY": "from-ssm"}}

	key, err := ejsonKey(context.Background(), client, "ssm:/service/ejson/dev/PRIVATE_KEY")
	if err != nil || key != "from-env" || client.calls != 0 {
		t.Fatalf("key=%q err=%v calls=%d, want the env key without reading SSM", key, err, client.calls)
	}
}

func TestEJSONKeyFallsBackToSSMReference(t *testing.T) {
	t.Setenv(ejsonKeyEnv, "")
	client := &fakeKeySSM{values: map[string]string{"/service/ejson/dev/PRIVATE_KEY": "from-ssm"}}

	key, err := ejsonKey(context.Background(), client, "ssm:/service/ejson/dev/PRIVATE_KEY")
	if err != nil || key != "from-ssm" {
		t.Fatalf("key=%q err=%v, want the SSM key", key, err)
	}
}

func TestEJSONKeyFailsWithoutSource(t *testing.T) {
	t.Setenv(ejsonKeyEnv, "")

	if _, err := ejsonKey(context.Background(), &fakeKeySSM{}, ""); err == nil {
		t.Fatal("ejsonKey() without EJSON_KEY or secrets.privateKey should fail")
	}
	if _, err := ejsonKey(context.Background(), &fakeKeySSM{}, "ssm:/missing"); err == nil {
		t.Fatal("ejsonKey() with a missing parameter should fail")
	}
	client := &fakeKeySSM{}
	if _, err := ejsonKey(context.Background(), client, "4f2a9c"); err == nil || client.calls != 0 {
		t.Fatalf("ejsonKey() with a literal key: err=%v calls=%d, want a rejection without reading SSM", err, client.calls)
	}
}

type failingStore struct{}

func (failingStore) Get(context.Context, string) (secrets.Secret, error) {
	return secrets.Secret{}, errors.New("unexpected call")
}
func (failingStore) Create(context.Context, string, map[string]any) error {
	return errors.New("unexpected call")
}
func (failingStore) Put(context.Context, string, map[string]any) (string, error) {
	return "", errors.New("unexpected call")
}

func TestSyncSecretsSkipsServicesWithoutSecrets(t *testing.T) {
	if synced, err := syncSecrets(context.Background(), failingStore{}, &fakeKeySSM{}, &config.ServiceConfig{Name: "bets", Stage: "dev"}, t.TempDir()); err != nil || synced != nil {
		t.Fatalf("syncSecrets() = %v, want no AWS call", err)
	}
}

func TestSecretsDefaults(t *testing.T) {
	svc := &config.ServiceConfig{Name: "bets", Stage: "dev", Secrets: &config.SecretsConfig{}}
	if svc.SecretsFile() != "secrets/dev.ejson" || svc.SecretsName() != "bets" {
		t.Fatalf("file=%q name=%q, want secrets/dev.ejson and bets", svc.SecretsFile(), svc.SecretsName())
	}
	svc.Secrets = &config.SecretsConfig{File: "config/prod.ejson", Name: "bets-prod"}
	if svc.SecretsFile() != "config/prod.ejson" || svc.SecretsName() != "bets-prod" {
		t.Fatalf("file=%q name=%q, want the configured values", svc.SecretsFile(), svc.SecretsName())
	}
}
