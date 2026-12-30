package outcome

import (
	"strings"
	"testing"
)

// A deploy that finds an operation left open by a run that stopped at a clean cut (DEV-1521) must name the operation, the
// commit it deployed and the run, and point to resume.
func TestBusyNamesAnInterruptedOperationAndItsCommitAndPointsToResume(t *testing.T) {
	f := Facts{
		Service: "admins", Stage: "dev",
		HolderOp: "op-613661c15b095ad1", HolderRun: "52528618364/1",
		HolderCommit: "ca9b9f0a4bed353aa796bbffe2ff7f69df99fa38", Interrupted: true,
	}
	_, why, action := Of(Busy, f)
	text := why + " " + action
	for _, want := range []string{"op-613661c15b095ad1", "ca9b9f0a4bed353aa796bbffe2ff7f69df99fa38", "52528618364/1", "interrupted", "resume", "recover_service.yml"} {
		if !strings.Contains(text, want) {
			t.Errorf("message %q does not name %q", text, want)
		}
	}
}
