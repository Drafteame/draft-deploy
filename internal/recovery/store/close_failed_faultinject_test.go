//go:build faultinject

package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// B2's LostResponse: the transaction is applied, the caller gets an ambiguous
// timeout, the re-send is our own write and changes nothing more.
func TestCloseFailedInjectedLostResponseIsAnOwnWrite(t *testing.T) {
	t.Parallel()
	s, inj := injectedStore(t)
	closeFixture(t, s, model.DirectionForward)
	inj.Add(fakeddb.Rule{Op: "TransactWriteItems", Call: 1, Kind: fakeddb.LostResponse})
	in := failInput()
	if err := s.CloseFailed(t.Context(), in); !errors.Is(err, fakeddb.ErrLostResponse) {
		t.Fatalf("first call = %v, want the lost response", err)
	}
	if err := s.CloseFailed(t.Context(), in); err != nil {
		t.Fatalf("re-send = %v, want nil (own write)", err)
	}
	assertFailed(t, readCloseRows(t, s))
}
