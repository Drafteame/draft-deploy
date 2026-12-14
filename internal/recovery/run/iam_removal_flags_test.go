package run

// End to end for `deploy --allow-iam-removal --reason` (SPEC L5, CH-08.2): the whole deploy
// (Deploy) over the fakes of the testkit and the chiWorld role. The service has one
// function whose package is identical to what is live, and a managed role that has one
// permission more than the package asks for: the only change of the deploy is a removal.

import (
	"errors"
	"reflect"
	"sort"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// newRemovalOnlySvc is a role with s3:GetObject and s3:PutObject, a package that wants only
// s3:GetObject, and a function that is unchanged.
func newRemovalOnlySvc(t *testing.T) *chiSvc {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	w := newChiWorld()
	w.seedRole([]string{"lambda.amazonaws.com"}, map[string]map[string]any{"base": chiPolicy("s3:GetObject", "s3:PutObject")})
	return &chiSvc{e: e, w: w, hash: e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"}),
		policies: map[string]map[string]any{"base": chiPolicy("s3:GetObject")}}
}

// roleOnlyInput is the input with the managed role and nothing else (no HTTP API, no triggers).
func (s *chiSvc) roleOnlyInput(owner string, allow bool, reason string) Input {
	in := s.e.execInput(s.hash, owner)
	pol := map[string]config.PolicyConfig{}
	for n, d := range s.policies {
		pol[n] = config.PolicyConfig{Document: d}
	}
	in.IAM = &IAMDesired{Service: rService, Stage: rStage, Role: config.ResourceSpec{ManagedBy: config.ManagedBy, Name: "role"},
		Trust: []string{"lambda.amazonaws.com"}, Policies: pol}
	in.AllowIAMRemoval, in.IAMReason = allow, reason
	return in
}

// mutatingCalls is the sorted set of the calls that changed AWS in the world.
func (w *chiWorld) mutatingCalls() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for op, n := range w.calls {
		if chiMutating[op] && n > 0 {
			out = append(out, op)
		}
	}
	sort.Strings(out)
	return out
}

// Without the flag the removal is refused before anything is written: exit 2 (blocked),
// UNSUPPORTED_CHANGE, the rule's error, and nothing changed (role, Lambda, ledger, STATE).
// With the flag but no reason, or with the flag next to a change of code, it is refused the
// same way.
func TestIAMRemoval_RefusedWithoutTheFlagTheReasonOrWithOtherChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		allow  bool
		reason string
		code   bool
		want   error
	}{
		{"no flag", false, "", false, planner.ErrIAMRemoval},
		{"no flag, a reason alone", false, "unused", false, planner.ErrIAMRemoval},
		{"flag without reason", true, "  ", false, planner.ErrIAMReasonRequired},
		{"flag and a code change", true, "unused", true, planner.ErrIAMRemovalOnly},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRemovalOnlySvc(t)
			if tc.code {
				s.hash = s.e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
			}
			role, before := s.w.snapshot().Role, s.e.state(t)
			mutW, mutL := s.w.mutations(), s.e.mutations()

			rep, err := Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", tc.allow, tc.reason))

			var be *BlockedError
			if !errors.As(err, &be) || !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want a BlockedError wrapping %v", err, tc.want)
			}
			if rep.Result != "BLOCKED" || rep.Reason != string(model.BlockUnsupportedChange) || rep.ExitCode != ExitBlocked {
				t.Fatalf("report = %+v, want BLOCKED / UNSUPPORTED_CHANGE / exit %d", rep, ExitBlocked)
			}
			if s.w.mutations() != mutW || s.e.mutations() != mutL {
				t.Fatalf("something changed in AWS (world %d -> %d, Lambda %d -> %d)", mutW, s.w.mutations(), mutL, s.e.mutations())
			}
			if got := s.w.snapshot().Role; !reflect.DeepEqual(got, role) {
				t.Fatalf("the role changed: %v -> %v", role, got)
			}
			if rows := s.e.steps(t, rep.OperationID); len(rows) != 0 {
				t.Fatalf("%d step(s) in the ledger: the refusal must come before any step", len(rows))
			}
			if st := s.e.state(t); st.Generation != before.Generation || st.BaselineRef != before.BaselineRef {
				t.Fatalf("generation or baseline changed: %+v", st)
			}
		})
	}
}

// With the flag and a reason the deploy applies the removal and ONLY the removal: the role
// loses s3:PutObject through one policy write; no Lambda call is made (no code, no
// configuration, no version, no alias), no other service of the world is touched, and the
// ledger holds the ENSURE_IAM step alone.
func TestIAMRemoval_WithTheFlagAndAReasonOnlyTheRemovalIsApplied(t *testing.T) {
	s := newRemovalOnlySvc(t)
	mutL := s.e.mutations()
	versionBefore := s.e.aliasVersion(t, "a")

	rep, err := Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", true, "s3:PutObject is not used since v12"))
	if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}

	want := map[string]string{"base": `{"Statement":[{"Action":["s3:GetObject"],"Effect":"Allow","Resource":"*"}],"Version":"2012-10-17"}`, "trust": "lambda.amazonaws.com"}
	if got := s.w.snapshot().Role; !reflect.DeepEqual(got, want) {
		t.Fatalf("role = %v, want %v", got, want)
	}
	if got := s.w.mutatingCalls(); !reflect.DeepEqual(got, []string{"PutPolicy"}) {
		t.Fatalf("the world was changed by %v, want only PutPolicy", got)
	}
	if got := s.e.mutations(); got != mutL {
		t.Fatalf("%d Lambda mutation(s), want none", got-mutL)
	}
	if v := s.e.aliasVersion(t, "a"); v != versionBefore {
		t.Fatalf("alias moved %s -> %s", versionBefore, v)
	}
	kinds := stepKinds(s.e.steps(t, rep.OperationID))
	for _, k := range kinds {
		if k != model.StepEnsureIAM && k != model.StepValidateService {
			t.Fatalf("steps = %v, want only ENSURE_IAM (and the closing validation)", kinds)
		}
	}
	if !containsKind(kinds, model.StepEnsureIAM) {
		t.Fatalf("steps = %v, want ENSURE_IAM", kinds)
	}
}

func containsKind(kinds []model.StepKind, k model.StepKind) bool {
	for _, x := range kinds {
		if x == k {
			return true
		}
	}
	return false
}

// DEV-904: the reason and the actor of the removal are written in the OP before the first step (so a resume finds
// them). A deploy without the flag leaves both empty.
func TestIAMRemoval_TheReasonAndTheActorAreKeptInTheOperation(t *testing.T) {
	s := newRemovalOnlySvc(t)
	in := s.roleOnlyInput("x1", true, "s3:PutObject is not used since v12")
	in.IAMActor = telemetry.ActorHash("octocat")

	rep, err := Deploy(t.Context(), s.deps(), in)
	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}

	op, err := s.e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	if op.IAMRemovalReason != "s3:PutObject is not used since v12" || op.IAMRemovalActor != telemetry.ActorHash("octocat").String() {
		t.Fatalf("OP carries reason %q actor %q", op.IAMRemovalReason, op.IAMRemovalActor)
	}
	if op.Status != model.OpSucceeded || op.ClosedGeneration == 0 {
		t.Fatalf("the OP was not closed with the audit: %+v", op)
	}
}

func TestIAMRemoval_WithoutAnActorTheRoleOperatorSigns(t *testing.T) {
	s := newRemovalOnlySvc(t)

	rep, err := Deploy(t.Context(), s.deps(), s.roleOnlyInput("x1", true, "unused"))
	if err != nil {
		t.Fatal(err)
	}

	op, _ := s.e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if op.IAMRemovalActor != "role:operator" {
		t.Fatalf("actor = %q, want role:operator", op.IAMRemovalActor)
	}
}

func TestOrdinaryDeployLeavesTheIAMRemovalAuditEmpty(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	// An unchanged function: the same code is live, so the deploy closes without touching Lambda.
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a"})

	rep, err := Deploy(t.Context(), e.deps(), e.execInput(h, "x1"))
	if err != nil {
		t.Fatal(err)
	}

	op, _ := e.store.GetOp(t.Context(), rPK, rep.OperationID)
	if op.IAMRemovalReason != "" || op.IAMRemovalActor != "" {
		t.Fatalf("an ordinary deploy carries an IAM audit: %+v", op)
	}
}
