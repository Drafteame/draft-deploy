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

func obs(f Function) Function {
	f.AliasesObserved, f.BaselineObserved, f.OpenVersionsObserved = true, true, true
	return f
}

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
	res := Prune(t.Context(), f, f, []Function{obs(Function{
		Name: "fn", Baseline: "2", OpenVersions: []string{"12"},
	})})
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
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a"}), obs(Function{Name: "b"})})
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
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a"}), obs(Function{Name: "b"})})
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
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "fn"})})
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
	res := Prune(t.Context(), f, f, []Function{obs(Function{
		Name: "fn", Baseline: "1", Aliases: []Alias{{Name: "live", Version: "2"}},
	})})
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
	failPage          map[string]int  // fn -> page number (1-based) that fails
	stuckMarker       bool            // always return the same NextMarker
	notFound          map[string]bool // "fn:version" -> ResourceNotFoundException
	cancelAfterDelete context.CancelFunc
	listCalls         int
	pageCalls         map[string]int
	deletedQualifiers []string
}

func (f *fakeLambda) remaining(fn string) []string { return f.versions[fn] }

func (f *fakeLambda) ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	f.listCalls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	name := aws.ToString(in.FunctionName)
	if p := f.failPage[name]; p > 0 && f.pageCalls[name]+1 == p {
		return nil, errors.New("page failed")
	}
	if f.pageCalls == nil {
		f.pageCalls = map[string]int{}
	}
	f.pageCalls[name]++
	if f.stuckMarker {
		return &lambda.ListVersionsByFunctionOutput{
			Versions:   []lambdatypes.FunctionConfiguration{{Version: aws.String("1")}},
			NextMarker: aws.String("same"),
		}, nil
	}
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
	if f.notFound[name+":"+q] {
		return nil, &lambdatypes.ResourceNotFoundException{}
	}
	if f.failOn[name+":"+q] {
		return nil, errors.New("boom")
	}
	f.versions[name] = slices.DeleteFunc(f.versions[name], func(v string) bool { return v == q })
	if f.cancelAfterDelete != nil {
		f.cancelAfterDelete()
	}
	return &lambda.DeleteFunctionOutput{}, nil
}

func TestPruneRefusesWhenInputsNotObserved(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*Function){
		"aliases":  func(f *Function) { f.AliasesObserved = false },
		"baseline": func(f *Function) { f.BaselineObserved = false },
		"open":     func(f *Function) { f.OpenVersionsObserved = false },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := &fakeLambda{versions: map[string][]string{"a": versions(12), "b": versions(12)}}
			bad := obs(Function{Name: "a"})
			mut(&bad)
			res := Prune(t.Context(), f, f, []Function{bad, obs(Function{Name: "b"})})
			if !errors.Is(res[0].InputErr, ErrInputsNotObserved) || len(res[0].Deleted) != 0 || len(f.versions["a"]) != 12 {
				t.Errorf("a = %+v remaining=%d", res[0], len(f.versions["a"]))
			}
			if !res[0].HasFailures() {
				t.Error("HasFailures must be true")
			}
			if len(res[1].Deleted) != 7 {
				t.Errorf("b must continue: %+v", res[1])
			}
		})
	}
	var zero Function
	zero.Name = "a"
	f := &fakeLambda{versions: map[string][]string{"a": versions(12)}}
	if res := Prune(t.Context(), f, f, []Function{zero}); !errors.Is(res[0].InputErr, ErrInputsNotObserved) {
		t.Errorf("zero Function must be refused: %+v", res[0])
	}
}

func TestPruneStuckMarkerFailsAndDeletesNothing(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"a": versions(12)}, stuckMarker: true}
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a"})})
	if res[0].ListErr == nil || len(res[0].Deleted) != 0 || len(f.deletedQualifiers) != 0 {
		t.Errorf("res = %+v", res[0])
	}
	if f.listCalls > 3 {
		t.Errorf("listCalls = %d, loop not cut", f.listCalls)
	}
}

func TestPruneSecondPageFailureDeletesNothing(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{
		versions: map[string][]string{"a": versions(25), "b": versions(7)},
		failPage: map[string]int{"a": 2}, pageSize: 4,
	}
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a"}), obs(Function{Name: "b"})})
	if res[0].ListErr == nil || len(res[0].Deleted) != 0 || len(f.versions["a"]) != 25 {
		t.Errorf("a = %+v", res[0])
	}
	if len(res[1].Deleted) != 2 {
		t.Errorf("b = %+v", res[1])
	}
}

func TestDecideNormalizesVersions(t *testing.T) {
	t.Parallel()
	got := Decide(Input{
		Versions:     versions(12),
		Baseline:     " 007 ",
		OpenVersions: []string{"0001"},
		Aliases:      []Alias{{Name: "l", Version: "02", AdditionalVersions: []string{" 3"}}},
	})
	if got.Err != nil {
		t.Fatal(got.Err)
	}
	for _, v := range []string{"1", "2", "3", "7"} {
		if slices.Contains(got.Delete, v) {
			t.Errorf("version %s deleted, delete=%v", v, got.Delete)
		}
	}
}

func TestDecideInvalidProtectedVersionFailsClosed(t *testing.T) {
	t.Parallel()
	bad := map[string]Input{
		"baseline": {Versions: versions(12), Baseline: "abc"},
		"open":     {Versions: versions(12), OpenVersions: []string{"$LATEST"}},
		"alias":    {Versions: versions(12), Aliases: []Alias{{Name: "l", Version: "x"}}},
		"weights":  {Versions: versions(12), Aliases: []Alias{{Name: "l", Version: "1", AdditionalVersions: []string{""}}}},
	}
	for name, in := range bad {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := Decide(in)
			if !errors.Is(got.Err, ErrInvalidInput) || len(got.Delete) != 0 {
				t.Errorf("decision = %+v", got)
			}
		})
	}
	f := &fakeLambda{versions: map[string][]string{"a": versions(12)}}
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a", Baseline: "zzz"})})
	if !errors.Is(res[0].InputErr, ErrInvalidInput) || len(res[0].Deleted) != 0 {
		t.Errorf("res = %+v", res[0])
	}
}

func TestPruneResourceNotFoundOnDeleteIsSilentSuccess(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{
		versions: map[string][]string{"a": versions(8)},
		notFound: map[string]bool{"a:1": true},
	}
	res := Prune(t.Context(), f, f, []Function{obs(Function{Name: "a"})})
	if len(res[0].Failed) != 0 || res[0].HasFailures() {
		t.Errorf("failed = %+v", res[0].Failed)
	}
	if !slices.Equal(sorted(res[0].Deleted), []string{"2", "3"}) {
		t.Errorf("deleted = %v", res[0].Deleted)
	}
}

func TestPruneContextCancelledDuringListing(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	f := &fakeLambda{versions: map[string][]string{"a": versions(12)}}
	res := Prune(ctx, f, f, []Function{obs(Function{Name: "a"})})
	if !errors.Is(res[0].ListErr, context.Canceled) || len(f.deletedQualifiers) != 0 {
		t.Errorf("res = %+v", res[0])
	}
}

func TestPruneContextCancelledDuringDeletes(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	f := &fakeLambda{
		versions:          map[string][]string{"a": versions(12), "b": versions(12)},
		cancelAfterDelete: cancel,
	}
	res := Prune(ctx, f, f, []Function{obs(Function{Name: "a"}), obs(Function{Name: "b"})})
	if len(res) != 2 {
		t.Fatalf("results = %d", len(res))
	}
	if len(res[0].Deleted) != 1 || len(res[0].Failed) != 6 {
		t.Errorf("a deleted=%v failed=%d", res[0].Deleted, len(res[0].Failed))
	}
	for _, fl := range res[0].Failed {
		if !errors.Is(fl.Err, context.Canceled) {
			t.Errorf("failure err = %v", fl.Err)
		}
	}
	if !errors.Is(res[1].ListErr, context.Canceled) {
		t.Errorf("b = %+v", res[1])
	}
}

func TestDecideOpenVersionAloneProtectsOldVersion(t *testing.T) {
	t.Parallel()
	got := Decide(Input{Versions: versions(12), OpenVersions: []string{"2"}})
	if slices.Contains(got.Delete, "2") {
		t.Fatalf("open version deleted: %v", got.Delete)
	}
	if r := got.Protected["2"]; len(r) != 1 || r[0] != ReasonOpenDeploy {
		t.Errorf("reasons = %v", r)
	}
	if len(got.Delete) != 6 {
		t.Errorf("delete = %v", got.Delete)
	}
}

// TestBaselineVersionSurvivesPruneSequence runs consecutive deploys against a
// stateful fake. Each deploy publishes a version, moves the alias and baseline
// and prunes with freshly computed inputs. The last deploy blocks and retries.
func TestBaselineVersionSurvivesPruneSequence(t *testing.T) {
	t.Parallel()
	f := &fakeLambda{versions: map[string][]string{"fn": {}}}
	next, live, baseline := 0, 0, 0
	has := func(v int) bool { return slices.Contains(f.versions["fn"], strconv.Itoa(v)) }
	run := func(open []string) {
		res := Prune(t.Context(), f, f, []Function{obs(Function{
			Name: "fn", Keep: 2, Baseline: strconv.Itoa(baseline), OpenVersions: open,
			Aliases: []Alias{{Name: "live", Version: strconv.Itoa(live)}},
		})})
		if res[0].HasFailures() {
			t.Fatalf("res = %+v", res[0])
		}
		if baseline > 0 && !has(baseline) || live > 0 && !has(live) {
			t.Fatalf("protected version missing: baseline=%d live=%d have=%v", baseline, live, f.versions["fn"])
		}
		for _, o := range open {
			n, _ := strconv.Atoi(o)
			if !has(n) {
				t.Fatalf("open version %s missing: %v", o, f.versions["fn"])
			}
		}
	}
	for range 6 { // successful deploys
		next++
		f.versions["fn"] = append(f.versions["fn"], strconv.Itoa(next))
		baseline, live = live, next
		run(nil)
	}
	good := live
	// blocked deploy: publishes 7, alias stays, retries publish more versions
	var open []string
	for range 4 {
		next++
		f.versions["fn"] = append(f.versions["fn"], strconv.Itoa(next))
		open = append(open, strconv.Itoa(next))
		baseline = good
		run(open)
	}
	if !has(good) || !has(7) {
		t.Errorf("baseline %d or blocked version 7 missing: %v", good, f.versions["fn"])
	}
}
