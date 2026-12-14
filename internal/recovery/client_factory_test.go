package recovery_test

import (
	"net/http"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go/middleware"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

type markerHTTP struct{ http.Client }

func (m *markerHTTP) Do(r *http.Request) (*http.Response, error) { return m.Client.Do(r) }

// Every AWS client of the recoverable mode must come from the one aws.Config of
// the run, so it inherits the shared HTTP client, region and middleware (the
// otelaws spans of PR #23). The factory is the only constructor.
func TestClientsComeFromTheSharedAWSConfig(t *testing.T) {
	t.Parallel()
	shared := &markerHTTP{}
	cfg := awssdk.Config{
		Region:     "us-west-2",
		HTTPClient: shared,
		APIOptions: []func(*middleware.Stack) error{func(*middleware.Stack) error { return nil }},
	}
	factory := recovery.NewClientFactory(cfg)

	ddb, err := factory.NewDynamoDB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	s3c, err := factory.NewS3(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]struct {
		region string
		http   awssdk.HTTPClient
		opts   int
	}{
		"dynamodb": {ddb.(*dynamodb.Client).Options().Region, ddb.(*dynamodb.Client).Options().HTTPClient, len(ddb.(*dynamodb.Client).Options().APIOptions)},
		"s3":       {s3c.(*s3.Client).Options().Region, s3c.(*s3.Client).Options().HTTPClient, len(s3c.(*s3.Client).Options().APIOptions)},
	} {
		if o.region != "us-west-2" || o.http != awssdk.HTTPClient(shared) {
			t.Errorf("%s client does not use the shared aws.Config (region %q)", name, o.region)
		}
		if o.opts < 1 {
			t.Errorf("%s client lost the shared APIOptions (middleware such as otelaws)", name)
		}
	}
}
