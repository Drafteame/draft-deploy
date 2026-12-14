//go:build faultinject

package store

import (
	"errors"
	"testing"

	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// A lost response to the REQUEST create: the row exists, the caller got a
// timeout. The retry recognises the row as its own and reports created.
func TestRequestCreateLostResponseIsIdempotent(t *testing.T) {
	t.Parallel()
	s, _ := injectedStore(t, fakeddb.Rule{Op: "PutItem", Call: 1, Kind: fakeddb.LostResponse})
	hash := RequestHash("run-1")

	_, _, err := s.RegisterRequest(t.Context(), testPK, hash, "op-X")
	if !errors.Is(err, fakeddb.ErrLostResponse) {
		t.Fatalf("first call = %v, want the lost response", err)
	}
	created, row, err := s.RegisterRequest(t.Context(), testPK, hash, "op-X")
	if err != nil || !created || row.OperationID != "op-X" {
		t.Fatalf("retry = %v, %+v, %v; want created (own write)", created, row, err)
	}
}

// Lost response, and meanwhile the retry belongs to another op: it is not ours.
func TestRequestCreateLostResponseOtherOpLoses(t *testing.T) {
	t.Parallel()
	s, _ := injectedStore(t, fakeddb.Rule{Op: "PutItem", Call: 1, Kind: fakeddb.LostResponse})
	hash := RequestHash("run-1")
	if _, _, err := s.RegisterRequest(t.Context(), testPK, hash, "op-X"); !errors.Is(err, fakeddb.ErrLostResponse) {
		t.Fatalf("first call = %v", err)
	}
	created, row, err := s.RegisterRequest(t.Context(), testPK, hash, "op-Y")
	if err != nil || created || row.OperationID != "op-X" {
		t.Fatalf("other op = %v, %+v, %v; want not created, op-X", created, row, err)
	}
}
