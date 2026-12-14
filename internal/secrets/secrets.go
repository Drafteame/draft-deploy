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
	// ErrNotFound is returned by Store.Get when the secret does not exist.
	ErrNotFound = errors.New("secret not found")
	// ErrExists is returned by Store.Create when the secret already exists.
	ErrExists = errors.New("secret already exists")
)

// excludedPrefix marks keys that are managed outside the EJSON file, such as
// its _public_key. They are never synced, and the ones already in the secret
// are kept.
const excludedPrefix = "_"

// Secret is a secret's current value and the version that holds it.
type Secret struct {
	Values  map[string]any
	Version string
}

// Store is the subset of Secrets Manager used to sync a secret. Get returns
// ErrNotFound when the secret does not exist, and Create returns ErrExists
// when it already does. Put returns the version it wrote.
type Store interface {
	Get(ctx context.Context, name string) (Secret, error)
	Create(ctx context.Context, name string, values map[string]any) error
	Put(ctx context.Context, name string, values map[string]any) (string, error)
}

// Changes lists the keys a sync added and modified, and the keys removed from
// the file. Sync keeps the removed keys in the secret; Prune deletes them once
// the deploy completes.
type Changes struct {
	Created  bool
	Added    []string
	Modified []string
	Deleted  []string
	// PreviousVersion and Version are the secret's versions before and after
	// Sync updated an existing secret.
	PreviousVersion string
	Version         string
}

// Empty reports whether the secret already matches the file.
func (c Changes) Empty() bool {
	return !c.Created && len(c.Added) == 0 && len(c.Modified) == 0 && len(c.Deleted) == 0
}

// EmptyFileError reports a file without keys for a secret that has some:
// syncing it would delete every key, so Sync refuses.
type EmptyFileError struct {
	Name string
	Keys int
}

func (e *EmptyFileError) Error() string {
	return fmt.Sprintf("the file has no keys, but secret %s has %d", e.Name, e.Keys)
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

// Sync adds and modifies the secret's keys to match desired, creating the
// secret when it does not exist, and writes only when something changed. It
// keeps the keys desired no longer has, so the functions that still read them
// keep working until the deploy completes and Prune deletes them.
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
			if created.Version, err = store.Put(ctx, name, toAny(desired)); err != nil {
				return Changes{}, fmt.Errorf("updating secret %s: %w", name, err)
			}
			return created, nil
		}
	}
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}

	changes, merged, err := diff(current.Values, desired)
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}
	if len(desired) == 0 && len(changes.Deleted) > 0 {
		return Changes{}, &EmptyFileError{Name: name, Keys: len(changes.Deleted)}
	}
	if len(changes.Added) == 0 && len(changes.Modified) == 0 {
		return changes, nil
	}
	version, err := store.Put(ctx, name, merged)
	if err != nil {
		return Changes{}, fmt.Errorf("updating secret %s: %w", name, err)
	}
	changes.PreviousVersion, changes.Version = current.Version, version
	return changes, nil
}

// Check compares the secret with desired without writing anything. A secret
// that does not exist reports Created with every desired key added.
func Check(ctx context.Context, store Store, name string, desired map[string]string) (Changes, error) {
	current, err := store.Get(ctx, name)
	if errors.Is(err, ErrNotFound) {
		return Changes{Created: true, Added: slices.Sorted(maps.Keys(desired))}, nil
	}
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}
	changes, _, err := diff(current.Values, desired)
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}
	return changes, nil
}

// Prune deletes the keys the secret has and desired does not, keeping the
// excluded ones. It runs once every function deployed, so no deployed version
// reads them anymore.
func Prune(ctx context.Context, store Store, name string, desired map[string]string) ([]string, error) {
	changes, err := PruneChanges(ctx, store, name, desired)
	return changes.Deleted, err
}

// PruneChanges is Prune that also returns the versions around the write:
// PreviousVersion is the one the keys were deleted from and Version the one that
// no longer has them, which is what a restore of the deleted keys needs. Both are
// empty when nothing was deleted.
func PruneChanges(ctx context.Context, store Store, name string, desired map[string]string) (Changes, error) {
	current, err := store.Get(ctx, name)
	if err != nil {
		return Changes{}, fmt.Errorf("reading secret %s: %w", name, err)
	}
	var deleted []string
	kept := make(map[string]any, len(current.Values))
	for key, value := range current.Values {
		if _, ok := desired[key]; !ok && !excluded(key) {
			deleted = append(deleted, key)
			continue
		}
		kept[key] = value
	}
	if len(deleted) == 0 {
		return Changes{}, nil
	}
	version, err := store.Put(ctx, name, kept)
	if err != nil {
		return Changes{}, fmt.Errorf("updating secret %s: %w", name, err)
	}
	slices.Sort(deleted)
	return Changes{Deleted: deleted, PreviousVersion: current.Version, Version: version}, nil
}

// diff compares the secret's current values with the desired ones and returns
// the changes and the values to write. Keys it does not change, including the
// ones desired no longer has, keep their current value as is.
func diff(current map[string]any, desired map[string]string) (Changes, map[string]any, error) {
	var changes Changes
	merged := make(map[string]any, len(current)+len(desired))
	for key, value := range current {
		if _, ok := desired[key]; !ok && !excluded(key) {
			changes.Deleted = append(changes.Deleted, key)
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
	return encode(value)
}

// encode returns value's JSON text without escaping HTML characters, so a
// nested value keeps an & or a < as written.
func encode(value any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}

func toAny(values map[string]string) map[string]any {
	out := make(map[string]any, len(values))
	for key, value := range values {
		out[key] = value
	}
	return out
}
