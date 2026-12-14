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

// --allow-iam-removal and --reason are local flags of deploy that fill the action's
// Options; they default to off, so the classic invocation is unchanged.
func TestAllowIAMRemovalFlagFillsTheOptions(t *testing.T) {
	old := opts
	t.Cleanup(func() { opts = old })

	f := GetCmd().Flags()
	for _, name := range []string{"allow-iam-removal", "reason"} {
		if f.Lookup(name) == nil {
			t.Fatalf("deploy has no --%s", name)
		}
	}
	if f.Lookup("allow-iam-removal").DefValue != "false" || f.Lookup("reason").DefValue != "" {
		t.Fatal("the new flags must default to off")
	}
	if err := f.Parse([]string{"--allow-iam-removal", "--reason", "drop s3:PutObject"}); err != nil {
		t.Fatal(err)
	}
	if !opts.AllowIAMRemoval || opts.AdoptReason != "drop s3:PutObject" || opts.AdoptDrift {
		t.Fatalf("options = %+v", opts)
	}
}
