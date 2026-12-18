package deploy

import (
	"fmt"
	"testing"
)

// The allowlist, the redaction and the cut are tested in the triggers package (AWSDetail).
func TestEndOfDeployWithoutAWSKeepsLine(t *testing.T) {
	_, line, _ := endOfDeploy(fmt.Errorf("boom"))
	if line != "deploy failed: boom" {
		t.Fatalf("line = %q", line)
	}
}
