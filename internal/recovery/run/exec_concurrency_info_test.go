package run

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Deploy 1 closes; "autoscaling" then changes the provisioned and the reserved
// concurrency (and, in the faithful fake, the RevisionId of the version). Deploy
// 2 is not blocked as drift: it proceeds, exits 0 and reports the fields and the
// numbers as info in the report.
func TestAutoscaledConcurrencyDoesNotBlockTheNextDeployAndIsReported(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h1 := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	in1 := e.execInput(h1, "x1")
	in1.RequestID = "req-1"
	if rep, err := Deploy(t.Context(), e.execDeps(), in1); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy 1: %v %+v", err, rep)
	}

	if _, err := e.lam.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: ptr(e.names["a"]), Qualifier: ptr("live"), ProvisionedConcurrentExecutions: ptr(int32(20))}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.PutFunctionConcurrency(t.Context(), &lambda.PutFunctionConcurrencyInput{FunctionName: ptr(e.names["a"]), ReservedConcurrentExecutions: ptr(int32(7))}); err != nil {
		t.Fatal(err)
	}

	h2 := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-a3"})
	in2 := e.execInput(h2, "x2")
	in2.RequestID = "req-2"
	rep, err := Deploy(t.Context(), e.execDeps(), in2)
	if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy 2: %v %+v, want SUCCEEDED (autoscaling is not drift)", err, rep)
	}
	var got []string
	for _, w := range rep.Warnings {
		if strings.HasPrefix(w, "info: ") {
			got = append(got, w)
		}
	}
	if len(got) != 2 ||
		!strings.Contains(got[0], "provisionedConcurrency of a is 20 in AWS and was (unset)") ||
		!strings.Contains(got[1], "reservedConcurrency of a is 7 in AWS and was (unset)") {
		t.Fatalf("info warnings = %q (all %q)", got, rep.Warnings)
	}
}
