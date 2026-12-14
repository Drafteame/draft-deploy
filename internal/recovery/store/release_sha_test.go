package store

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

func TestValidateReleaseSHA(t *testing.T) {
	t.Parallel()
	for sha, ok := range map[string]bool{
		testSHA: true, strings.Repeat("ab", 32): true,
		"": false, testSHA[:39]: false, testSHA + "0": false, strings.ToUpper(testSHA): false, "g" + testSHA[1:]: false,
		strings.Repeat("a", 50): false, " " + testSHA: false, testSHA + "\n": false,
	} {
		if err := ValidateReleaseSHA(sha); (err == nil) != ok || (err != nil && !errors.Is(err, ErrInvalidInput)) {
			t.Errorf("ValidateReleaseSHA(%q) = %v, want ok=%v", sha, err, ok)
		}
	}
}

// OP#op-0 is created with the SHA, written once with the creation; an invalid one
// builds nothing and the reservation is left untouched.
func TestFinishOnboardWritesTheReleaseSHAOnceAndRefusesAnInvalidOne(t *testing.T) {
	t.Parallel()
	s, fake, _ := newTestStore(t)
	res, _, err := s.ReserveOnboard(t.Context(), testPK, "exec-1", "1/1")
	if err != nil {
		t.Fatal(err)
	}
	rows := fake.Len()
	for _, bad := range []string{"", testSHA[:39], strings.ToUpper(testSHA)} {
		if _, err := s.FinishOnboard(t.Context(), testPK, res, onboardRef("b1"), onboardRef("b1").URI, bad); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("sha %q: err = %v", bad, err)
		}
		if fake.Len() != rows {
			t.Fatalf("sha %q: rows %d -> %d", bad, rows, fake.Len())
		}
	}
	if _, err := s.FinishOnboard(t.Context(), testPK, res, onboardRef("b1"), onboardRef("b1").URI, testSHA); err != nil {
		t.Fatal(err)
	}
	if op := mustGetOp(t, s, OnboardOpID); op.ReleaseSHA != testSHA {
		t.Fatalf("op-0 ReleaseSHA = %q", op.ReleaseSHA)
	}
}

// An OP row written before the field existed decodes with ReleaseSHA "".
func TestGetOpOfARowWithoutReleaseSHADecodesEmpty(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	op := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-old")}, Kind: model.OpKindDeploy, Status: model.OpPending, Direction: model.DirectionForward, Revision: 1}
	if _, err := s.TransactInfo(t.Context(), Create(op)); err != nil {
		t.Fatal(err)
	}
	if got := mustGetOp(t, s, "op-old"); got.ReleaseSHA != "" || got.Kind != model.OpKindDeploy {
		t.Fatalf("op = %+v", got)
	}
}

// The release version of an OP round trips through the store, and a row written without it (every older operation) still reads.
func TestOpReleaseVersionRoundTripAndOldRowsStillRead(t *testing.T) {
	t.Parallel()
	s, _, _ := newTestStore(t)
	with, without := testOp("op-with", 1, model.OpRunning), testOp("op-without", 2, model.OpRunning)
	with.ReleaseVersion = "v1.2.3"
	mustDo(t, s, Create(with))
	mustDo(t, s, Create(without))
	if got := mustGetOp(t, s, "op-with").ReleaseVersion; got != "v1.2.3" {
		t.Fatalf("releaseVersion = %q, want v1.2.3", got)
	}
	if got := mustGetOp(t, s, "op-without").ReleaseVersion; got != "" {
		t.Fatalf("releaseVersion = %q, want none", got)
	}
}
