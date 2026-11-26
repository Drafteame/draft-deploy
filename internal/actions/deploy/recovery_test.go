package deploy

import (
	"context"
	"strings"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery"
)

// The client that mutates and invokes makes ONE attempt (the engine owns the retries
// and reads AWS before it says "not applied"); the client that reads keeps the SDK's
// retryer, so a throttled read does not abort the plan.
func TestProductionClientsSplitTheSingleAttemptMutatorFromTheRetryingReader(t *testing.T) {
	c := productionClients(awssdk.Config{Region: "us-east-1"}, "123456789012")
	mut, ok := c.Lambda.(*lambda.Client)
	if !ok {
		t.Fatalf("Lambda is %T", c.Lambda)
	}
	if o := mut.Options(); o.RetryMaxAttempts != 1 || o.Retryer == nil {
		t.Fatalf("the mutating client retries: %+v", o.RetryMaxAttempts)
	}
	if n := mut.Options().Retryer.MaxAttempts(); n != 1 {
		t.Fatalf("the mutating client allows %d attempts", n)
	}
	if inv, ok := c.Invoker.(*lambda.Client); !ok || inv != mut {
		t.Fatal("the healthchecks must go through the single-attempt client")
	}
	rd, ok := c.Reader.(*lambda.Client)
	if !ok || rd == mut {
		t.Fatalf("Reader is %T (must be its own client)", c.Reader)
	}
	if n := rd.Options().Retryer.MaxAttempts(); n <= 1 {
		t.Fatalf("the reading client does not retry (attempts %d)", n)
	}
	if al, ok := c.Aliases.(*lambda.Client); !ok || al == mut {
		t.Fatal("the alias lister must read through the retrying client")
	}
}

// --function is refused in recoverable mode (the package holds the whole service),
// before anything is prepared or any client is made.
func TestRecoveryRefusesFunction(t *testing.T) {
	prepared := false
	r := &Recovery{Package: func(context.Context, Options) (string, error) { prepared = true; return "h", nil }}
	err := r.exec(t.Context(), recovery.Config{StateTable: "t", PackageBucket: "b"}, recoveryRun{opts: Options{Function: "one"}})
	if err == nil || !strings.Contains(err.Error(), "--function") || prepared {
		t.Fatalf("err %v prepared %v", err, prepared)
	}
}
