package fakes_test

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation"
	"github.com/aws/aws-sdk-go-v2/service/cloudformation/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const repo = "Drafteame/platform-test"

func TestGitHubRunStatus(t *testing.T) {
	t.Parallel()
	g := fakes.NewGitHub()
	g.SetRun(repo, 4821, 1, awsapi.RunInProgress)
	got, err := g.RunAttemptStatus(t.Context(), repo, 4821, 1)
	if err != nil || got != awsapi.RunInProgress {
		t.Fatalf("status = %q, %v", got, err)
	}
	g.SetRun(repo, 4821, 1, awsapi.RunCompleted)
	if got, _ := g.RunAttemptStatus(t.Context(), repo, 4821, 1); got != awsapi.RunCompleted {
		t.Fatalf("status = %q", got)
	}
	// Attempts are independent.
	if _, err := g.RunAttemptStatus(t.Context(), repo, 4821, 2); !errors.Is(err, fakes.ErrRunNotFound) {
		t.Fatalf("unknown attempt err = %v", err)
	}
}

func TestGitHubCannotConfirm(t *testing.T) {
	t.Parallel()
	g := fakes.NewGitHub()
	g.SetRun(repo, 1, 1, awsapi.RunCompleted)
	boom := errors.New("github is down")
	g.SetError(boom)
	if _, err := g.RunAttemptStatus(t.Context(), repo, 1, 1); !errors.Is(err, boom) {
		t.Fatalf("err = %v", err)
	}
	if err := g.CancelRunAttempt(t.Context(), repo, 1, 1); !errors.Is(err, boom) {
		t.Fatalf("cancel err = %v", err)
	}
	g.SetError(nil)
	if _, err := g.RunAttemptStatus(t.Context(), repo, 1, 1); err != nil {
		t.Fatalf("after clearing: %v", err)
	}
}

func TestGitHubCancel(t *testing.T) {
	t.Parallel()
	g := fakes.NewGitHub()
	g.SetRun(repo, 7, 1, awsapi.RunInProgress)
	g.SetCancelCompletes(false)
	if err := g.CancelRunAttempt(t.Context(), repo, 7, 1); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.RunAttemptStatus(t.Context(), repo, 7, 1); st != awsapi.RunInProgress {
		t.Fatalf("a cancel that does not complete changed the status to %q", st)
	}
	g.SetCancelCompletes(true)
	if err := g.CancelRunAttempt(t.Context(), repo, 7, 1); err != nil {
		t.Fatal(err)
	}
	if st, _ := g.RunAttemptStatus(t.Context(), repo, 7, 1); st != awsapi.RunCompleted {
		t.Fatalf("status after cancel = %q", st)
	}
	if got := g.Cancels(); len(got) != 2 || got[0] != (fakes.RunRef{Repo: repo, RunID: 7, Attempt: 1}) {
		t.Fatalf("cancels = %+v", got)
	}
	if err := g.CancelRunAttempt(t.Context(), repo, 99, 1); !errors.Is(err, fakes.ErrRunNotFound) {
		t.Fatalf("cancel unknown err = %v", err)
	}
}

func TestCloudFormationStackExists(t *testing.T) {
	t.Parallel()
	c := fakes.NewCloudFormation()
	c.AddStack("platform-test-dev", types.StackStatusUpdateComplete)
	out, err := c.DescribeStacks(t.Context(), &cloudformation.DescribeStacksInput{StackName: aws.String("platform-test-dev")})
	if err != nil || len(out.Stacks) != 1 || aws.ToString(out.Stacks[0].StackName) != "platform-test-dev" || out.Stacks[0].StackStatus != types.StackStatusUpdateComplete {
		t.Fatalf("describe = %+v, %v", out, err)
	}
}

func TestCloudFormationStackMissing(t *testing.T) {
	t.Parallel()
	c := fakes.NewCloudFormation()
	_, err := c.DescribeStacks(t.Context(), &cloudformation.DescribeStacksInput{StackName: aws.String("gone")})
	if apiCode(err) != "ValidationError" {
		t.Fatalf("err = %v, want ValidationError (what AWS returns for a missing stack)", err)
	}
	c.AddStack("gone", types.StackStatusCreateComplete)
	c.RemoveStack("gone")
	if _, err := c.DescribeStacks(t.Context(), &cloudformation.DescribeStacksInput{StackName: aws.String("gone")}); apiCode(err) != "ValidationError" {
		t.Fatalf("after remove err = %v", err)
	}
}

func TestCloudFormationDescribeAll(t *testing.T) {
	t.Parallel()
	c := fakes.NewCloudFormation()
	c.AddStack("a", types.StackStatusCreateComplete)
	c.AddStack("b", types.StackStatusCreateComplete)
	out, err := c.DescribeStacks(t.Context(), &cloudformation.DescribeStacksInput{})
	if err != nil || len(out.Stacks) != 2 {
		t.Fatalf("describe all = %+v, %v", out, err)
	}
}
