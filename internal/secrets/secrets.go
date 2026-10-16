// Package secrets syncs a service's EJSON secrets file to an AWS Secrets
// Manager secret before its functions deploy.
package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/Shopify/ejson"
)

var (
	ErrNotFound = errors.New("secret not found")
	ErrExists   = errors.New("secret already exists")
)

// excludedPrefix marks keys that are managed outside the EJSON file, such as
// its _public_key. They are never synced, and the ones already in the secret
// are kept.
const excludedPrefix = "_"

// Store is the subset of Secrets Manager used to sync a secret. Get returns
// ErrNotFound when the secret does not exist, and Create returns ErrExists
// when it already does.
type Store interface {
	Get(ctx context.Context, name string) (map[string]any, error)
	Create(ctx context.Context, name string, values map[string]any) error
	Put(ctx context.Context, name string, values map[string]any) error
}

// Changes lists the keys a sync added, modified and deleted.
type Changes struct {
	Created  bool
	Added    []string
	Modified []string
	Deleted  []string
}

func (c Changes) Empty() bool {
	return len(c.Added) == 0 && len(c.Modified) == 0 && len(c.Deleted) == 0
}

// Decrypt reads the EJSON file at path with privateKey, in memory, and returns
// its keys without the excluded ones. Values that are not strings are stored
// as their JSON text, which is what Secrets Manager keeps.
func Decrypt(path, privateKey string) (map[string]string, error) {
	encrypted, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	var decrypted bytes.Buffer
	if err := ejson.Decrypt(bytes.NewReader(encrypted), &decrypted, "", privateKey); err != nil {
		return nil, fmt.Errorf("decrypting %s: %w", path, err)
	}
	raw, err := DecodeObject(decrypted.Bytes())
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", path, err)
	}
	values := make(map[string]string, len(raw))
	for key, value := range raw {
		if excluded(key) {
			continue
		}
		normalized, err := normalize(value)
		if err != nil {
			return nil, fmt.Errorf("parsing %s key %q: %w", path, key, err)
		}
		values[key] = normalized
	}
	return values, nil
}

// Sync makes the secret hold exactly the desired keys, plus the excluded keys
// it already has. It creates the secret when it does not exist, and writes
// only when something changed.
func Sync(ctx context.Context, store Store, name string, desired map[string]string) (Changes, error) {
	current, err := store.Get(ctx, name)
	if errors.Is(err, ErrNotFound) {
		created := Changes{Created: true, Added: slices.Sorted(maps.Keys(desired))}
		err = store.Create(ctx, name, toAny(desired))
		if err == nil {
			return created, nil
		}
		if !errors.Is(err, ErrExists) {
			return Changes{}, fmt.Errorf("creating secret %s: %w", name, err)
		}
		// The secret was created after it was read, or it exists without a
		// value. Read it again so the excluded keys it has are kept.
		current, err = store.Get(ctx, name)
		if errors.Is(err, ErrNotFound) {
			if err := store.Put(ctx, name, toAny(desired)); err != nil {
				return Changes{}, fmt.Errorf("updating secret %s: %w", name, err)
			}
			return created, nil
		}
	}
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}

	changes, merged, err := diff(current, desired)
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}
	if changes.Empty() {
		return changes, nil
	}
	if err := store.Put(ctx, name, merged); err != nil {
		return Changes{}, fmt.Errorf("updating secret %s: %w", name, err)
	}
	return changes, nil
}

// diff compares the secret's current values with the desired ones and returns
// the changes and the values to write. Keys it does not change keep their
// current value as is.
func diff(current map[string]any, desired map[string]string) (Changes, map[string]any, error) {
	var changes Changes
	merged := make(map[string]any, len(current)+len(desired))
	for key, value := range current {
		if _, ok := desired[key]; !ok && !excluded(key) {
			changes.Deleted = append(changes.Deleted, key)
			continue
		}
		merged[key] = value
	}
	for key, value := range desired {
		old, ok := current[key]
		if !ok {
			changes.Added = append(changes.Added, key)
			merged[key] = value
			continue
		}
		normalized, err := normalize(old)
		if err != nil {
			return Changes{}, nil, fmt.Errorf("key %q: %w", key, err)
		}
		if normalized != value {
			changes.Modified = append(changes.Modified, key)
			merged[key] = value
		}
	}
	slices.Sort(changes.Added)
	slices.Sort(changes.Modified)
	slices.Sort(changes.Deleted)
	return changes, merged, nil
}

// DecodeObject parses a JSON object, keeping numbers as json.Number so they
// are written back exactly as they were read.
func DecodeObject(data []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var values map[string]any
	if err := dec.Decode(&values); err != nil {
		return nil, err
	}
	if values == nil {
		return nil, errors.New("not a JSON object")
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("unexpected content after the JSON object")
	}
	return values, nil
}

func excluded(key string) bool {
	return strings.HasPrefix(key, excludedPrefix)
}

func normalize(value any) (string, error) {
	if s, ok := value.(string); ok {
		return s, nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func toAny(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
