package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// The recoverable deploy builds the config with the SDK retryer off. A throttled READ of the HTTP API (the preflight reads the
// API, its routes, authorizers and the domain mappings) must still wait and try again; a WRITE must not be repeated by the SDK.
func newThrottlingServer(t *testing.T, throttles int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n <= throttles {
			w.Header().Set("x-amzn-ErrorType", "TooManyRequestsException")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"message":"Too Many Requests"}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func noRetryConfig(url string) awssdk.Config {
	return awssdk.Config{
		Region:           "us-east-2",
		Credentials:      credentials.NewStaticCredentialsProvider("AKID", "SECRET", ""),
		BaseEndpoint:     awssdk.String(url),
		RetryMaxAttempts: 1,
		Retryer:          func() awssdk.Retryer { return awssdk.NopRetryer{} },
	}
}

func TestThrottledReadIsRetriedWithTheSDKRetryerOff(t *testing.T) {
	srv, calls := newThrottlingServer(t, 2)
	c := NewAWSClientWithLambda(noRetryConfig(srv.URL), "123456789012", nil)
	page, err := c.ListRoutes(context.Background(), "abc123", "")
	if err != nil {
		t.Fatalf("a throttled read must be retried, got %v", err)
	}
	if len(page.Items) != 0 || calls.Load() != 3 {
		t.Fatalf("items=%d calls=%d, want 0 items after 3 calls (2 throttled, 1 answered)", len(page.Items), calls.Load())
	}
}

func TestThrottledWriteIsNotRepeatedBySDK(t *testing.T) {
	srv, calls := newThrottlingServer(t, 100)
	c := NewAWSClientWithLambda(noRetryConfig(srv.URL), "123456789012", nil)
	if _, err := c.CreateDeployment(context.Background(), "abc123", "rev"); err == nil {
		t.Fatal("a throttled write must fail: the engine decides whether to repeat it")
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1: the SDK must not repeat a write", calls.Load())
	}
}
