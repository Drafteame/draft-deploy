package secretsync

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

const sentinel = "S3NTINEL-do-not-leak-7f3a"

// store is a secret with versions that counts its writes.
type store struct {
	values  map[string]any
	exists  bool
	creates int
	puts    int
	err     error // Put and Create fail with it
}

func (s *store) Get(context.Context, string) (secrets.Secret, error) {
	if !s.exists {
		return secrets.Secret{}, secrets.ErrNotFound
	}
	return secrets.Secret{Values: maps.Clone(s.values), Version: fmt.Sprintf("v%d", s.puts+1)}, nil
}

func (s *store) Create(_ context.Context, _ string, v map[string]any) error {
	if s.err != nil {
		return s.err
	}
	if s.exists {
		return secrets.ErrExists
	}
	s.creates++
	s.values, s.exists = maps.Clone(v), true
	return nil
}

func (s *store) Put(_ context.Context, _ string, v map[string]any) (string, error) {
	if s.err != nil {
		return "", s.err
	}
	s.puts++
	s.values = maps.Clone(v)
	return fmt.Sprintf("v%d", s.puts+1), nil
}

// callRunner runs the Call of the spec the way the engine does after its INTENT, and keeps what it saw.
type callRunner struct {
	spec   engine.Spec
	result string
	err    error
}

func (r *callRunner) Run(ctx context.Context, spec engine.Spec) (engine.Result, error) {
	r.spec = spec
	r.result, r.err = spec.Call(ctx)
	return engine.Result{Status: model.StepConfirmed, Result: r.result}, r.err
}

func input(file map[string]string, changes secrets.Changes) SyncInput {
	return SyncInput{Name: "svc/dev", File: "secrets/dev.ejson", Desired: Values(file), Added: changes.Added, Modified: changes.Modified, Deleted: changes.Deleted, Created: changes.Created}
}

func newSteps(t *testing.T, st secrets.Store, guard func() error) (*Steps, *callRunner) {
	t.Helper()
	r := &callRunner{}
	s, err := New(Config{Engine: r, Store: st, Guard: guard})
	if err != nil {
		t.Fatal(err)
	}
	return s, r
}

func ok() error { return nil }

// The step writes through the guard and records names and versions: no value, in the desired or in the result.
func TestSyncRecordsNamesAndVersionsNeverValues(t *testing.T) {
	st := &store{exists: true, values: map[string]any{"API_KEY": "old", "OLD": "x"}}
	s, r := newSteps(t, st, ok)
	file := map[string]string{"API_KEY": sentinel, "NEW": "N3W-secret-value"}

	if _, err := s.Sync(t.Context(), input(file, secrets.Changes{Added: []string{"NEW"}, Modified: []string{"API_KEY"}, Deleted: []string{"OLD"}})); err != nil {
		t.Fatal(err)
	}

	if r.spec.Kind != model.StepSyncSecrets || st.puts != 1 {
		t.Fatalf("kind %s puts %d", r.spec.Kind, st.puts)
	}
	for _, text := range []string{r.spec.Desired, r.result} {
		for _, v := range file {
			if strings.Contains(text, v) {
				t.Fatalf("a value is in %s", text)
			}
		}
	}
	res, okRes := ParseResult(r.result)
	if !okRes || !slices.Equal(res.Added, []string{"NEW"}) || !slices.Equal(res.Modified, []string{"API_KEY"}) || res.PreviousVersion != "v1" || res.Version != "v2" {
		t.Fatalf("result = %s", r.result)
	}
	if !slices.Contains(DecodeKeys(EncodeKeys([]string{"b", "a"})), "a") || EncodeKeys(nil) != "" {
		t.Fatal("EncodeKeys/DecodeKeys do not round trip")
	}
}

// Rule 5: the guard runs right before each write, so a lease that is lost between the read and the write writes nothing.
func TestSyncWithALostLeaseWritesNothing(t *testing.T) {
	lost := errors.New("lease lost")
	for name, st := range map[string]*store{
		"update": {exists: true, values: map[string]any{"A": "old"}},
		"create": {},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newSteps(t, st, func() error { return lost })

			_, err := s.Sync(t.Context(), input(map[string]string{"A": sentinel}, secrets.Changes{Modified: []string{"A"}}))

			if !errors.Is(err, lost) || st.puts != 0 || st.creates != 0 {
				t.Fatalf("err = %v, puts %d, creates %d", err, st.puts, st.creates)
			}
		})
	}
}

// The guard also protects the deletion at the close.
func TestGuardedStoreChecksTheLeaseBeforeEveryWrite(t *testing.T) {
	lost := errors.New("lease lost")
	st := &store{exists: true, values: map[string]any{"A": "1"}}
	g := GuardedStore(st, func() error { return lost })

	if _, err := g.Put(t.Context(), "n", map[string]any{"A": "2"}); !errors.Is(err, lost) || st.puts != 0 {
		t.Fatalf("Put: %v puts %d", err, st.puts)
	}
	if err := g.Create(t.Context(), "n", nil); !errors.Is(err, lost) || st.creates != 0 {
		t.Fatalf("Create: %v", err)
	}
	if _, err := g.Get(t.Context(), "n"); err != nil {
		t.Fatalf("a read needs no guard: %v", err)
	}
}

// An error of AWS reaches the ledger as its operation and code, not its message (which can name keys or the account).
func TestSyncErrorsDoNotCarryTheAWSMessage(t *testing.T) {
	st := &store{exists: true, values: map[string]any{"A": "old"}, err: fmt.Errorf("AccessDenied: user arn:aws:iam::1:user/x cannot write key A=%s", sentinel)}
	s, _ := newSteps(t, st, ok)

	_, err := s.Sync(t.Context(), input(map[string]string{"A": "new"}, secrets.Changes{Modified: []string{"A"}}))

	if err == nil || strings.Contains(err.Error(), sentinel) {
		t.Fatalf("err = %v", err)
	}
}

// Verify: applied only when every key of the file is in the secret with its value; keys pending deletion do not count.
func TestVerify(t *testing.T) {
	file := map[string]string{"A": "1", "B": "2"}
	for name, tc := range map[string]struct {
		st   *store
		want bool
	}{
		"missing secret":         {&store{}, false},
		"key missing":            {&store{exists: true, values: map[string]any{"A": "1"}}, false},
		"value differs":          {&store{exists: true, values: map[string]any{"A": "1", "B": "other"}}, false},
		"applied":                {&store{exists: true, values: map[string]any{"A": "1", "B": "2"}}, true},
		"applied, key to delete": {&store{exists: true, values: map[string]any{"A": "1", "B": "2", "OLD": "x"}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := newSteps(t, tc.st, ok)

			got, _, err := s.Verify(input(file, secrets.Changes{}))(t.Context())

			if err != nil || got != tc.want {
				t.Fatalf("applied = %v, err %v, want %v", got, err, tc.want)
			}
		})
	}
	s, _ := newSteps(t, &store{exists: true, err: nil}, ok)
	if _, _, err := (&Steps{run: s.run, store: failingGet{}, guard: ok}).Verify(input(file, secrets.Changes{}))(t.Context()); err == nil {
		t.Fatal("a read that fails must be an error, not 'not applied'")
	}
}

type failingGet struct{ secrets.Store }

func (failingGet) Get(context.Context, string) (secrets.Secret, error) {
	return secrets.Secret{}, errors.New("throttled")
}

// The values print as a redaction in every format a log or a struct dump could use.
func TestValuesAreRedacted(t *testing.T) {
	v := Values{"A": sentinel}
	b, _ := json.Marshal(struct{ V Values }{v})
	for _, got := range []string{fmt.Sprint(v), fmt.Sprintf("%v %+v %#v %s", v, v, v, v), string(b), fmt.Sprintf("%+v", struct{ V Values }{v})} {
		if strings.Contains(got, sentinel) {
			t.Fatalf("a value was printed: %s", got)
		}
	}
}

func TestNewNeedsEverything(t *testing.T) {
	if _, err := New(Config{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("err = %v", err)
	}
	s, _ := newSteps(t, &store{}, ok)
	if _, err := s.Sync(t.Context(), SyncInput{}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("a step without a secret name: %v", err)
	}
}

func TestWarnings(t *testing.T) {
	if got := StayWarning("s", Result{Created: true}); !strings.Contains(got, "created") {
		t.Fatal(got)
	}
	got := DeletedKeysWarning("s", []string{"B", "A"}, "v1", "v2")
	if !strings.Contains(got, "B, A") || !strings.Contains(got, "--move-to-version-id v1 --remove-from-version-id v2") {
		t.Fatal(got)
	}
	if got := DeletedKeysWarning("s", []string{"A"}, "", ""); strings.Contains(got, "update-secret-version-stage") || !strings.Contains(got, "list-secret-version-ids") {
		t.Fatal(got)
	}
}
