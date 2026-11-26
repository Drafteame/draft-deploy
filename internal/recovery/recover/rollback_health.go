package recover

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// healthClientContext flags the invocation as a health ping, the protocol of
// steps/alias/health.go:20 (unexported there). The same string is repeated here.
var healthClientContext = base64.StdEncoding.EncodeToString([]byte(`{"custom":{"isHealth":"true"}}`))

// healthchecks is the INFORMATIVE healthcheck of every function whose alias is back, run once
// ALL the aliases are back (never before the move). It writes no step and moves nothing: a
// failure is recorded in the result (RollbackResult.Unhealthy), the operation still closes
// ROLLED_BACK and the command exits with its own code. The healthcheck is the one configured
// for the function (RollbackInput.FunctionHealth, as the deploy computes it); a function with
// none is restored and a warning says so; SkipHealthcheck invokes nothing.
//
// It does not go through alias.Controller.ValidateService because that is a ledger step and a
// failed one blocks the next step of the same kind (the engine has no AfterFailed there): with
// two unhealthy functions only the first would be reported. Request: export a step-less
// Controller.Healthcheck (steps/alias/health.go:54) so this ping is not repeated here.
func (r *rollbacker) healthchecks() error {
	if len(r.res.Restored) == 0 {
		return nil
	}
	if r.in.SkipHealthcheck {
		r.warn("the healthcheck was skipped (--skip-healthcheck): the restored aliases were not invoked")
		return nil
	}
	for _, name := range r.res.Restored {
		h, ok := r.in.FunctionHealth[name]
		if !ok || !h.Enabled {
			r.warn("no healthcheck is configured for %s: it was restored without one", name)
			continue
		}
		if err := r.lease.Guard(); err != nil { // rule 5: right before the call to AWS
			return err
		}
		if reason := r.ping(name, r.aliasOf[name], h); reason != "" {
			r.res.Unhealthy = append(r.res.Unhealthy, name+": "+reason)
		}
	}
	return nil
}

// ping invokes the alias once and judges the answer like the deploy does: a function error or,
// when the handler is HTTP, a non-2xx status, is unhealthy. It returns the reason, "" when
// healthy. The body of the answer is never put in the reason (it can hold secrets).
func (r *rollbacker) ping(name, aliasName string, h alias.Health) string {
	payload := h.Payload
	if len(payload) == 0 {
		payload = []byte(`{}`)
	}
	out, err := r.d.Clients.Invoker.Invoke(r.work, &lambda.InvokeInput{
		FunctionName: aws.String(name), Qualifier: aws.String(aliasName), InvocationType: lambdatypes.InvocationTypeRequestResponse,
		ClientContext: aws.String(healthClientContext), Payload: payload,
	})
	switch {
	case err != nil:
		return "invocation failed (" + telemetry.ClassifyError(err) + ")"
	case aws.ToString(out.FunctionError) != "":
		return "function error " + aws.ToString(out.FunctionError)
	case !h.RequireHTTPStatus:
		return ""
	}
	var resp struct {
		StatusCode int `json:"statusCode"`
	}
	if json.Unmarshal(out.Payload, &resp) != nil {
		return "response is not an HTTP response"
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Sprintf("HTTP status %s", strconv.Itoa(resp.StatusCode))
	}
	return ""
}
