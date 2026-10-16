package secrets

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Shopify/ejson"
)

type fakeStore struct {
	values  map[string]any
	creates int
	puts    int
}

func (f *fakeStore) Get(context.Context, string) (map[string]any, error) {
	if f.values == nil {
		return nil, ErrNotFound
	}
	return f.values, nil
}

func (f *fakeStore) Create(_ context.Context, _ string, values map[string]any) error {
	f.creates++
	f.values = values
	return nil
}

func (f *fakeStore) Put(_ context.Context, _ string, values map[string]any) error {
	f.puts++
	f.values = values
	return nil
}

// writeEJSON encrypts doc with a new keypair, writes it to a temp file and
// returns its path and private key.
func writeEJSON(t *testing.T, doc string) (string, string) {
	t.Helper()
	pub, priv, err := ejson.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	var encrypted bytes.Buffer
	plain := `{"_public_key":"` + pub + `",` + doc[1:]
	if _, err := ejson.Encrypt(bytes.NewBufferString(plain), &encrypted); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "dev.ejson")
	if err := os.WriteFile(path, encrypted.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, priv
}

func TestDecryptSkipsExcludedKeysAndStringifiesValues(t *testing.T) {
	path, key := writeEJSON(t, `{"_comment":"not synced","DB_PASSWORD":"s3cret","PORT":5432,"FLAGS":{"beta":true}}`)

	got, err := Decrypt(path, key)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"DB_PASSWORD": "s3cret", "PORT": "5432", "FLAGS": `{"beta":true}`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Decrypt() = %v, want %v", got, want)
	}
}

func TestDecryptRejectsWrongKey(t *testing.T) {
	path, _ := writeEJSON(t, `{"DB_PASSWORD":"s3cret"}`)
	_, other, err := ejson.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(path, other); err == nil {
		t.Fatal("Decrypt() with another key should fail")
	}
}

func TestSyncCreatesMissingSecret(t *testing.T) {
	store := &fakeStore{}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"B": "2", "A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !changes.Created || !reflect.DeepEqual(changes.Added, []string{"A", "B"}) || store.creates != 1 || store.puts != 0 {
		t.Fatalf("changes=%+v creates=%d puts=%d", changes, store.creates, store.puts)
	}
	if !reflect.DeepEqual(store.values, map[string]any{"A": "1", "B": "2"}) {
		t.Fatalf("secret = %v", store.values)
	}
}

func TestSyncAppliesChangesAndKeepsExcludedKeys(t *testing.T) {
	store := &fakeStore{values: map[string]any{
		"KEEP":          "same",
		"CHANGE":        "old",
		"STALE":         "gone",
		"_MANUAL_TOKEN": "xyz",
		"PORT":          float64(5432),
	}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"KEEP": "same", "CHANGE": "new", "NEW": "added", "PORT": "5432"})
	if err != nil {
		t.Fatal(err)
	}
	want := Changes{Added: []string{"NEW"}, Modified: []string{"CHANGE"}, Deleted: []string{"STALE"}}
	if !reflect.DeepEqual(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
	// PORT keeps its stored number: it did not change.
	wantValues := map[string]any{"KEEP": "same", "CHANGE": "new", "NEW": "added", "_MANUAL_TOKEN": "xyz", "PORT": float64(5432)}
	if store.puts != 1 || !reflect.DeepEqual(store.values, wantValues) {
		t.Fatalf("puts=%d secret=%v, want %v", store.puts, store.values, wantValues)
	}
}

func TestSyncSkipsWriteWhenUpToDate(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "1", "_MANUAL_TOKEN": "xyz"}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !changes.Empty() || changes.Created || store.puts != 0 || store.creates != 0 {
		t.Fatalf("changes=%+v puts=%d creates=%d, want no write", changes, store.puts, store.creates)
	}
}
