package run

import (
	"context"
	"reflect"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// DEV-898: a process whose own clock still says the lease is fine (it was paused, or its clock is behind) passes
// Lease.Guard, which never calls DynamoDB. Another process already took the service over. Right before it destroys
// something (here the prune of old versions), the strong guard reads STATE and the DeleteFunction is never sent.
func TestPruneOfAProcessThatDoesNotKnowItLostTheLeaseNeverSendsDeleteFunction(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.extraVersions(t, "a", 5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.KeepVersions = 2
	var calls atomic.Int32
	deps := e.cdlDeps(func(l awsapi.Lambda) awsapi.Lambda { return cdlLambda{Lambda: l, calls: &calls} })
	var s *Session
	deps.Clients.Aliases = &cdlTakeOverOnPrune{e: e, t: t, session: &s, served: func() string { return e.aliasVersion(t, "a") }}
	s, err := Run(t.Context(), deps, in)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	versions := e.versionsOf(t, "a")

	_, err = s.Execute()

	if !deps.Clients.Aliases.(*cdlTakeOverOnPrune).took {
		t.Fatal("the takeover never happened: the scenario proves nothing")
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the process that lost the lease sent DeleteFunction %d time(s) from the prune", n)
	}
	if got := e.versionsOf(t, "a"); !reflect.DeepEqual(got, append(slices.Clone(versions), "7")) {
		t.Fatalf("versions = %v, want %v plus the published 7: nothing was pruned", got, versions)
	}
	t.Logf("Execute ended with: %v", err)
}

// cdlTakeOverOnPrune is the alias lister of a process that, the first time it is asked for aliases after the alias of
// "a" serves the new version (the prune), has just been replaced by another process. The thief's clock is ahead, so
// the takeover is valid for DynamoDB, and the zombie's clock and renewer do not move: it does not know.
type cdlTakeOverOnPrune struct {
	e       *env
	t       *testing.T
	session **Session
	served  func() string
	took    bool
}

func (g *cdlTakeOverOnPrune) ListAliases(ctx context.Context, in *lambda.ListAliasesInput, o ...func(*lambda.Options)) (*lambda.ListAliasesOutput, error) {
	if !g.took && g.served() == "7" {
		g.took = true
		(*g.session).renewer.Stop()
		thief := g.e.cdbSkewStore(g.t, store.LeaseDuration+60e9)
		other, err := store.NewOwner(9999, 1, "thief")
		if err != nil {
			g.t.Fatal(err)
		}
		if _, err := thief.TakeOver(g.t.Context(), rPK, other); err != nil {
			g.t.Fatalf("takeover: %v", err)
		}
	}
	return stubAliases{}.ListAliases(ctx, in, o...)
}
