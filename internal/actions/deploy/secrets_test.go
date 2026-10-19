package deploy

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Shopify/ejson"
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

func TestEJSONKeyTrimsSpaces(t *testing.T) {
	t.Setenv(ejsonKeyEnv, " from-env\n")
	if key, err := ejsonKey(context.Background(), &fakeKeySSM{}, ""); err != nil || key != "from-env" {
		t.Fatalf("key=%q err=%v, want the trimmed env key", key, err)
	}

	t.Setenv(ejsonKeyEnv, "")
	client := &fakeKeySSM{values: map[string]string{"/service/ejson/dev/PRIVATE_KEY": "from-ssm\n"}}
	if key, err := ejsonKey(context.Background(), client, "ssm:/service/ejson/dev/PRIVATE_KEY"); err != nil || key != "from-ssm" {
		t.Fatalf("key=%q err=%v, want the trimmed SSM key", key, err)
	}
}

// memStore is an in-memory secrets.Store holding one secret.
type memStore struct {
	values map[string]any
	puts   int
}

func (m *memStore) Get(context.Context, string) (secrets.Secret, error) {
	if m.values == nil {
		return secrets.Secret{}, secrets.ErrNotFound
	}
	return secrets.Secret{Values: m.values, Version: "current"}, nil
}

func (m *memStore) Create(_ context.Context, _ string, values map[string]any) error {
	m.values = values
	return nil
}

func (m *memStore) Put(_ context.Context, _ string, values map[string]any) (string, error) {
	m.puts++
	m.values = values
	return "next", nil
}

// serviceWithSecrets writes doc, encrypted, to the service's
// secrets/dev.ejson and sets EJSON_KEY to its private key.
func serviceWithSecrets(t *testing.T, doc string) (*config.ServiceConfig, string) {
	t.Helper()
	pub, priv, err := ejson.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	var encrypted bytes.Buffer
	plain := `{"_public_key":"` + pub + `"`
	if inner := strings.TrimSpace(doc[1 : len(doc)-1]); inner != "" {
		plain += "," + inner
	}
	if _, err := ejson.Encrypt(bytes.NewBufferString(plain+"}"), &encrypted); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secrets", "dev.ejson"), encrypted.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(ejsonKeyEnv, priv)
	return &config.ServiceConfig{Name: "bets", Stage: "dev", Secrets: &config.SecretsConfig{}}, dir
}

func TestSyncSecretsDeletesRemovedKeysOnlyOnPrune(t *testing.T) {
	svc, dir := serviceWithSecrets(t, `{"A":"new","B":"2"}`)
	store := &memStore{values: map[string]any{"A": "old", "STALE": "gone", "_MANUAL": "x"}}

	synced, err := syncSecrets(context.Background(), store, &fakeKeySSM{}, svc, dir)
	if err != nil {
		t.Fatal(err)
	}
	afterSync := map[string]any{"A": "new", "B": "2", "STALE": "gone", "_MANUAL": "x"}
	if !reflect.DeepEqual(store.values, afterSync) {
		t.Fatalf("secret after sync = %v, want %v", store.values, afterSync)
	}
	if err := synced.prune(context.Background()); err != nil {
		t.Fatal(err)
	}
	afterPrune := map[string]any{"A": "new", "B": "2", "_MANUAL": "x"}
	if !reflect.DeepEqual(store.values, afterPrune) {
		t.Fatalf("secret after prune = %v, want %v", store.values, afterPrune)
	}
}

func TestSyncSecretsRefusesFileWithoutKeys(t *testing.T) {
	svc, dir := serviceWithSecrets(t, `{}`)
	store := &memStore{values: map[string]any{"A": "1", "B": "2"}}

	_, err := syncSecrets(context.Background(), store, &fakeKeySSM{}, svc, dir)
	if err == nil || !strings.Contains(err.Error(), "secrets/dev.ejson has no keys, but secret bets has 2") || store.puts != 0 {
		t.Fatalf("err=%v puts=%d, want the empty file refused without a write", err, store.puts)
	}
}

func TestSyncSecretsFailsOnMissingFileWithoutCallingTheStore(t *testing.T) {
	t.Setenv(ejsonKeyEnv, "key")
	svc := &config.ServiceConfig{Name: "bets", Stage: "dev", Secrets: &config.SecretsConfig{}}

	_, err := syncSecrets(context.Background(), failingStore{}, &fakeKeySSM{}, svc, t.TempDir())
	if err == nil || strings.Contains(err.Error(), "unexpected call") {
		t.Fatalf("syncSecrets() = %v, want a file error before any store call", err)
	}
}

func TestCheckSecretsDoesNotWrite(t *testing.T) {
	svc, dir := serviceWithSecrets(t, `{"A":"new"}`)
	store := &memStore{values: map[string]any{"A": "old", "STALE": "gone"}}

	if err := checkSecrets(context.Background(), store, &fakeKeySSM{}, svc, dir); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"A": "old", "STALE": "gone"}; store.puts != 0 || !reflect.DeepEqual(store.values, want) {
		t.Fatalf("puts=%d secret=%v, want the secret untouched", store.puts, store.values)
	}
}
