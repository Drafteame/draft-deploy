package deployer

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatchlogs/types"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

// logGroupClient is the subset of CloudWatch Logs used to set a function's
// log retention.
type logGroupClient interface {
	PutRetentionPolicy(ctx context.Context, params *cloudwatchlogs.PutRetentionPolicyInput, optFns ...func(*cloudwatchlogs.Options)) (*cloudwatchlogs.PutRetentionPolicyOutput, error)
}

// LogGroupName is the log group Lambda writes a function's logs to.
func LogGroupName(functionName string) string {
	return "/aws/lambda/" + functionName
}

// applyLogRetention sets the retention of the function's log group after it
// deployed. Lambda creates the group on the first invocation, which for most
// functions is the deploy's own healthcheck. A missing group is skipped: the
// function was not invoked yet, or its logs do not go to CloudWatch Logs.
// Failures only warn: the function is already deployed.
func (d *Deployer) applyLogRetention(ctx context.Context, params DeployParams) {
	name := LogGroupName(params.FunctionName)
	set, err := putLogRetention(ctx, d.logs, name, params.LogRetentionDays)
	switch {
	case err != nil:
		log.Warnf("%s: setting log retention failed: %v", params.FunctionName, err)
	case set:
		params.Logf("Log retention: %d days", params.LogRetentionDays)
	default:
		params.Logf("No log group %s; log retention skipped", name)
	}
}

// putLogRetention sets the retention of a log group. It reports false when
// the group does not exist.
func putLogRetention(ctx context.Context, client logGroupClient, name string, retentionDays int) (bool, error) {
	_, err := client.PutRetentionPolicy(ctx, &cloudwatchlogs.PutRetentionPolicyInput{
		LogGroupName:    aws.String(name),
		RetentionInDays: aws.Int32(int32(retentionDays)),
	})
	var notFound *types.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("log group %s: %w", name, err)
	}
	return true, nil
}

// SetLogRetention is putLogRetention for callers outside this package (the
// recoverable deploy): the same PutRetentionPolicy call and the same handling of
// a missing group, so both modes apply the retention identically. It reports
// false when the group does not exist.
func SetLogRetention(ctx context.Context, client logGroupClient, name string, retentionDays int) (bool, error) {
	return putLogRetention(ctx, client, name, retentionDays)
}
