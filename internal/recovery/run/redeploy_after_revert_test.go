package run

// DEV-995: deploy B, revert to A, then deploy the code of A again with another configuration.
//
// The revert moves the aliases back to A and leaves the code of B in $LATEST. The new package has the code the alias
// already serves, so the function is CONFIG_ONLY: it publishes $LATEST, which holds the code of B. The publish must not
// ship that: the plan rewrites the code of $LATEST first, and the deploy succeeds.

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// codeSHA is the CodeSha256 the fake reports for the version (empty qualifier: $LATEST).
func (s *seqRun) codeSHA(key, qualifier string) string {
	s.t.Helper()
	in := &lambda.GetFunctionInput{FunctionName: aws.String(s.e.names[key])}
	if qualifier != "" {
		in.Qualifier = aws.String(qualifier)
	}
	out, err := s.e.lam.GetFunction(s.t.Context(), in)
	if err != nil {
		s.t.Fatal(err)
	}
	return aws.ToString(out.Configuration.CodeSha256)
}

func TestRedeployOfTheCodeOfARevertedGenerationSucceeds(t *testing.T) {
	s := newSeq(t, 3)

	if rep, err := s.deploy("B", strings.Repeat("b", 40)); err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("deploy B: %v, %+v", err, rep)
	}
	if res, err := s.revert(0); err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("revert to A: %v, %+v", err, res)
	}
	s.aliases("1")
	// The revert left the code of B in $LATEST (what deploy B uploaded for each function).
	s.e.realSHA, s.e.latestCode = true, map[string]string{"a": "code-a-B", "b": "code-b-B"}

	// The same code as A, with a new timeout, so each function is CONFIG_ONLY.
	cfg := baseConfig()
	cfg["timeout"] = set(30)
	st := s.e.cbvState(t)
	h := s.e.uploadPkg(i64(st.generation), pkgFn{key: "a", code: "code-a", config: cfg}, pkgFn{key: "b", code: "code-b", config: cfg})
	in := withRequest(s.e.execInput(h, "x-again"), "req-again")
	in.KeepVersions = s.keep
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	rep, err := Deploy(t.Context(), d, in)
	if err != nil || rep.Result != string(model.OpSucceeded) || rep.ExitCode != ExitOK {
		t.Fatalf("redeploy of the code of A: %v, %+v, want SUCCEEDED", err, rep)
	}
	s.state(4)
	s.aliases("3")
	// Each function rewrote the code of $LATEST before publishing it, and the new version is what $LATEST holds.
	steps, err := s.e.store.ListSteps(t.Context(), rPK, rep.OperationID)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"a", "b"} {
		updates := 0
		for _, st := range steps {
			if st.Kind == model.StepUpdateCode && st.Function == s.e.names[k] {
				updates++
			}
		}
		if updates != 1 {
			t.Fatalf("%s: %d UPDATE_CODE steps, want 1", k, updates)
		}
		if latest, live := s.codeSHA(k, ""), s.codeSHA(k, "3"); latest != live {
			t.Fatalf("%s: $LATEST %s, new version %s", k, latest, live)
		}
	}
	s.noBlocked()
}
