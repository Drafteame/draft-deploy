package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/prune"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// versionsOf lists the published versions of a function.
func (e *env) versionsOf(t *testing.T, key string) []string {
	t.Helper()
	out, err := e.lam.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: ptr(e.names[key])})
	if err != nil {
		t.Fatal(err)
	}
	var vs []string
	for _, v := range out.Versions {
		if n := ptrVal(v.Version); n != "$LATEST" {
			vs = append(vs, n)
		}
	}
	return vs
}

// extraVersions publishes n more versions that nothing serves (a description change
// makes each one new: the fake, like Lambda, publishes nothing when nothing changed).
func (e *env) extraVersions(t *testing.T, key string, n int) {
	t.Helper()
	for i := range n {
		if _, err := e.lam.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: ptr(e.names[key]), Description: ptr(fmt.Sprintf("v%d", i))}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.lam.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: ptr(e.names[key])}); err != nil {
			t.Fatal(err)
		}
	}
}

func ptrVal[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}

// X9 runs before the close, never deletes what an alias serves, the baseline's
// version (the rollback target until the close) or the most recent ones, and a
// failure of it never fails the deploy.
func TestExecutePrunesOldVersionsAndKeepsBaselineAndAliasVersions(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()            // version 1, alias live -> 1, baseline generation 1
	e.extraVersions(t, "a", 5) // versions 2..6, not served
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.KeepVersions = 2
	_, res, err := execute(t, e, in)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if res.Status != model.OpSucceeded {
		t.Fatalf("result = %+v", res)
	}
	got := e.versionsOf(t, "a")
	// 7 is the new one (alias), 6 is the second most recent, 1 is the old baseline.
	if want := []string{"1", "6", "7"}; !slices.Equal(got, want) {
		t.Fatalf("versions after prune = %v, want %v", got, want)
	}
	if res.Warnings != nil {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

// With KeepVersions 0 nothing is pruned (the CLI's --keep-versions 0).
func TestExecuteDoesNotPruneWhenKeepVersionsIsZero(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.extraVersions(t, "a", 5)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.KeepVersions = 0
	if _, _, err := execute(t, e, in); err != nil {
		t.Fatal(err)
	}
	if n := len(e.versionsOf(t, "a")); n != 7 {
		t.Fatalf("%d versions, want all 7", n)
	}
}

// A prune that fails is a warning, never a failed deploy.
func TestExecutePruneFailureIsAWarningNotAFailure(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	e.extraVersions(t, "a", 3)
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in := e.execInput(h, "x1")
	in.KeepVersions = 1
	e.lam.RejectNext("DeleteFunction", errors.New("AccessDenied"))
	_, res, err := execute(t, e, in)
	if err != nil || res.Status != model.OpSucceeded || len(res.Warnings) == 0 {
		t.Fatalf("err %v result %+v", err, res)
	}
}

// Every delete of X9 goes through the lease Guard (rule 5): Prune calls AWS
// outside the step engine, so the guard is the only thing that stops a process
// that lost its lease.
func TestGuardedDeleterRefusesWithoutAGuard(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	called := false
	d := guardedDeleter{del: spyDeleter{&called}, guard: func() error { return store.ErrLeaseLost }}
	if _, err := d.DeleteFunction(context.Background(), &lambda.DeleteFunctionInput{FunctionName: ptr("f")}); !errors.Is(err, store.ErrLeaseLost) || called {
		t.Fatalf("err %v, delete reached AWS: %v", err, called)
	}
	var _ prune.Deleter = d
}

type spyDeleter struct{ called *bool }

func (s spyDeleter) DeleteFunction(context.Context, *lambda.DeleteFunctionInput, ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	*s.called = true
	return &lambda.DeleteFunctionOutput{}, nil
}
