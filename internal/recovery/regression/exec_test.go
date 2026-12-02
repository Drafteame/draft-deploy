package regression

import (
	"context"
	"reflect"
	"testing"

	deployaction "github.com/Drafteame/draft-deploy/internal/actions/deploy"
)

// TestExecPublicSignatureIsUnchanged: Exec keeps the signature cmd/ calls.
func TestExecPublicSignatureIsUnchanged(t *testing.T) {
	var _ func(context.Context, deployaction.Options) error = deployaction.Exec
	want := reflect.TypeOf(func(context.Context, deployaction.Options) error { return nil })
	if got := reflect.TypeOf(deployaction.Exec); got != want {
		t.Fatalf("Exec has type %v, want %v", got, want)
	}
}
