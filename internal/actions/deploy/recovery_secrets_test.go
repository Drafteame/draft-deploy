package deploy

import (
	"context"
	"slices"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// secretsHook is a Recovery whose Deploy keeps the input it got, with the Secrets Manager store of the test.
func secretsHook(c *adoptCalls, store secrets.Store, got *run.Input, clients *run.Clients) *Recovery {
	h := adoptHook(c, adoptEnv(nil), nil)
	h.SecretsStore = func(awssdk.Config) secrets.Store { return store }
	h.Deploy = func(_ context.Context, d run.Deps, in run.Input) (run.Report, error) {
		c.order = append(c.order, "deploy")
		*got, *clients = in, d.Clients
		return run.Report{Result: "SUCCEEDED"}, nil
	}
	return h
}

func execSecrets(t *testing.T, h *Recovery, opts Options, doc string, store secrets.Store) error {
	t.Helper()
	svc, dir := serviceWithSecrets(t, doc)
	rr := adoptRun(opts)
	rr.svcCfg, rr.serviceDir = svc, dir
	return h.exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, rr)
}

// The preflight reads and writes nothing: the deploy gets the names of what the sync would change, the store for the
// SYNC_SECRETS step, and the secret is as it was.
func TestRecoveryPreflightsTheSecretsWithoutWriting(t *testing.T) {
	store := &memStore{values: map[string]any{"A": "old", "STALE": "gone"}}
	var in run.Input
	var clients run.Clients
	c := &adoptCalls{}

	if err := execSecrets(t, secretsHook(c, store, &in, &clients), Options{}, `{"A":"new","B":"2"}`, store); err != nil {
		t.Fatal(err)
	}

	if in.Secrets == nil || in.Secrets.Name != "bets" || in.Secrets.File != "secrets/dev.ejson" {
		t.Fatalf("input secrets = %+v", in.Secrets)
	}
	ch := in.Secrets.Changes
	if !slices.Equal(ch.Added, []string{"B"}) || !slices.Equal(ch.Modified, []string{"A"}) || !slices.Equal(ch.Deleted, []string{"STALE"}) {
		t.Fatalf("changes = %+v", ch)
	}
	if clients.Secrets == nil {
		t.Fatal("the deploy has no Secrets Manager client for its step")
	}
	if store.puts != 0 || store.values["A"] != "old" {
		t.Fatalf("the preflight wrote: puts=%d values=%v", store.puts, store.values)
	}
	if strings.Contains(strings.Join(c.order, ","), "adopt") || !slices.Equal(c.order, []string{"package", "deploy"}) {
		t.Fatalf("order = %v", c.order)
	}
}

// What the classic deploy refuses it refuses here too, before any client is built (nothing is reserved: no STATE, no OP),
// `prepare` or the deploy.
func TestRecoverySecretsPreflightFailuresStopBeforeAnyClient(t *testing.T) {
	for name, tc := range map[string]struct {
		doc   string
		store secrets.Store
		want  string
	}{
		"empty file, secret with keys": {`{}`, &memStore{values: map[string]any{"A": "1", "B": "2"}}, "secrets/dev.ejson has no keys, but secret bets has 2"},
		"secret unreadable":            {`{"A":"1"}`, failingStore{}, "checking secrets"},
	} {
		t.Run(name, func(t *testing.T) {
			var in run.Input
			var clients run.Clients
			c := &adoptCalls{}

			err := execSecrets(t, secretsHook(c, tc.store, &in, &clients), Options{}, tc.doc, tc.store)

			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			if len(c.order) != 0 || c.factory != 0 {
				t.Fatalf("calls %v, factory %d: something ran before the preflight", c.order, c.factory)
			}
		})
	}
}

// A file that cannot be decrypted stops the deploy the same way.
func TestRecoverySecretsPreflightStopsOnAFileThatCannotBeDecrypted(t *testing.T) {
	var in run.Input
	var clients run.Clients
	c := &adoptCalls{}
	store := &memStore{}
	h := secretsHook(c, store, &in, &clients)
	svc, dir := serviceWithSecrets(t, `{"A":"1"}`)
	t.Setenv(ejsonKeyEnv, "0000000000000000000000000000000000000000000000000000000000000000")
	rr := adoptRun(Options{})
	rr.svcCfg, rr.serviceDir = svc, dir

	err := h.exec(context.Background(), recovery.Config{StateTable: "t", PackageBucket: "b"}, rr)

	if err == nil || !strings.Contains(err.Error(), "checking secrets") || len(c.order) != 0 || c.factory != 0 || store.puts != 0 {
		t.Fatalf("err = %v calls %v factory %d", err, c.order, c.factory)
	}
}

// --function never syncs (the other functions of the service may still read keys the file dropped): it compares and goes on.
func TestRecoveryWithFunctionOnlyChecksTheSecrets(t *testing.T) {
	store := &memStore{values: map[string]any{"A": "old"}}
	var in run.Input
	var clients run.Clients
	c := &adoptCalls{}

	if err := execSecrets(t, secretsHook(c, store, &in, &clients), Options{Function: "api"}, `{"A":"new"}`, store); err != nil {
		t.Fatal(err)
	}

	if in.Secrets != nil || clients.Secrets != nil || store.puts != 0 {
		t.Fatalf("--function synced: input %+v client %v puts %d", in.Secrets, clients.Secrets, store.puts)
	}
}

// A service without a secrets block builds no store and the input carries none.
func TestRecoveryWithoutASecretsBlockHasNoSecrets(t *testing.T) {
	var in run.Input
	var clients run.Clients
	c := &adoptCalls{}
	h := secretsHook(c, failingStore{}, &in, &clients)
	h.SecretsStore = func(awssdk.Config) secrets.Store {
		t.Fatal("the secrets client was built for a service without secrets")
		return nil
	}

	if err := execAdopt(h, Options{}); err != nil {
		t.Fatal(err)
	}
	if in.Secrets != nil || clients.Secrets != nil {
		t.Fatalf("input %+v client %v", in.Secrets, clients.Secrets)
	}
}
