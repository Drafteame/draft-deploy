package deploy

import (
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/lambdaclient"
)

type okLambda struct{}

func (okLambda) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"AliasArn":"a"}`)), Request: r}, nil
}

// The limiter summary is logged when the process closes by log.Exit (an error exit) and by RunAtExit (a normal
// one), once, one line per API. Exit ends the process, so the exit case runs in a child of the test binary.
func TestLimiterSummaryIsLoggedWhenTheProcessCloses(t *testing.T) {
	if mode := os.Getenv("LIMITER_SUMMARY_MODE"); mode != "" {
		cfg := awssdk.Config{Region: "us-east-1", Credentials: credentials.NewStaticCredentialsProvider("a", "b", ""), HTTPClient: &http.Client{Transport: okLambda{}}}
		c := lambdaclient.Lambda(cfg, nil)
		if _, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: awssdk.String("f"), Name: awssdk.String("a")}); err != nil {
			os.Exit(9)
		}
		LogLimiterSummaryAtExit()
		if mode == "exit" {
			log.Exit(1, "failed")
		}
		log.RunAtExit()
		log.RunAtExit() // a second close must not print it again
		return
	}
	for _, mode := range []string{"exit", "return"} {
		cmd := exec.Command(os.Args[0], "-test.run=^TestLimiterSummaryIsLoggedWhenTheProcessCloses$")
		cmd.Env = append(os.Environ(), "LIMITER_SUMMARY_MODE="+mode, "NO_COLOR=1")
		out, _ := cmd.CombinedOutput()
		if n := strings.Count(string(out), "limiter-summary api=GetAlias calls=1 throttled=0 retries=0"); n != 1 {
			t.Errorf("%s: the summary line appeared %d times, want once:\n%s", mode, n, out)
		}
	}
}
