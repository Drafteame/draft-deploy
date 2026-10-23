package deployer

import (
	"context"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"
)

type fakeLogGroups struct {
	err       error
	retention map[string]int32
}

func (f *fakeLogGroups) PutRetentionPolicy(_ context.Context, in *cloudwatchlogs.PutRetentionPolicyInput, _ ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.retention == nil {
		f.retention = map[string]int32{}
	}
	f.retention[aws.ToString(in.LogGroupName)] = aws.ToInt32(in.RetentionInDays)
	return &cloudwatchlogs.PutRetentionPolicyOutput{}, nil
}

func TestPutLogRetentionSetsRetention(t *testing.T) {
	client := &fakeLogGroups{}

	set, err := putLogRetention(context.Background(), client, "/aws/lambda/orders-dev-consume", 7)
	if err != nil || !set {
		t.Fatalf("putLogRetention() = %t, %v, want true, nil", set, err)
	}
	if got := client.retention["/aws/lambda/orders-dev-consume"]; got != 7 {
		t.Fatalf("retention = %d, want 7", got)
	}
}

func TestPutLogRetentionSkipsMissingGroup(t *testing.T) {
	client := &fakeLogGroups{err: &types.ResourceNotFoundException{}}

	set, err := putLogRetention(context.Background(), client, "/aws/lambda/orders-dev-consume", 1)
	if err != nil || set {
		t.Fatalf("putLogRetention() = %t, %v, want false, nil for a group that does not exist", set, err)
	}
}

func TestPutLogRetentionReturnsAWSErrors(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	client := &fakeLogGroups{err: denied}

	if set, err := putLogRetention(context.Background(), client, "/aws/lambda/orders-dev-consume", 1); !errors.Is(err, denied) || set {
		t.Fatalf("putLogRetention() = %t, %v, want the error", set, err)
	}
}
