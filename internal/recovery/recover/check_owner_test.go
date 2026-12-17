package recover

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func ownerOpts(tool string, reonboard bool) CheckOwnerOptions {
	return CheckOwnerOptions{Service: "orders", Stage: "dev", Tool: tool, Reonboard: reonboard}
}

func exitedFixture(t *testing.T) *exitFix {
	t.Helper()
	f := exitFixture(t)
	if err := RunExit(t.Context(), f.env, exitOpts); err != nil {
		t.Fatal(err)
	}
	f.out.Reset()
	return f
}

// otherService: the credentials are those of an account where the service has no ledger row.
func otherService(f *exitFix) {
	f.env.Identity = func(context.Context) (string, string, error) { return "999999999999", "us-east-2", nil }
}

func TestCheckOwnerPasses(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *exitFix)
		opts  CheckOwnerOptions
		want  string
	}{
		{"draft-deploy, active ledger", func(*exitFix) {}, ownerOpts(ToolDraftDeploy, false), "draft-deploy owns it (generation 3)"},
		{"serverless, exited", func(f *exitFix) { *f = *exitedFixture(t) }, ownerOpts(ToolServerless, false), "Serverless owns it"},
		{"serverless, no ledger", otherService, ownerOpts(ToolServerless, false), "Serverless owns it"},
		{"draft-deploy, exited, --reonboard", func(f *exitFix) { *f = *exitedFixture(t) }, ownerOpts(ToolDraftDeploy, true), "draft-deploy owns it" /* row still exited */},
		{"draft-deploy, no ledger, no stack (new service)", func(f *exitFix) { otherService(f); f.cfn.RemoveStack("orders-dev") }, ownerOpts(ToolDraftDeploy, false), "new service"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := exitFixture(t)
			c.setup(f)
			if err := RunCheckOwner(t.Context(), f.env, c.opts); err != nil {
				t.Fatalf("err = %v", err)
			}
			if !strings.Contains(f.out.String(), c.want) {
				t.Fatalf("output %q, want %q", f.out, c.want)
			}
		})
	}
}

func TestCheckOwnerFailsClosed(t *testing.T) {
	cases := []struct {
		name  string
		setup func(f *exitFix)
		opts  CheckOwnerOptions
		want  string
	}{
		{"serverless, active ledger", func(*exitFix) {}, ownerOpts(ToolServerless, false), "draft-deploy still owns it"},
		{"draft-deploy, exited, no --reonboard", func(f *exitFix) { *f = *exitedFixture(t) }, ownerOpts(ToolDraftDeploy, false), "deploy --reonboard"},
		{"draft-deploy, no ledger, Serverless stack exists", otherService, ownerOpts(ToolDraftDeploy, false), "Migrate it first"},
		{"draft-deploy, no ledger, stack unreadable", func(f *exitFix) { otherService(f); f.env.CFN = failCFN{err: errors.New("AccessDenied")} }, ownerOpts(ToolDraftDeploy, false), "could not be read"},
		{"ledger unreadable", func(f *exitFix) {
			f.env.Identity = func(context.Context) (string, string, error) { return "", "", errors.New("no creds") }
		}, ownerOpts(ToolServerless, false), "no creds"},
		{"unknown tool", func(*exitFix) {}, ownerOpts("sam", false), "--tool must be"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := exitFixture(t)
			c.setup(f)
			err := RunCheckOwner(t.Context(), f.env, c.opts)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
			if f.out.Len() != 0 {
				t.Fatalf("output on a failure: %s", f.out)
			}
		})
	}
}

// The check never needs the stack when the row exists, and never writes.
func TestCheckOwnerWithARowDoesNotReadTheStack(t *testing.T) {
	f := exitFixture(t)
	f.env.CFN = failCFN{err: errors.New("must not be called")}
	if err := RunCheckOwner(t.Context(), f.env, ownerOpts(ToolDraftDeploy, false)); err != nil {
		t.Fatal(err)
	}
	f.requireNotExited(t)
}

// A refusal is a RefusedError (exit ExitOwnerRefused); a ledger or stack that cannot be read is not.
func TestCheckOwnerRefusalIsDistinctFromAReadError(t *testing.T) {
	refusals := []struct {
		name  string
		setup func(f *exitFix)
		opts  CheckOwnerOptions
	}{
		{"serverless, active ledger", func(*exitFix) {}, ownerOpts(ToolServerless, false)},
		{"draft-deploy, exited, no --reonboard", func(f *exitFix) { *f = *exitedFixture(t) }, ownerOpts(ToolDraftDeploy, false)},
		{"draft-deploy, no ledger, Serverless stack exists", otherService, ownerOpts(ToolDraftDeploy, false)},
	}
	for _, c := range refusals {
		t.Run("refused: "+c.name, func(t *testing.T) {
			f := exitFixture(t)
			c.setup(f)
			err := RunCheckOwner(t.Context(), f.env, c.opts)
			var refused *RefusedError
			if !errors.As(err, &refused) || !errors.Is(err, ErrOwnerMismatch) {
				t.Fatalf("err = %v, want a RefusedError", err)
			}
		})
	}
	reads := []struct {
		name  string
		setup func(f *exitFix)
		opts  CheckOwnerOptions
	}{
		{"ledger unreadable", func(f *exitFix) {
			f.env.Identity = func(context.Context) (string, string, error) { return "", "", errors.New("no creds") }
		}, ownerOpts(ToolServerless, false)},
		{"draft-deploy, no ledger, stack unreadable", func(f *exitFix) { otherService(f); f.env.CFN = failCFN{err: errors.New("AccessDenied")} }, ownerOpts(ToolDraftDeploy, false)},
		{"unknown tool", func(*exitFix) {}, ownerOpts("sam", false)},
	}
	for _, c := range reads {
		t.Run("read error: "+c.name, func(t *testing.T) {
			f := exitFixture(t)
			c.setup(f)
			err := RunCheckOwner(t.Context(), f.env, c.opts)
			var refused *RefusedError
			if err == nil || errors.As(err, &refused) {
				t.Fatalf("err = %v, want a non-refusal error", err)
			}
		})
	}
}
