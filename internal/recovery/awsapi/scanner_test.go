package awsapi_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// The production client satisfies both interfaces.
var (
	_ awsapi.DynamoDB        = (*dynamodb.Client)(nil)
	_ awsapi.DynamoDBScanner = (*dynamodb.Client)(nil)
)

// oldFake is a fake written before DynamoDBScanner existed: it has no Scan and
// must keep satisfying DynamoDB.
type oldFake struct{ awsapi.DynamoDB }

var _ awsapi.DynamoDB = oldFake{}

type scanFake struct{}

func (scanFake) Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	return &dynamodb.ScanOutput{}, nil
}

var _ awsapi.DynamoDBScanner = scanFake{}

// scanVia calls Scan through the interface, so emptying DynamoDBScanner fails to compile.
func scanVia(s awsapi.DynamoDBScanner) error {
	_, err := s.Scan(context.Background(), &dynamodb.ScanInput{})
	return err
}

func TestDynamoDBScannerIsCallable(t *testing.T) {
	if err := scanVia(scanFake{}); err != nil {
		t.Fatal(err)
	}
}

var (
	_ awsapi.CloudWatch          = (*cloudwatch.Client)(nil)
	_ awsapi.LambdaTriggerLister = (*lambda.Client)(nil)
	_ awsapi.Lambda              = oldLambda{}
)

// oldLambda has no ListEventSourceMappings: it must keep satisfying Lambda.
type oldLambda struct{ awsapi.Lambda }

type cwFake struct{}

func (cwFake) GetMetricStatistics(context.Context, *cloudwatch.GetMetricStatisticsInput, ...func(*cloudwatch.Options)) (*cloudwatch.GetMetricStatisticsOutput, error) {
	return &cloudwatch.GetMetricStatisticsOutput{}, nil
}

type triggerFake struct{}

func (triggerFake) ListEventSourceMappings(context.Context, *lambda.ListEventSourceMappingsInput, ...func(*lambda.Options)) (*lambda.ListEventSourceMappingsOutput, error) {
	return &lambda.ListEventSourceMappingsOutput{}, nil
}

// Calling through the interfaces makes emptying them fail to compile.
func TestCloudWatchAndTriggerListerAreCallable(t *testing.T) {
	var cw awsapi.CloudWatch = cwFake{}
	if _, err := cw.GetMetricStatistics(context.Background(), &cloudwatch.GetMetricStatisticsInput{}); err != nil {
		t.Fatal(err)
	}
	var tl awsapi.LambdaTriggerLister = triggerFake{}
	if _, err := tl.ListEventSourceMappings(context.Background(), &lambda.ListEventSourceMappingsInput{}); err != nil {
		t.Fatal(err)
	}
}
