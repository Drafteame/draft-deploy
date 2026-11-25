package prepare

import "testing"

func TestBucketFlagWinsOverEnv(t *testing.T) {
	t.Parallel()
	env := func(string) string { return "env-bkt" }
	if got := bucket(" flag-bkt ", env); got != "flag-bkt" {
		t.Fatalf("got %q", got)
	}
	if got := bucket("", env); got != "env-bkt" {
		t.Fatalf("got %q", got)
	}
}

func TestBucketDoesNotNeedStateTable(t *testing.T) {
	t.Parallel()
	if got := bucket("only-bucket", func(string) string { return "" }); got != "only-bucket" {
		t.Fatalf("got %q", got)
	}
}
