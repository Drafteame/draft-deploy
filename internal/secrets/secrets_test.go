package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/Shopify/ejson"
)

// equalChanges compares two Changes treating nil and empty key lists as
// equal, so the tests do not depend on how Sync builds them.
func equalChanges(a, b Changes) bool {
	return a.Created == b.Created &&
		slices.Equal(a.Added, b.Added) &&
		slices.Equal(a.Modified, b.Modified) &&
		slices.Equal(a.Deleted, b.Deleted) &&
		a.PreviousVersion == b.PreviousVersion &&
		a.Version == b.Version
}

type fakeStore struct {
	values map[string]any
	// getErr, createErr and putErr fail the matching call; getErr only
	// after failGetAfter successful reads.
	getErr       error
	failGetAfter int
	gets         int
	createErr    error
	putErr       error
	// raced is a secret created by someone else between Get and Create:
	// Create fails with ErrExists and the next Get returns it.
	raced map[string]any
	// noValue makes Create fail with ErrExists while Get keeps returning
	// ErrNotFound, as for a secret that exists without a value.
	noValue bool
	creates int
	puts    int
}

func (f *fakeStore) Get(context.Context, string) (Secret, error) {
	f.gets++
	if f.getErr != nil && f.gets > f.failGetAfter {
		return Secret{}, f.getErr
	}
	if f.values == nil {
		return Secret{}, ErrNotFound
	}
	return Secret{Values: f.values, Version: f.version()}, nil
}

// version names the secret's current version after its writes.
func (f *fakeStore) version() string {
	return fmt.Sprintf("v%d", f.creates+f.puts)
}

func (f *fakeStore) Create(_ context.Context, _ string, values map[string]any) error {
	f.creates++
	if f.createErr != nil {
		return f.createErr
	}
	if f.raced != nil {
		f.values, f.raced = f.raced, nil
		return ErrExists
	}
	if f.noValue {
		return ErrExists
	}
	f.values = values
	return nil
}

func (f *fakeStore) Put(_ context.Context, _ string, values map[string]any) (string, error) {
	if f.putErr != nil {
		return "", f.putErr
	}
	f.puts++
	f.values = values
	return f.version(), nil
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
		"PORT":          json.Number("5432"),
	}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"KEEP": "same", "CHANGE": "new", "NEW": "added", "PORT": "5432"})
	if err != nil {
		t.Fatal(err)
	}
	want := Changes{Added: []string{"NEW"}, Modified: []string{"CHANGE"}, Deleted: []string{"STALE"}, PreviousVersion: "v0", Version: "v1"}
	if !equalChanges(changes, want) {
		t.Fatalf("changes = %+v, want %+v", changes, want)
	}
	// PORT keeps its stored number: it did not change. STALE stays until Prune.
	wantValues := map[string]any{"KEEP": "same", "CHANGE": "new", "NEW": "added", "STALE": "gone", "_MANUAL_TOKEN": "xyz", "PORT": json.Number("5432")}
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

func TestDecryptKeepsNumbersExact(t *testing.T) {
	path, key := writeEJSON(t, `{"BIG":9007199254740993,"RATE":1.0,"NESTED":{"id":9007199254740993}}`)

	got, err := Decrypt(path, key)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"BIG": "9007199254740993", "RATE": "1.0", "NESTED": `{"id":9007199254740993}`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Decrypt() = %v, want %v", got, want)
	}
}

func TestSyncKeepsExistingNumbersExact(t *testing.T) {
	current, err := DecodeObject([]byte(`{"_ID":9007199254740993,"A":"old"}`))
	if err != nil {
		t.Fatal(err)
	}
	store := &fakeStore{values: current}

	if _, err := Sync(context.Background(), store, "bets", map[string]string{"A": "new"}); err != nil {
		t.Fatal(err)
	}
	written, err := json.Marshal(store.values)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"A":"new","_ID":9007199254740993}`; string(written) != want {
		t.Fatalf("secret = %s, want %s", written, want)
	}
}

func TestDecodeObjectRejectsNonObjects(t *testing.T) {
	for _, data := range []string{``, `null`, `[]`, `"text"`, `{"A":"1"} {"B":"2"}`, `{"A":"1"`} {
		if _, err := DecodeObject([]byte(data)); err == nil {
			t.Errorf("DecodeObject(%q) should fail", data)
		}
	}
}

func TestSyncMergesSecretCreatedAfterRead(t *testing.T) {
	store := &fakeStore{raced: map[string]any{"A": "1", "_MANUAL_TOKEN": "xyz"}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"A": "1", "B": "2"})
	if err != nil {
		t.Fatal(err)
	}
	if changes.Created || !reflect.DeepEqual(changes.Added, []string{"B"}) {
		t.Fatalf("changes = %+v, want B added to the existing secret", changes)
	}
	want := map[string]any{"A": "1", "B": "2", "_MANUAL_TOKEN": "xyz"}
	if store.puts != 1 || !reflect.DeepEqual(store.values, want) {
		t.Fatalf("puts=%d secret=%v, want %v", store.puts, store.values, want)
	}
}

func TestSyncFillsSecretWithoutValue(t *testing.T) {
	store := &fakeStore{noValue: true}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !changes.Created || store.creates != 1 || store.puts != 1 {
		t.Fatalf("changes=%+v creates=%d puts=%d, want a create attempt then a put", changes, store.creates, store.puts)
	}
	if !reflect.DeepEqual(store.values, map[string]any{"A": "1"}) {
		t.Fatalf("secret = %v", store.values)
	}
}

func TestSyncKeepsRemovedKeysWithoutWriting(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "1", "STALE": "gone"}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(changes.Deleted, []string{"STALE"}) || changes.Empty() || store.puts != 0 {
		t.Fatalf("changes=%+v puts=%d, want STALE pending deletion and no write", changes, store.puts)
	}
}

func TestSyncRefusesFileWithoutKeys(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "1", "B": "2", "_MANUAL_TOKEN": "xyz"}}

	_, err := Sync(context.Background(), store, "bets", map[string]string{})
	var empty *EmptyFileError
	if !errors.As(err, &empty) || empty.Keys != 2 || store.puts != 0 {
		t.Fatalf("err=%v puts=%d, want an EmptyFileError for 2 keys and no write", err, store.puts)
	}
}

func TestSyncAcceptsFileWithoutKeysForSecretWithout(t *testing.T) {
	store := &fakeStore{values: map[string]any{"_MANUAL_TOKEN": "xyz"}}

	changes, err := Sync(context.Background(), store, "bets", map[string]string{})
	if err != nil || !changes.Empty() || store.puts != 0 {
		t.Fatalf("changes=%+v err=%v puts=%d, want nothing to do", changes, err, store.puts)
	}
}

func TestPruneDeletesRemovedKeysAndKeepsExcluded(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "1", "STALE": "gone", "OLD": "x", "_MANUAL_TOKEN": "xyz"}}

	deleted, err := Prune(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(deleted, []string{"OLD", "STALE"}) || store.puts != 1 {
		t.Fatalf("deleted=%v puts=%d, want OLD and STALE in one write", deleted, store.puts)
	}
	if want := map[string]any{"A": "1", "_MANUAL_TOKEN": "xyz"}; !reflect.DeepEqual(store.values, want) {
		t.Fatalf("secret = %v, want %v", store.values, want)
	}
}

func TestPruneSkipsWriteWithoutRemovedKeys(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "1", "_MANUAL_TOKEN": "xyz"}}

	deleted, err := Prune(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil || deleted != nil || store.puts != 0 {
		t.Fatalf("deleted=%v err=%v puts=%d, want no write", deleted, err, store.puts)
	}
}

func TestCheckReportsChangesWithoutWriting(t *testing.T) {
	store := &fakeStore{values: map[string]any{"A": "old", "STALE": "gone", "_MANUAL_TOKEN": "xyz"}}

	changes, err := Check(context.Background(), store, "bets", map[string]string{"A": "new", "B": "2"})
	if err != nil {
		t.Fatal(err)
	}
	want := Changes{Added: []string{"B"}, Modified: []string{"A"}, Deleted: []string{"STALE"}}
	if !equalChanges(changes, want) || store.puts != 0 || store.creates != 0 {
		t.Fatalf("changes=%+v puts=%d creates=%d, want %+v and no write", changes, store.puts, store.creates, want)
	}
}

func TestCheckReportsMissingSecret(t *testing.T) {
	store := &fakeStore{}

	changes, err := Check(context.Background(), store, "bets", map[string]string{"A": "1"})
	if err != nil || !changes.Created || !reflect.DeepEqual(changes.Added, []string{"A"}) || store.creates != 0 {
		t.Fatalf("changes=%+v err=%v creates=%d, want a missing secret reported and not created", changes, err, store.creates)
	}
}

func TestDecryptFailsOnMissingOrMalformedFile(t *testing.T) {
	_, key, err := ejson.GenerateKeypair()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(filepath.Join(t.TempDir(), "missing.ejson"), key); err == nil {
		t.Error("Decrypt() of a missing file should fail")
	}
	path := filepath.Join(t.TempDir(), "dev.ejson")
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Decrypt(path, key); err == nil {
		t.Error("Decrypt() of a malformed file should fail")
	}
}

func TestDecryptKeepsHTMLCharacters(t *testing.T) {
	path, key := writeEJSON(t, `{"QUERY":{"url":"a?b=1&c=<2>"}}`)

	got, err := Decrypt(path, key)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"url":"a?b=1&c=<2>"}`; got["QUERY"] != want {
		t.Fatalf("QUERY = %s, want %s", got["QUERY"], want)
	}
}

func TestSyncReturnsStoreErrors(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	tests := []struct {
		name  string
		store *fakeStore
	}{
		{"get fails", &fakeStore{values: map[string]any{"A": "1"}, getErr: denied}},
		{"create fails", &fakeStore{createErr: denied}},
		{"put fails", &fakeStore{values: map[string]any{"A": "old"}, putErr: denied}},
		{"put fails after a create conflict", &fakeStore{noValue: true, putErr: denied}},
		{"second get fails after a create conflict", &fakeStore{raced: map[string]any{"A": "1"}, getErr: denied, failGetAfter: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := Sync(context.Background(), tt.store, "bets", map[string]string{"A": "1"}); !errors.Is(err, denied) {
				t.Fatalf("Sync() = %v, want %v", err, denied)
			}
		})
	}
}

func TestPruneReturnsStoreErrors(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	for _, store := range []*fakeStore{
		{values: map[string]any{"STALE": "gone"}, getErr: denied},
		{values: map[string]any{"STALE": "gone"}, putErr: denied},
	} {
		if _, err := Prune(context.Background(), store, "bets", map[string]string{}); !errors.Is(err, denied) {
			t.Errorf("Prune() = %v, want %v", err, denied)
		}
	}
}
