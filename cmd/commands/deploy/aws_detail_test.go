package deploy

import (
	"fmt"
	"strings"
	"testing"

	"github.com/aws/smithy-go"
)

func TestEndOfDeployShowsAWSMessage(t *testing.T) {
	err := fmt.Errorf("engine: step 23 FAILED: PutTargets: %w", &smithy.GenericAPIError{Code: "ValidationException", Message: "Parameter Id is invalid"})
	_, line, _ := endOfDeploy(err)
	if !strings.Contains(line, "[aws ValidationException: Parameter Id is invalid]") {
		t.Fatalf("line = %q", line)
	}
}

func TestEndOfDeployWithoutAWSKeepsLine(t *testing.T) {
	_, line, _ := endOfDeploy(fmt.Errorf("boom"))
	if line != "deploy failed: boom" {
		t.Fatalf("line = %q", line)
	}
}
