package prepare

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

func TestBucketFlagWinsOverEnv(t *testing.T) {
	t.Parallel()
	env := func(string) string { return "env-bkt" }
	if got := recovery.ResolveBucket(recovery.Config{PackageBucket: " flag-bkt "}, env); got != "flag-bkt" {
		t.Fatalf("got %q", got)
	}
	if got := recovery.ResolveBucket(recovery.Config{}, env); got != "env-bkt" {
		t.Fatalf("got %q", got)
	}
}

func TestBucketDoesNotNeedStateTable(t *testing.T) {
	t.Parallel()
	got := recovery.ResolveBucket(recovery.Config{PackageBucket: "only-bucket"}, func(string) string { return "" })
	if got != "only-bucket" {
		t.Fatalf("got %q", got)
	}
}

func TestStateTableFlagWinsOverEnv(t *testing.T) {
	t.Parallel()
	env := func(string) string { return "env-tbl" }
	if stateTable(" f ", env) != "f" || stateTable("", env) != "env-tbl" || stateTable("", func(string) string { return "" }) != "" {
		t.Fatal("unexpected resolution")
	}
}
