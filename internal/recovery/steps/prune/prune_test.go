package prune

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

func versions(n int) []string {
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, strconv.Itoa(i))
	}
	return out
}

func sorted(s []string) []string {
	out := slices.Clone(s)
	slices.SortFunc(out, func(a, b string) int {
		x, _ := strconv.Atoi(a)
		y, _ := strconv.Atoi(b)
		return x - y
	})
	return out
}

// TestBaselineVersionSurvivesPrune: many consecutive deploys, the last one
// blocked. The baseline version and the blocked deploy's version survive.
func TestBaselineVersionSurvivesPrune(t *testing.T) {
	t.Parallel()
	// 20 versions. Baseline is 3 (last good state), the blocked deploy
	// published 20 and its from-version was 19, alias "live" points to 19.
	got := Decide(Input{
		Versions:     versions(20),
		Aliases:      []Alias{{Name: "live", Version: "19"}},
		Baseline:     "3",
		OpenVersions: []string{"20", "19"},
	})
	for _, v := range []string{"3", "19", "20"} {
		if slices.Contains(got.Delete, v) {
			t.Errorf("version %s must survive, delete=%v", v, got.Delete)
		}
	}
	want := []string{"1", "2", "4", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14", "15"}
	if !slices.Equal(sorted(got.Delete), want) {
		t.Errorf("delete = %v, want %v", sorted(got.Delete), want)
	}
	if got.Protected["3"][0] != ReasonBaseline {
		t.Errorf("version 3 reasons = %v", got.Protected["3"])
	}
}

func TestBaselineVersionSurvivesPruneExecutor(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"fn": versions(12)}}
	res := Prune(t.Context(), f, f, []Function{{
		Name: "fn", Baseline: "2", OpenVersions: []string{"12"},
	}})
	if len(res) != 1 || len(res[0].Failed) != 0 || res[0].ListErr != nil {
		t.Fatalf("result = %+v", res)
	}
	if !slices.Contains(f.remaining("fn"), "2") || !slices.Contains(f.remaining("fn"), "12") {
		t.Errorf("remaining = %v", f.remaining("fn"))
	}
	if !slices.Equal(sorted(res[0].Deleted), []string{"1", "3", "4", "5", "6", "7"}) {
		t.Errorf("deleted = %v", res[0].Deleted)
	}
	for _, q := range f.deletedQualifiers {
		if q == "" || q == "$LATEST" {
			t.Errorf("bad qualifier %q", q)
		}
	}
}

func TestDecideAliasProtectsIncludingAdditionalWeights(t *testing.T) {
	t.Parallel()
	got := Decide(Input{
		Versions: versions(10),
		Aliases:  []Alias{{Name: "live", Version: "1", AdditionalVersions: []string{"2"}}},
	})
	for _, v := range []string{"1", "2"} {
		if slices.Contains(got.Delete, v) {
			t.Errorf("aliased version %s deleted", v)
		}
	}
	if !slices.Equal(sorted(got.Delete), []string{"3", "4", "5"}) {
		t.Errorf("delete = %v", got.Delete)
	}
}

func TestDecideLatestNeverTouched(t *testing.T) {
	t.Parallel()
	got := Decide(Input{Versions: append([]string{"$LATEST"}, versions(9)...)})
	if slices.Contains(got.Delete, "$LATEST") {
		t.Fatal("$LATEST in delete list")
	}
	if len(got.Delete) != 4 {
		t.Errorf("delete = %v", got.Delete)
	}
}

func TestDecideFewerThanKeepDeletesNothing(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 4, 5} {
		if got := Decide(Input{Versions: versions(n)}); len(got.Delete) != 0 {
			t.Errorf("n=%d delete = %v", n, got.Delete)
		}
	}
}

func TestDecideNumericOrderNotLexicographic(t *testing.T) {
	t.Parallel()
	// Lexicographically "9" > "10" > "1"; numerically 10 is newer than 9.
	got := Decide(Input{Versions: []string{"1", "2", "9", "10", "11", "12", "13", "100"}})
	if !slices.Equal(sorted(got.Delete), []string{"1", "2", "9"}) {
		t.Errorf("delete = %v", got.Delete)
	}
}

func TestDecideCustomKeepAndNonNumericIgnored(t *testing.T) {
	t.Parallel()
	got := Decide(Input{Versions: []string{"1", "2", "3", "x"}, Keep: 2})
	if !slices.Equal(got.Delete, []string{"1"}) {
		t.Errorf("delete = %v", got.Delete)
	}
}

func TestPruneDeleteFailureDoesNotStopTheRest(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{
		versions: map[string][]string{"a": versions(8), "b": versions(7)},
		failOn:   map[string]bool{"a:2": true},
	}
	res := Prune(t.Context(), f, f, []Function{{Name: "a"}, {Name: "b"}})
	if len(res) != 2 {
		t.Fatalf("results = %d", len(res))
	}
	if len(res[0].Failed) != 1 || res[0].Failed[0].Version != "2" || res[0].Failed[0].Err == nil {
		t.Errorf("failed = %+v", res[0].Failed)
	}
	if !slices.Equal(sorted(res[0].Deleted), []string{"1", "3"}) {
		t.Errorf("a deleted = %v", res[0].Deleted)
	}
	if !slices.Equal(sorted(res[1].Deleted), []string{"1", "2"}) {
		t.Errorf("b deleted = %v", res[1].Deleted)
	}
	if !res[0].HasFailures() || res[1].HasFailures() {
		t.Error("HasFailures wrong")
	}
}

func TestPruneListFailureIsReportedAndOthersContinue(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{
		versions: map[string][]string{"b": versions(7)},
		listErr:  map[string]error{"a": errors.New("throttled")},
	}
	res := Prune(t.Context(), f, f, []Function{{Name: "a"}, {Name: "b"}})
	if res[0].ListErr == nil || len(res[0].Deleted) != 0 {
		t.Errorf("a = %+v", res[0])
	}
	if len(res[1].Deleted) != 2 {
		t.Errorf("b = %+v", res[1])
	}
}

func TestPrunePaginatesListVersions(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"fn": versions(25)}, pageSize: 4}
	res := Prune(t.Context(), f, f, []Function{{Name: "fn"}})
	if f.listCalls < 7 {
		t.Errorf("listCalls = %d, want pagination", f.listCalls)
	}
	if len(res[0].Deleted) != 20 {
		t.Errorf("deleted = %d", len(res[0].Deleted))
	}
}

func TestPruneReportsProtectedWithReasons(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"fn": versions(8)}}
	res := Prune(t.Context(), f, f, []Function{{
		Name: "fn", Baseline: "1", Aliases: []Alias{{Name: "live", Version: "2"}},
	}})
	p := res[0].Protected
	if p["1"][0] != ReasonBaseline || p["2"][0] != ReasonAlias || p["8"][0] != ReasonRecent {
		t.Errorf("protected = %v", p)
	}
}

// fakeLambda is a minimal in-package Lambda fake.
type fakeLambda struct {
	versions          map[string][]string
	listErr           map[string]error
	failOn            map[string]bool // "fn:version"
	pageSize          int
	listCalls         int
	deletedQualifiers []string
}

func (f *fakeLambda) remaining(fn string) []string { return f.versions[fn] }

func (f *fakeLambda) ListVersionsByFunction(_ context.Context, in *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	f.listCalls++
	name := aws.ToString(in.FunctionName)
	if err := f.listErr[name]; err != nil {
		return nil, err
	}
	all := append([]string{"$LATEST"}, f.versions[name]...)
	size := f.pageSize
	if size == 0 {
		size = len(all)
	}
	start := 0
	if in.Marker != nil {
		start, _ = strconv.Atoi(*in.Marker)
	}
	end := min(start+size, len(all))
	out := &lambda.ListVersionsByFunctionOutput{}
	for _, v := range all[start:end] {
		out.Versions = append(out.Versions, lambdatypes.FunctionConfiguration{Version: aws.String(v)})
	}
	if end < len(all) {
		out.NextMarker = aws.String(fmt.Sprint(end))
	}
	return out, nil
}

func (f *fakeLambda) DeleteFunction(_ context.Context, in *lambda.DeleteFunctionInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	name, q := aws.ToString(in.FunctionName), aws.ToString(in.Qualifier)
	f.deletedQualifiers = append(f.deletedQualifiers, q)
	if f.failOn[name+":"+q] {
		return nil, errors.New("boom")
	}
	f.versions[name] = slices.DeleteFunc(f.versions[name], func(v string) bool { return v == q })
	return &lambda.DeleteFunctionOutput{}, nil
}
