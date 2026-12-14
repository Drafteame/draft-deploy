package awsclient_test

import (
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

func baseConfig() awssdk.Config {
	return awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", "")}
}

func TestTuneSetsTheDocumentedRetryer(t *testing.T) {
	cfg := awsclient.Tune(baseConfig())
	if cfg.RetryMode != awssdk.RetryModeStandard || cfg.Retryer == nil {
		t.Fatalf("mode %q, retryer set: %v", cfg.RetryMode, cfg.Retryer != nil)
	}
	r := cfg.Retryer()
	if r.MaxAttempts() != 10 || awsclient.DefaultMaxAttempts != 10 {
		t.Fatalf("max attempts %d, want 10", r.MaxAttempts())
	}
	if awsclient.DefaultMaxBackoff != 20*time.Second {
		t.Fatalf("max backoff %s, want 20s", awsclient.DefaultMaxBackoff)
	}
	// Backoff with jitter capped at 20 s: far attempts reach well above 10 s and never above 20 s.
	var longest time.Duration
	for range 300 {
		d, err := r.RetryDelay(15, errors.New("throttled"))
		if err != nil {
			t.Fatal(err)
		}
		if d > 20*time.Second {
			t.Fatalf("delay %s above the 20 s cap", d)
		}
		longest = max(longest, d)
	}
	if longest <= 10*time.Second {
		t.Fatalf("longest delay of 300 samples is %s: the cap is not 20 s", longest)
	}
	// No client side retry quota: a long throttle is waited out, it does not drain a token bucket.
	for i := range 2000 {
		if _, err := r.GetRetryToken(t.Context(), errors.New("throttled")); err != nil {
			t.Fatalf("retry token %d refused: %v", i, err)
		}
	}
}

func TestTuneKeepsWhatTheCallerChose(t *testing.T) {
	own := func() awssdk.Retryer { return awssdk.NopRetryer{} }
	cfg := baseConfig()
	cfg.Retryer = own
	if got := awsclient.Tune(cfg); got.Retryer().MaxAttempts() != (awssdk.NopRetryer{}).MaxAttempts() {
		t.Fatal("Tune replaced the retryer of the caller")
	}
	cfg = baseConfig()
	cfg.RetryMaxAttempts = 2
	if got := awsclient.Tune(cfg); got.Retryer != nil || got.RetryMaxAttempts != 2 {
		t.Fatalf("Tune overrode an explicit RetryMaxAttempts: %+v", got)
	}
}

// Every service of the factory but the single attempt ones gets the tuned retryer, even when the config
// did not go through aws.LoadConfig.
func TestEveryFactoryClientHasTheTunedRetryerExceptTheSingleAttemptOnes(t *testing.T) {
	cfg := baseConfig()
	for name, got := range map[string]int{
		"LambdaSDK":      awsclient.LambdaSDK(cfg).Options().Retryer.MaxAttempts(),
		"DynamoDB":       awsclient.DynamoDB(cfg).Options().Retryer.MaxAttempts(),
		"S3":             awsclient.S3(cfg).Options().Retryer.MaxAttempts(),
		"STS":            awsclient.STS(cfg).Options().Retryer.MaxAttempts(),
		"SSM":            awsclient.SSM(cfg).Options().Retryer.MaxAttempts(),
		"IAM":            awsclient.IAM(cfg).Options().Retryer.MaxAttempts(),
		"EventBridge":    awsclient.EventBridge(cfg).Options().Retryer.MaxAttempts(),
		"CloudWatch":     awsclient.CloudWatch(cfg).Options().Retryer.MaxAttempts(),
		"Logs":           awsclient.Logs(cfg).Options().Retryer.MaxAttempts(),
		"CloudFormation": awsclient.CloudFormation(cfg).Options().Retryer.MaxAttempts(),
		"APIGatewayV2":   awsclient.APIGatewayV2(cfg).Options().Retryer.MaxAttempts(),
	} {
		if got != 10 {
			t.Errorf("%s: %d attempts, want 10", name, got)
		}
	}
	for name, got := range map[string]int{
		"LambdaSingleAttempt": awsclient.LambdaSingleAttempt(cfg).Options().Retryer.MaxAttempts(),
		"IAMSingleAttempt":    awsclient.IAMSingleAttempt(cfg).Options().Retryer.MaxAttempts(),
	} {
		if got != 1 {
			t.Errorf("%s: %d attempts, want 1", name, got)
		}
	}
}

type countingTransport struct{ calls atomic.Int64 }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return &http.Response{StatusCode: 429, Header: http.Header{"Content-Type": {"application/json"}, "X-Amzn-Errortype": {"TooManyRequestsException"}},
		Body: http.NoBody}, nil
}

// A Lambda client with the retryer off sends a throttled call ONCE: a repeat inside the SDK would escape the
// Limiter, and a repeat of a write belongs to the engine.
func TestLambdaSingleAttemptDoesNotRetryAThrottle(t *testing.T) {
	tr := &countingTransport{}
	cfg := baseConfig()
	cfg.HTTPClient = &http.Client{Transport: tr}
	// A config that already went through Tune must be overridden, not obeyed.
	cfg = awsclient.Tune(cfg)
	_, err := awsclient.LambdaSingleAttempt(cfg).GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: awssdk.String("f"), Name: awssdk.String("a")})
	if err == nil {
		t.Fatal("want the throttle")
	}
	if tr.calls.Load() != 1 {
		t.Fatalf("%d HTTP calls, want exactly 1", tr.calls.Load())
	}
}
