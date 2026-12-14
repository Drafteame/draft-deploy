package planner

import (
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// staleLatestObserved is a function whose alias serves code-1 and whose $LATEST
// holds latest (the code an earlier, reverted deploy left there; a revert moves
// the aliases but does not restore $LATEST).
func staleLatestObserved(latest string) model.FunctionSnapshot {
	o := classifyBaseObserved()
	if latest != "" {
		o.CodeSHA256 = base64Of(classifyTestSHA(latest))
	}
	return o
}

func memoryChange(c map[string]model.ManifestField) { c["memorySize"] = classifySet(int32(512)) }

// The code of the alias already is the desired one, so a config change alone
// would publish $LATEST as is. When $LATEST holds other code the plan rewrites
// it first, or the publish would ship the wrong code.
func TestClassifyStaleLatestCodeIsRewrittenBeforePublishing(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", memoryChange), staleLatestObserved("code-2"))
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassCodeAndConfig || !f.CodeChanged || !f.LatestCodeStale {
		t.Fatalf("class = %s, codeChanged = %v, latestCodeStale = %v, want CODE_AND_CONFIG, true, true", f.Class, f.CodeChanged, f.LatestCodeStale)
	}
	classifyWantKinds(t, classifyKinds(res, "a"), classifyConfigPlan)
}

func TestClassifyLatestCodeEqualToDesiredStaysConfigOnly(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", memoryChange), staleLatestObserved("code-1"))
	f := classifyFunctionOf(t, res, "a")
	if f.Class != model.ClassConfigOnly || f.CodeChanged || f.LatestCodeStale {
		t.Fatalf("class = %s, codeChanged = %v, latestCodeStale = %v, want CONFIG_ONLY, false, false", f.Class, f.CodeChanged, f.LatestCodeStale)
	}
	for _, k := range classifyKinds(res, "a") {
		if k == model.StepUpdateCode {
			t.Fatalf("steps = %v, want no UPDATE_CODE", classifyKinds(res, "a"))
		}
	}
}

// A snapshot without the hash of $LATEST cannot prove it is stale.
func TestClassifyUnknownLatestCodeIsNotStale(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", memoryChange), staleLatestObserved(""))
	if c := classifyClass(t, res, "a"); c != model.ClassConfigOnly {
		t.Fatalf("class = %s, want CONFIG_ONLY", c)
	}
}

// Nothing is published when nothing changed in the version, so a stale $LATEST
// is left alone: the plan stays empty.
func TestClassifyStaleLatestCodeWithoutPublishChangesNothing(t *testing.T) {
	t.Parallel()
	res := classifyOne(t, classifyDesired("code-1", nil), staleLatestObserved("code-2"))
	if c := classifyClass(t, res, "a"); c != model.ClassNoop {
		t.Fatalf("class = %s, want NOOP", c)
	}
	if k := classifyKinds(res, "a"); len(k) != 0 {
		t.Fatalf("steps = %v, want none", k)
	}
}
