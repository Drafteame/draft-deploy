package triggers_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/triggers"
)

func denied() error {
	return &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized"}
}

func collect(in *triggers.SyncInput) *[]string {
	var got []string
	in.Warn = func(m string) { got = append(got, m) }
	return &got
}

func hasWarning(got []string, want string) bool {
	for _, w := range got {
		if strings.Contains(w, want) {
			return true
		}
	}
	return false
}

// A role without lambda:TagResource cannot create a mapping with tags: the sync creates it without the tag and says so,
// instead of failing the deploy.
func TestSyncWithoutTagResourceCreatesTheMappingUntaggedAndWarns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.failOn = map[string]error{"CreateEventSourceMapping": denied()}
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: []map[string]any{{"sqs": map[string]any{"arn": queue}}}}
	warns := collect(&in)

	res, err := e.steps(e.engine()).Sync(t.Context(), in)

	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if len(e.aws.created) != 1 || e.aws.created[0].Tags != nil {
		t.Fatalf("created = %+v, want one mapping without tags", e.aws.created)
	}
	if !hasWarning(*warns, "lambda:TagResource") {
		t.Fatalf("warnings %q do not name lambda:TagResource", *warns)
	}
}

// A refusal that is not about the tag is still the error of the step.
func TestSyncStillFailsWhenTheCreateIsRefusedWithAndWithoutTags(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.failAlways = map[string]error{"CreateEventSourceMapping": denied()}
	en := e.engine()
	in := triggers.SyncInput{Function: fn, Alias: "live", AliasARN: aliasARN, Events: []map[string]any{{"sqs": map[string]any{"arn": queue}}}}

	if _, err := e.steps(en).Sync(t.Context(), in); err == nil {
		t.Fatal("the sync succeeded although every create is refused")
	}
}

// Without lambda:ListTags the owner of a mapping cannot be read: nothing is deleted and the step says why.
func TestRemoveAllWithoutListTagsKeepsTheMappingsAndWarns(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedOwnedMapping(queue, 10)
	e.aws.failOn = map[string]error{"ListTags": denied()}
	en := e.engine()
	e.validate(en, `{"healthcheck":"passed"}`)
	in := emptyInput()
	warns := collect(&in)

	res, err := e.steps(en).RemoveStale(t.Context(), in)

	if err != nil || res.Status != model.StepConfirmed {
		t.Fatalf("res = %+v, err = %v", res, err)
	}
	if got := e.aws.mappingArns(); !reflect.DeepEqual(got, []string{queue}) {
		t.Fatalf("mappings = %v: nothing may be deleted", got)
	}
	if !hasWarning(*warns, "lambda:ListTags") {
		t.Fatalf("warnings %q do not name lambda:ListTags", *warns)
	}
}

// A mapping without the owner tag (adopted from Serverless) stays, and the step names it.
func TestRemoveAllSaysWhichUntaggedMappingsStay(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.aws.seedMapping(otherQueue, 10)
	en := e.engine()
	e.validate(en, `{"healthcheck":"passed"}`)
	in := emptyInput()
	warns := collect(&in)

	if _, err := e.steps(en).RemoveStale(t.Context(), in); err != nil {
		t.Fatal(err)
	}
	if !hasWarning(*warns, "no draft-deploy owner tag") || !hasWarning(*warns, otherQueue) {
		t.Fatalf("warnings %q do not say the untagged mapping stays", *warns)
	}
}
