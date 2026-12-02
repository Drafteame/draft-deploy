package exit

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

func TestExitCommandIsWired(t *testing.T) {
	if GetCmd().Use != "exit" || GetCmd().RunE == nil || GetCmd().Flags().Lookup("service-name") == nil {
		t.Fatal("exit command is not wired")
	}
}

// Without the recoverable mode it stops before any AWS client exists.
func TestExitCommandDisabledMode(t *testing.T) {
	t.Setenv(recovery.EnvStateTable, "")
	t.Setenv(recovery.EnvPackageBucket, "")
	old := recovery.Flags
	recovery.Flags = recovery.Config{}
	t.Cleanup(func() { recovery.Flags = old })

	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "orders", "--stage", "dev"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "recoverable mode is not active") {
		t.Fatalf("err = %v", err)
	}
}
