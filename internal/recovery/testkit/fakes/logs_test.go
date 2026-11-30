package fakes

import (
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

var _ awsapi.CloudWatchLogs = (*Logs)(nil)

func TestLogsPutRetention(t *testing.T) {
	l := NewLogs()
	l.AddGroup("g", 0)
	in := &cloudwatchlogs.PutRetentionPolicyInput{LogGroupName: aws.String("g"), RetentionInDays: aws.Int32(14)}
	for range 2 { // idempotent
		if _, err := l.PutRetentionPolicy(t.Context(), in); err != nil {
			t.Fatal(err)
		}
	}
	if d, ok := l.Retention("g"); !ok || d != 14 || len(l.Calls()) != 2 {
		t.Fatalf("retention %d %v calls %v", d, ok, l.Calls())
	}
	in.LogGroupName = aws.String("missing")
	var nf *types.ResourceNotFoundException
	if _, err := l.PutRetentionPolicy(t.Context(), in); !errors.As(err, &nf) {
		t.Fatalf("missing group: %v", err)
	}
	l.RejectAll(errors.New("AccessDenied"))
	if _, err := l.PutRetentionPolicy(t.Context(), in); err == nil {
		t.Fatal("RejectAll not applied")
	}
}
