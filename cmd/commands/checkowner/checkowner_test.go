package checkowner

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

func TestCheckOwnerCommandIsWired(t *testing.T) {
	c := GetCmd()
	if c.Use != "check-owner" || c.RunE == nil || c.Flags().Lookup("service-name") == nil || c.Flags().Lookup("tool") == nil {
		t.Fatal("check-owner command is not wired")
	}
}

// Without the recoverable mode it stops before any AWS client exists.
func TestCheckOwnerCommandDisabledMode(t *testing.T) {
	t.Setenv(recovery.EnvStateTable, "")
	t.Setenv(recovery.EnvPackageBucket, "")
	old := recovery.Flags
	recovery.Flags = recovery.Config{}
	t.Cleanup(func() { recovery.Flags = old })

	cmd := newCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"--service-name", "orders", "--stage", "dev", "--tool", "serverless"})
	if err := cmd.ExecuteContext(t.Context()); err == nil || !strings.Contains(err.Error(), "recoverable mode is not active") {
		t.Fatalf("err = %v", err)
	}
}
