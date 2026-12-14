package prune

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// scriptedDeleter answers each DeleteFunction with the next error of errs (nil once they run out) and counts the calls.
type scriptedDeleter struct {
	errs  []error
	calls int
}

func (s *scriptedDeleter) DeleteFunction(context.Context, *lambda.DeleteFunctionInput, ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	s.calls++
	if s.calls <= len(s.errs) {
		return nil, s.errs[s.calls-1]
	}
	return &lambda.DeleteFunctionOutput{}, nil
}

func throttled() error { return &lambdatypes.TooManyRequestsException{} }

func TestDeleteVersionRetriesOnlyThrottles(t *testing.T) {
	deleteBackoff = time.Millisecond
	t.Cleanup(func() { deleteBackoff = 500 * time.Millisecond })
	boom := errors.New("boom")
	for _, tc := range []struct {
		name        string
		errs        []error
		wantCalls   int
		wantDeleted bool
		wantFailed  bool
	}{
		{"throttle once then success", []error{throttled()}, 2, true, false},
		{"throttle twice then success", []error{throttled(), throttled()}, 3, true, false},
		{"throttled 3 times gives up", []error{throttled(), throttled(), throttled(), throttled()}, 3, false, true},
		{"other error is not retried", []error{boom}, 1, false, true},
		{"not found is not retried and not a failure", []error{&lambdatypes.ResourceNotFoundException{}}, 1, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &scriptedDeleter{errs: tc.errs}
			deleted, failed := deleteVersion(context.Background(), d, "fn", "7")
			if d.calls != tc.wantCalls || deleted != tc.wantDeleted || (failed != nil) != tc.wantFailed {
				t.Fatalf("calls=%d deleted=%v failed=%v, want %d %v %v", d.calls, deleted, failed, tc.wantCalls, tc.wantDeleted, tc.wantFailed)
			}
		})
	}
}

func TestDeleteVersionStopsRetryingWhenTheContextEnds(t *testing.T) {
	deleteBackoff = time.Hour
	t.Cleanup(func() { deleteBackoff = 500 * time.Millisecond })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	d := &scriptedDeleter{errs: []error{throttled(), throttled()}}
	if _, failed := deleteVersion(ctx, d, "fn", "7"); failed == nil || d.calls != 1 {
		t.Fatalf("calls=%d failed=%v, want 1 call and a failure", d.calls, failed)
	}
}

func TestSummaryNamesTheFirstFailure(t *testing.T) {
	r := Result{Function: "fn", Deleted: []string{"1"}, Failed: []DeleteFailure{{Version: "3", Err: errors.New("first")}, {Version: "4", Err: errors.New("second")}}}
	got := r.Summary()
	if !strings.Contains(got, "failed 2 (first: version 3: first)") || strings.Contains(got, "second") {
		t.Fatalf("Summary = %q", got)
	}
	if got := (Result{Function: "fn"}).Summary(); got != "fn: deleted 0, protected 0, failed 0" {
		t.Fatalf("Summary without failures = %q", got)
	}
}
