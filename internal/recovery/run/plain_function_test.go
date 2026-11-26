package run

import (
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// contract-14 (X4 obligation): the tag steps get the UNQUALIFIED function ARN
// (X4 resourceName takes the suffix after the last ':', so a qualified ARN would
// name the alias) and every STEP row names the plain function (the engine refuses
// a Spec.Function with ':' or '/' with ErrInvalidSpec). A full deploy that changes
// the tags and the concurrency must close with every row carrying a plain name.
func TestPlanPassesUnqualifiedFunctionARNsAndPlainNamesToTheSteps(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	cfg := baseConfig()
	cfg["concurrency"] = set(5)
	cfg["tags"] = set(map[string]string{"team": "x"})
	h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
	_, res, err := execute(t, e, e.execInput(h, "x1"))
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("res %+v err %v: a plain Spec.Function must never trip ErrInvalidSpec", res, err)
	}
	var tagRows int
	for _, r := range e.steps(t, res.OpID) {
		if strings.ContainsAny(r.Function, ":/") {
			t.Fatalf("step %s %s carries %q: not a plain function name", r.SK, r.Kind, r.Function)
		}
		if r.Kind == model.StepUpdateUnpublishedField && strings.Contains(string(r.Desired), `"tags_set"`) {
			tagRows++
			if r.Function != e.names["a"] {
				t.Fatalf("the tag step names %q, want the plain %q", r.Function, e.names["a"])
			}
		}
	}
	if tagRows == 0 {
		t.Fatal("the deploy ran no tag step: the test proves nothing")
	}
}

// The ARN handed to X4 has no qualifier (no alias, no version): exactly the seven
// ':'-separated parts of arn:aws:lambda:<region>:<account>:function:<name>.
func TestFunctionARNHandedToTagStepsIsUnqualified(t *testing.T) {
	pi := planInput{in: Input{Region: rRegion, Account: rAccount, Alias: "live"}}
	arn := pi.functionARN("svc-dev-a")
	if n := strings.Count(arn, ":"); n != 6 || !strings.HasSuffix(arn, ":function:svc-dev-a") {
		t.Fatalf("functionARN = %q: a qualified ARN would make X4 take the alias as the resource name", arn)
	}
}
