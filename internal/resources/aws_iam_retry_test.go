package resources

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// iamServer answers IAM's query protocol: the first `throttle` requests with Throttling, then GetRole and
// ListRolePolicies with a role that has no policies.
type iamServer struct{ throttle, calls atomic.Int64 }

func (s *iamServer) RoundTrip(req *http.Request) (*http.Response, error) {
	var body string
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	if s.calls.Add(1) <= s.throttle.Load() {
		return xml(400, `<ErrorResponse><Error><Type>Sender</Type><Code>Throttling</Code><Message>Rate exceeded</Message></Error><RequestId>r</RequestId></ErrorResponse>`), nil
	}
	if strings.Contains(body, "Action=ListRolePolicies") {
		return xml(200, `<ListRolePoliciesResponse><ListRolePoliciesResult><PolicyNames/><IsTruncated>false</IsTruncated></ListRolePoliciesResult></ListRolePoliciesResponse>`), nil
	}
	if strings.Contains(body, "Action=ListAttachedRolePolicies") {
		return xml(200, `<ListAttachedRolePoliciesResponse><ListAttachedRolePoliciesResult><AttachedPolicies/><IsTruncated>false</IsTruncated></ListAttachedRolePoliciesResult></ListAttachedRolePoliciesResponse>`), nil
	}
	return xml(200, `<GetRoleResponse><GetRoleResult><Role><RoleName>r</RoleName><Arn>arn:aws:iam::1:role/r</Arn><AssumeRolePolicyDocument>%7B%7D</AssumeRolePolicyDocument></Role></GetRoleResult></GetRoleResponse>`), nil
}

func xml(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"text/xml"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func iamConfig(srv *iamServer) aws.Config {
	return aws.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""), HTTPClient: &http.Client{Transport: srv}}
}

// The IAM client of ENSURE_IAM makes ONE attempt for a write (the engine owns its retries of a throttle), but
// its READS keep a retrying retryer per call: a throttled GetRole is waited out, not turned into a failed step.
// The write path is the engine's (steps/iam TestEnsureIAMUnderThrottlingStillCreatesTheRole).
func TestSingleAttemptIAMStillRetriesItsReads(t *testing.T) {
	srv := &iamServer{}
	srv.throttle.Store(2)
	if _, err := NewAWSIAMSingleAttempt(iamConfig(srv)).GetRole(t.Context(), "r"); err != nil {
		t.Fatalf("a throttled read must be retried: %v (%d calls)", err, srv.calls.Load())
	}
	if srv.calls.Load() < 4 {
		t.Fatalf("%d calls, want the 2 throttled ones retried", srv.calls.Load())
	}
}

// Every other IAM client (plan, the classic deploy) keeps the tuned retryer of awsclient.Tune: 10 attempts.
func TestDefaultIAMClientRetriesThrottling(t *testing.T) {
	srv := &iamServer{}
	srv.throttle.Store(2)
	if _, err := NewAWSIAM(iamConfig(srv)).GetRole(t.Context(), "r"); err != nil {
		t.Fatalf("%v (%d calls)", err, srv.calls.Load())
	}
}
