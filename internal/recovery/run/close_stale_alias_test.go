package run

import (
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// The observation at the close reads the alias right after the move, and AWS can still show the
// version the alias served before the deploy. The close re-reads until the alias serves the new
// version, and the job log says so.
func TestExecuteSettlesAStaleAliasReadAtTheFinalCheck(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2"})
	d := e.finalObserve(func(s *model.Snapshot) {
		fs := s.Functions["a"]
		fs.AliasRouting = map[string]float64{"1": 1}
		s.Functions["a"] = fs
	})(e.execDeps())
	s, err := Run(t.Context(), d, e.execInput(h, "x1"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("err = %v result %+v", err, res)
	}
	if !containsWarning(res.Warnings, "alias of a settled after") {
		t.Fatalf("warnings = %v, want the line that says the alias of a settled after re-reads", res.Warnings)
	}
	al, err := e.lam.GetAlias(t.Context(), &lambda.GetAliasInput{FunctionName: aws.String(e.names["a"]), Name: aws.String("live")})
	if err != nil || aws.ToString(al.FunctionVersion) != "2" {
		t.Fatalf("alias of a = %+v, err %v, want version 2", al, err)
	}
}
