package planner

import (
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

func TestStalePackageIsRejected(t *testing.T) {
	t.Parallel()
	err := CheckGeneration(12, 13)
	if !errors.Is(err, ErrStalePackage) {
		t.Fatalf("CheckGeneration(12, 13) = %v, want ErrStalePackage", err)
	}
	var stale *StalePackageError
	if !errors.As(err, &stale) || stale.Base != 12 || stale.Current != 13 {
		t.Fatalf("error = %#v, want StalePackageError{Base: 12, Current: 13}", err)
	}
	if !strings.Contains(err.Error(), "reauthorize") {
		t.Fatalf("message %q must point to reauthorize", err.Error())
	}
	if errors.Is(err, ErrGenerationIntegrity) {
		t.Fatal("a stale package is not an integrity error")
	}
}

func TestGenerationBaseEqualsCurrentPasses(t *testing.T) {
	t.Parallel()
	for _, g := range []int64{0, 1, 12} {
		if err := CheckGeneration(g, g); err != nil {
			t.Fatalf("CheckGeneration(%d, %[1]d) = %v, want nil", g, err)
		}
	}
}

func TestGenerationBaseAheadOfCurrentIsIntegrityError(t *testing.T) {
	t.Parallel()
	err := CheckGeneration(14, 13)
	if !errors.Is(err, ErrGenerationIntegrity) {
		t.Fatalf("CheckGeneration(14, 13) = %v, want ErrGenerationIntegrity", err)
	}
	if errors.Is(err, ErrStalePackage) {
		t.Fatal("base > current must not look like a stale package: reauthorize would not fix it")
	}
}

func TestGenerationNegativeIsIntegrityError(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]int64{{-1, 3}, {3, -1}} {
		if err := CheckGeneration(c[0], c[1]); !errors.Is(err, ErrGenerationIntegrity) {
			t.Fatalf("CheckGeneration(%d, %d) = %v, want ErrGenerationIntegrity", c[0], c[1], err)
		}
	}
}

func TestGenerationCheckOpUsesOpBaseAndStateGeneration(t *testing.T) {
	t.Parallel()
	state := model.State{Generation: 13}
	if err := CheckOpGeneration(model.Op{BaseGeneration: 13}, state); err != nil {
		t.Fatalf("current op: %v", err)
	}
	if err := CheckOpGeneration(model.Op{BaseGeneration: 12}, state); !errors.Is(err, ErrStalePackage) {
		t.Fatalf("old op: %v, want ErrStalePackage", err)
	}
}

func TestStalePackageMessageWarnsAboutReplan(t *testing.T) {
	t.Parallel()
	msg := CheckGeneration(12, 13).Error()
	for _, want := range []string{"generation 12", "generation 13", "nothing was changed in AWS", "reauthorize", "recomputed", "does not refresh"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("message %q lacks %q", msg, want)
		}
	}
}

func TestGenerationNeedsReplanWhenReauthorized(t *testing.T) {
	t.Parallel()
	if NeedsReplan(model.Op{}) {
		t.Fatal("an op never reauthorized must not force a replan")
	}
	if !NeedsReplan(model.Op{ReauthorizedBy: "nico", ReauthorizedFromGeneration: 12}) {
		t.Fatal("a reauthorized op must be replanned")
	}
}

func i64(v int64) *int64 { return &v }

// TestStalePackagePreparedBeforeAnotherDeploy: prepare read generation N, another
// deploy raised the service to N+1: the package is rejected when the op is created.
func TestStalePackagePreparedBeforeAnotherDeploy(t *testing.T) {
	t.Parallel()
	m := model.Manifest{BaseGeneration: i64(12)}
	if base, err := CheckManifestGeneration(m, 12); err != nil || base != 12 {
		t.Fatalf("same generation: base=%d err=%v", base, err)
	}
	base, err := CheckManifestGeneration(m, 13)
	var stale *StalePackageError
	if !errors.As(err, &stale) || stale.Base != 12 || stale.Current != 13 || base != 12 {
		t.Fatalf("base=%d err=%v, want StalePackageError{12, 13} and base 12", base, err)
	}
}

// TestManifestWithoutBaseGenerationKeepsCurrentBehavior: nil takes the
// generation current at the start of the op and cannot be stale.
func TestManifestWithoutBaseGenerationKeepsCurrentBehavior(t *testing.T) {
	t.Parallel()
	base, from := ManifestBase(model.Manifest{}, 13)
	if base != 13 || from {
		t.Fatalf("base=%d fromManifest=%v, want 13 false", base, from)
	}
	if b, err := CheckManifestGeneration(model.Manifest{}, 13); err != nil || b != 13 {
		t.Fatalf("base=%d err=%v", b, err)
	}
	if base, from := ManifestBase(model.Manifest{BaseGeneration: i64(0)}, 13); base != 0 || !from {
		t.Fatalf("an explicit 0 (prepare saw no STATE) is a value: base=%d from=%v", base, from)
	}
}

func TestStalePackageIsClassifiedAsConflict(t *testing.T) {
	t.Parallel()
	if got := telemetry.ClassifyError(CheckGeneration(12, 13)); got != telemetry.ClassConflict {
		t.Fatalf("class = %q, want conflict", got)
	}
	if got := telemetry.ClassifyError(CheckGeneration(14, 13)); got == telemetry.ClassConflict {
		t.Fatalf("an integrity error must not be a conflict")
	}
}
