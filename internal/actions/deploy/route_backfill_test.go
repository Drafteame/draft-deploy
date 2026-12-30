package deploy

import (
	"reflect"
	"testing"
)

// The routes of a step are rebuilt only when the rebuilt definition hashes to the one the step recorded; each revision
// is rebuilt once.
func TestBackfillDeriveKeepsRoutesOnlyWhenTheHashMatches(t *testing.T) {
	calls := 0
	at := func(revision string) pastDefinition {
		calls++
		switch revision {
		case "r1":
			return pastDefinition{routes: []string{"GET /a"}, hash: "h1"}
		case "r2":
			return pastDefinition{routes: []string{"GET /other"}, hash: "different"}
		default:
			return pastDefinition{err: errNotFound}
		}
	}
	derive := backfillDerive(at, nil)

	if routes, ok := derive("r1", "h1"); !ok || !reflect.DeepEqual(routes, []string{"GET /a"}) {
		t.Fatalf("r1 = %v %v, want the routes", routes, ok)
	}
	if _, ok := derive("r1", "h1"); !ok {
		t.Fatal("second call for r1 should hit the cache and still match")
	}
	if _, ok := derive("r2", "h2"); ok {
		t.Fatal("a rebuilt definition with another hash must not be trusted")
	}
	if _, ok := derive("gone", "h3"); ok {
		t.Fatal("a revision that cannot be rebuilt must stay incomplete")
	}
	if _, ok := derive("", ""); ok {
		t.Fatal("a step without revision or hash cannot be backfilled")
	}
	if calls != 3 {
		t.Fatalf("at was called %d times, want 3 (one per revision)", calls)
	}
}

var errNotFound = backfillTestErr("revision not in the repository")

type backfillTestErr string

func (e backfillTestErr) Error() string { return string(e) }
