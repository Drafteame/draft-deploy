//go:build faultinject

package run

import (
	"fmt"
	"slices"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/fault"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	faults "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

// secretsCutSvc has no trigger sync (a plan that removes triggers cannot go on behind a FAILED step, whichever it is).
// It is a service that syncs one key, adds one and deletes one: the plan has ENSURE_IAM, SYNC_SECRETS and the
// rest, and the close deletes OLD_KEY.
func secretsCutSvc(t *testing.T) *chiSvc {
	t.Helper()
	return newChiSvc(t, func(s *chiSvc) { s.events = nil }, chiSecrets(
		secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}),
		map[string]string{"API_KEY": sentinelValue, "NEW_KEY": "N3W-VALUE-91c2"}))
}

// runUntilCutOrDeath runs the deploy until a cut of the hook or a death of the world.
func (s *chiSvc) runUntilCutOrDeath(t *testing.T) (sess *Session, died bool) {
	t.Helper()
	var err error
	sess, err = Run(t.Context(), s.deps(), s.input("x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case cutPanic, chiDied:
				died = true
			default:
				panic(r)
			}
		}
	}()
	_, _ = sess.Execute()
	return sess, false
}

// The process is cut before and after each of the four phases of every step of a deploy that syncs and prunes a secret,
// and the resume ends like the uncut deploy: the secret holds exactly the file, the sync was written once, the ledger has
// nothing pending and the names of the deleted keys are in the OP.
func TestSecretsSync_ResumeAfterACutAtEveryStepEndsLikeAnUncutDeploy(t *testing.T) {
	ref := secretsCutSvc(t)
	rep, err, _ := ref.deployWithLog(t)
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("uncut deploy: %v (%+v)", err, rep)
	}
	total := len(ref.e.steps(t, rep.OperationID))
	for n := 1; n <= total; n++ {
		for _, ph := range fault.Phases {
			t.Run(fmt.Sprintf("step%02d_%s", n, ph), func(t *testing.T) {
				s := secretsCutSvc(t)
				hook, err := faults.NewCutHook(fmt.Sprintf("%d:%s", n, ph), func(step string, p fault.Phase) error { panic(cutPanic{step, string(p)}) })
				if err != nil {
					t.Fatal(err)
				}
				restore := faults.Install(hook)
				t.Cleanup(restore)
				sess, died := s.runUntilCutOrDeath(t)
				restore()
				if !died {
					t.Fatalf("the cut at %d:%s never happened", n, ph)
				}
				opID := s.e.state(t).ActiveOperationID
				s.e.die(sess)
				s.refreshSecrets()

				rows := s.requireResumed(t, opID)

				for _, r := range rows {
					if r.Status == model.StepIntent || r.Status == model.StepUnknown {
						t.Fatalf("step %s (%s) is still %s", r.SK, r.Kind, r.Status)
					}
				}
				if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "NEW_KEY"}) {
					t.Fatalf("secret keys = %v", got)
				}
				if s.sw.puts > 2 { // the sync, and the deletion
					t.Fatalf("%d writes to the secret", s.sw.puts)
				}
			})
		}
	}
}

// Cut right after the deletion landed, before the OP says which keys went: the resume finds the keys gone, closes, and
// the secret is as the file says.
func TestSecretsPrune_ACutBetweenTheDeletionAndTheCloseEndsTheDeploy(t *testing.T) {
	s := secretsCutSvc(t)
	s.sw.killAfterPut = 2 // the sync is the first write, the deletion the second
	opID := s.dies(t)
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "NEW_KEY"}) {
		t.Fatalf("setup: keys = %v", got)
	}
	s.sw.killAfterPut = 0
	s.refreshSecrets()

	s.requireResumed(t, opID)
}
