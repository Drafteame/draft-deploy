//go:build faultinject

package store

import (
	"errors"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// TestCloseInjectedLostResponseIsAnOwnWrite uses B2's LostResponse: the
// transaction is applied and the caller gets an ambiguous timeout. The retry
// succeeds once and changes nothing more.
func TestCloseInjectedLostResponseIsAnOwnWrite(t *testing.T) {
	t.Parallel()
	for _, dir := range []model.Direction{model.DirectionForward, model.DirectionRollback} {
		t.Run(string(dir), func(t *testing.T) {
			t.Parallel()
			s, inj := injectedStore(t)
			closeFixture(t, s, dir)
			inj.Add(fakeddb.Rule{Op: "TransactWriteItems", Call: 1, Kind: fakeddb.LostResponse})
			in := closeInput(dir)
			if err := s.Close(t.Context(), in); !errors.Is(err, fakeddb.ErrLostResponse) {
				t.Fatalf("first call = %v, want the lost response", err)
			}
			if err := s.Close(t.Context(), in); err != nil {
				t.Fatalf("retry = %v, want nil (own write)", err)
			}
			final := model.OpSucceeded
			if dir == model.DirectionRollback {
				final = model.OpRolledBack
			}
			assertClosed(t, readCloseRows(t, s), final)
		})
	}
}
