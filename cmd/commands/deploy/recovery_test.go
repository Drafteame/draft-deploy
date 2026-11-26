package deploy

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

// The hook is built when the command runs, after cobra parsed the flags, and it
// carries them; without a state table and a package bucket it is not Enabled, which
// is what keeps it inert.
func TestRecoveryHookCarriesTheParsedFlagsAndIsOffByDefault(t *testing.T) {
	old := recovery.Flags
	t.Cleanup(func() { recovery.Flags = old })

	recovery.Flags = recovery.Config{}
	h := recoveryHook()
	cfg, err := recovery.Resolve(h.Flags, func(string) string { return "" })
	if err != nil || cfg.Enabled() {
		t.Fatalf("no flags: enabled=%v err=%v", cfg.Enabled(), err)
	}
	recovery.Flags = recovery.Config{StateTable: "t", PackageBucket: "b", RequestID: "r"}
	h = recoveryHook()
	if h.Flags != recovery.Flags || h.Getenv == nil || h.Package == nil {
		t.Fatalf("hook = %+v", h)
	}
}
