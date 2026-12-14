package run

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// contract-14: Op.ReleaseSHA is written ONCE, when the OP row is created, in the
// same transaction as the reservation, and never modified afterwards.

func TestRunWritesReleaseSHAInTheOpAtAcquire(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	if s.Op.ReleaseSHA != rSHA {
		t.Fatalf("session op ReleaseSHA = %q, want %q", s.Op.ReleaseSHA, rSHA)
	}
	op, err := e.store.GetOp(t.Context(), rPK, s.Op.SK[len("OP#"):]) // read back through the store
	if err != nil || op.ReleaseSHA != rSHA {
		t.Fatalf("stored op ReleaseSHA = %q (%v), want %q", op.ReleaseSHA, err, rSHA)
	}
}

// A missing or invalid SHA is refused BEFORE anything is reserved: zero rows, zero
// AWS calls, with or without a STATE (the onboarding is not started either).
func TestRunRefusesAMissingOrInvalidReleaseSHAWritingNothing(t *testing.T) {
	long := strings.Repeat("a", 64)
	for name, sha := range map[string]string{
		"empty": "", "short": rSHA[:39], "uppercase": strings.ToUpper(rSHA), "non hex": "z" + rSHA[1:],
		"41 chars": rSHA + "a", "between 40 and 64": long[:50], "padded": " " + rSHA,
	} {
		for _, withState := range []bool{true, false} {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.serverlessFn("a", "code-a")
				if withState {
					e.seedService()
				}
				h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
				rows, objs, calls := e.ddb.Len(), e.s3.ObjectCount(rBucket), e.mutations()+e.lam.CallCount("GetFunction")+e.lam.CallCount("GetAlias")
				in := e.input(h, "x1")
				in.ReleaseSHA = sha
				if _, err := Run(t.Context(), e.deps(), in); !errors.Is(err, ErrInvalidInput) {
					t.Fatalf("Run = %v, want ErrInvalidInput", err)
				}
				if e.ddb.Len() != rows || e.s3.ObjectCount(rBucket) != objs {
					t.Fatalf("rows %d -> %d, objects %d -> %d: something was written", rows, e.ddb.Len(), objs, e.s3.ObjectCount(rBucket))
				}
				if got := e.mutations() + e.lam.CallCount("GetFunction") + e.lam.CallCount("GetAlias"); got != calls {
					t.Fatalf("AWS calls %d -> %d", calls, got)
				}
			})
		}
	}
}

// A 64 character SHA (SHA-256 repository) is accepted and recorded as is.
func TestRunAcceptsASHA256ReleaseSHA(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.input(h, "x1")
	in.ReleaseSHA = strings.Repeat("0f", 32)
	s := mustRun(t, e, in)
	if op, err := e.store.GetOp(t.Context(), rPK, s.Op.SK[len("OP#"):]); err != nil || op.ReleaseSHA != in.ReleaseSHA {
		t.Fatalf("stored = %q (%v)", op.ReleaseSHA, err)
	}
}

// The field survives every way the operation ends: it is not touched by the close
// (SUCCEEDED), the block (BLOCKED) or the rollback close (ROLLED_BACK).
func TestReleaseSHAIsNeverChangedByCloseBlockOrRollback(t *testing.T) {
	t.Run("succeeded", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		_, res, err := execute(t, e, e.execInput(h, "x1"))
		if err != nil || res.Status != model.OpSucceeded {
			t.Fatalf("res %+v err %v", res, err)
		}
		requireOpSHA(t, e, res.OpID)
	})
	t.Run("blocked", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		e.blockHealth("a", "2")
		_, res, err := execute(t, e, e.execInput(h, "x1"))
		var be *BlockedError
		if !errors.As(err, &be) {
			t.Fatalf("err = %v", err)
		}
		requireOpSHA(t, e, res.OpID)
	})
	t.Run("rolled back", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.serverlessFn("old", "code-old")
		e.seedService()
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
		e.lam.RejectNext("DeleteFunction", errors.New("connection reset by peer"))
		_, res, err := execute(t, e, e.execInput(h, "x1"))
		var rb *RolledBackError
		if !errors.As(err, &rb) {
			t.Fatalf("err = %v", err)
		}
		requireOpSHA(t, e, res.OpID)
	})
}

func requireOpSHA(t *testing.T, e *env, opID string) {
	t.Helper()
	op, err := e.store.GetOp(t.Context(), rPK, opID)
	if err != nil || op.ReleaseSHA != rSHA {
		t.Fatalf("op %s ReleaseSHA = %q (%v), want %q: the field must survive the end of the operation", opID, op.ReleaseSHA, err, rSHA)
	}
}

// The first deploy of a service onboards it: OP#op-0 records the SHA of the process
// that created it, and the deploy's own OP records the same one.
func TestOnboardingRecordsReleaseSHAInOpZero(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(i64(model.OnboardGeneration), pkgFn{key: "a", code: "code-a2"})
	s := mustRun(t, e, e.input(h, "x1"))
	op0, err := e.store.GetOp(t.Context(), rPK, store.OnboardOpID)
	if err != nil || op0.ReleaseSHA != rSHA {
		t.Fatalf("OP#op-0 ReleaseSHA = %q (%v), want %q", op0.ReleaseSHA, err, rSHA)
	}
	if s.Op.ReleaseSHA != rSHA {
		t.Fatalf("deploy op ReleaseSHA = %q", s.Op.ReleaseSHA)
	}
}

// Onboard on its own: an invalid SHA is refused before the reservation (no STATE,
// no OP, no Lambda write, no baseline).
func TestOnboardRefusesAnInvalidReleaseSHAWritingNothing(t *testing.T) {
	for _, sha := range []string{"", rSHA[:39], strings.ToUpper(rSHA), "z" + rSHA[1:]} {
		e := newOnbEnv(t, "svc-a")
		in := e.input("exec-1")
		in.ReleaseSHA = sha
		if _, err := Onboard(t.Context(), e.deps(), in); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("sha %q: Onboard = %v, want ErrInvalidInput", sha, err)
		}
		if e.ddb.Len() != 0 || e.s3.ObjectCount(onbBucket) != 0 || e.lambdaWrites() != len(e.fnames) {
			t.Fatalf("sha %q: rows %d objects %d lambda writes %d: something was written", sha, e.ddb.Len(), e.s3.ObjectCount(onbBucket), e.lambdaWrites())
		}
	}
}

func TestOnboardWritesTheReleaseSHAInOpZero(t *testing.T) {
	e := newOnbEnv(t, "svc-a")
	if _, err := Onboard(t.Context(), e.deps(), e.input("exec-1")); err != nil {
		t.Fatal(err)
	}
	op, err := e.store.GetOp(t.Context(), onbPK, store.OnboardOpID)
	if err != nil || op.ReleaseSHA != rSHA {
		t.Fatalf("OP#op-0 ReleaseSHA = %q (%v)", op.ReleaseSHA, err)
	}
}
