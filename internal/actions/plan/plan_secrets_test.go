package plan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Shopify/ejson"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	coreplan "github.com/Drafteame/draft-deploy/internal/plan"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// countingStore is a secret that counts every write: the plan must make none.
type countingStore struct {
	values map[string]any
	err    error
	writes int
}

func (s *countingStore) Get(context.Context, string) (secrets.Secret, error) {
	if s.err != nil {
		return secrets.Secret{}, s.err
	}
	if s.values == nil {
		return secrets.Secret{}, secrets.ErrNotFound
	}
	return secrets.Secret{Values: s.values, Version: "v1"}, nil
}

func (s *countingStore) Create(context.Context, string, map[string]any) error {
	s.writes++
	return nil
}

func (s *countingStore) Put(context.Context, string, map[string]any) (string, error) {
	s.writes++
	return "v2", nil
}

// secretsService writes an encrypted file for the service and gives EJSON_KEY the key that opens it.
func secretsService(t *testing.T, plain string) (*config.ServiceConfig, string) {
	t.Helper()
	pub, priv, err := ejson.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	var enc bytes.Buffer
	body := `{"_public_key":"` + pub + `"`
	if inner := strings.TrimSpace(plain[1 : len(plain)-1]); inner != "" {
		body += "," + inner
	}
	if _, err := ejson.Encrypt(bytes.NewBufferString(body+"}"), &enc); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secrets", "dev.ejson"), enc.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EJSON_KEY", priv)
	return &config.ServiceConfig{Name: "bets", Stage: "dev", Secrets: &config.SecretsConfig{}}, dir
}

// The plan shows the key names the deploy would add, modify and delete, never a value, and writes nothing.
func TestPlanSecretsShowsNamesOnlyAndNeverWrites(t *testing.T) {
	svc, dir := secretsService(t, `{"A":"VALUE-of-a-7f3a","B":"VALUE-of-b-91c2"}`)
	st := &countingStore{values: map[string]any{"A": "old", "STALE": "gone"}}
	var res coreplan.Result

	planSecrets(t.Context(), awssdk.Config{}, st, svc, dir, &res)

	if len(res.Errors) != 0 || len(res.Changes) != 1 {
		t.Fatalf("errors %v changes %v", res.Errors, res.Changes)
	}
	ch := res.Changes[0]
	if ch.Resource.Type != "Secret" || ch.Resource.Name != "bets" || ch.Action != coreplan.Update {
		t.Fatalf("change = %+v", ch)
	}
	got := map[string][]string{}
	for _, d := range ch.Diffs {
		got[d.Field] = d.Desired.([]string)
	}
	if !slices.Equal(got["keys.added"], []string{"B"}) || !slices.Equal(got["keys.modified"], []string{"A"}) || !slices.Equal(got["keys.deleted"], []string{"STALE"}) {
		t.Fatalf("diffs = %v", got)
	}
	var human bytes.Buffer
	if err := coreplan.WriteHuman(&human, res); err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(res)
	for _, out := range []string{human.String(), string(js)} {
		if strings.Contains(out, "VALUE-of") {
			t.Fatalf("a value is in the plan output: %s", out)
		}
	}
	if st.writes != 0 {
		t.Fatalf("the plan wrote %d times", st.writes)
	}
	if !slices.ContainsFunc(res.Warnings, func(w coreplan.Warning) bool { return w.Code == "secret-keys-deleted-after-deploy" }) {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestPlanSecretsOfAMissingSecretIsACreate(t *testing.T) {
	svc, dir := secretsService(t, `{"A":"1"}`)
	var res coreplan.Result

	planSecrets(t.Context(), awssdk.Config{}, &countingStore{}, svc, dir, &res)

	if len(res.Changes) != 1 || res.Changes[0].Action != coreplan.Create {
		t.Fatalf("changes = %+v", res.Changes)
	}
}

func TestPlanSecretsInSyncHasNoChange(t *testing.T) {
	svc, dir := secretsService(t, `{"A":"1"}`)
	var res coreplan.Result

	planSecrets(t.Context(), awssdk.Config{}, &countingStore{values: map[string]any{"A": "1", "_MANUAL": "x"}}, svc, dir, &res)

	if len(res.Changes) != 0 || len(res.Errors) != 0 || len(res.Warnings) != 0 {
		t.Fatalf("result = %+v", res)
	}
}

// What the deploy refuses is a read error of the plan (exit 1): an empty file against a secret that has keys, a secret
// that cannot be read, and a file that cannot be decrypted.
func TestPlanSecretsReportsWhatTheDeployRefuses(t *testing.T) {
	svc, dir := secretsService(t, `{}`)
	var empty coreplan.Result
	planSecrets(t.Context(), awssdk.Config{}, &countingStore{values: map[string]any{"A": "1", "B": "2"}}, svc, dir, &empty)
	if len(empty.Errors) != 1 || !strings.Contains(empty.Errors[0].Error(), "has no keys, but secret bets has 2") {
		t.Fatalf("empty file: %+v", empty.Errors)
	}

	svc, dir = secretsService(t, `{"A":"1"}`)
	var unreadable coreplan.Result
	planSecrets(t.Context(), awssdk.Config{}, &countingStore{err: errors.New("AccessDenied")}, svc, dir, &unreadable)
	if len(unreadable.Errors) != 1 || len(unreadable.Changes) != 0 {
		t.Fatalf("unreadable: %+v", unreadable)
	}

	t.Setenv("EJSON_KEY", strings.Repeat("0", 64))
	var undecryptable coreplan.Result
	planSecrets(t.Context(), awssdk.Config{}, &countingStore{}, svc, dir, &undecryptable)
	if len(undecryptable.Errors) != 1 || len(undecryptable.Changes) != 0 {
		t.Fatalf("undecryptable: %+v", undecryptable)
	}
}

func TestPlanSecretsWithoutABlockDoesNothing(t *testing.T) {
	var res coreplan.Result
	planSecrets(t.Context(), awssdk.Config{}, &countingStore{err: errors.New("must not be read")}, &config.ServiceConfig{Name: "x"}, t.TempDir(), &res)
	if len(res.Errors) != 0 || len(res.Changes) != 0 {
		t.Fatalf("result = %+v", res)
	}
}
