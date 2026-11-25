package awsapi_test

import (
	"context"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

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
