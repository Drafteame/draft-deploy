package prune

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// DefaultKeep is the number of most recent versions that are never deleted.
const DefaultKeep = 5

// maxPages bounds ListVersionsByFunction pagination.
const maxPages = 1000

// Typed errors reported in Result.InputErr (and Decision.Err).
var (
	// ErrInputsNotObserved: the caller did not declare that it obtained
	// aliases, baseline or open versions. Nothing is deleted.
	ErrInputsNotObserved = errors.New("prune: protection inputs not observed")
	// ErrInvalidInput: a baseline, open or alias version is not a number.
	// Nothing is deleted.
	ErrInvalidInput = errors.New("prune: invalid protected version")
)

// Reason says why a version was protected.
type Reason string

// Protection reasons, in the order they are reported.
const (
	ReasonBaseline   Reason = "baseline"
	ReasonOpenDeploy Reason = "open-deploy"
	ReasonAlias      Reason = "alias"
	ReasonRecent     Reason = "recent"
)

// Alias is an alias and every version it routes to.
type Alias struct {
	Name               string
	Version            string
	AdditionalVersions []string // AdditionalVersionWeights keys
}

// Input is everything the decision needs for one function.
type Input struct {
	Versions     []string // as listed by Lambda; may include "$LATEST"
	Aliases      []Alias
	Baseline     string   // version of the last good state; "" if none
	OpenVersions []string // versions of open or blocked deploys
	Keep         int      // <= 0 means DefaultKeep
}

// Decision is the output of Decide.
type Decision struct {
	Delete    []string            // ascending numeric order
	Protected map[string][]Reason // numeric versions that were candidates but survive
	Err       error               // ErrInvalidInput: fail closed, Delete is empty
}

// Decide is pure. Only numeric versions are ever candidates; "$LATEST" and
// anything unparsable are left alone.
func Decide(in Input) Decision {
	keep := in.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	type ver struct {
		orig  string
		canon string
		n     uint64
	}
	var vs []ver
	seen := map[uint64]bool{}
	for _, s := range in.Versions {
		if n, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64); err == nil && !seen[n] {
			seen[n] = true
			vs = append(vs, ver{s, strconv.FormatUint(n, 10), n})
		}
	}
	slices.SortFunc(vs, func(a, b ver) int {
		switch {
		case a.n < b.n:
			return -1
		case a.n > b.n:
			return 1
		}
		return 0
	})

	reasons := map[string][]Reason{}
	var bad []string
	add := func(v string, r Reason) {
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s=%q", r, v))
			return
		}
		c := strconv.FormatUint(n, 10)
		reasons[c] = append(reasons[c], r)
	}
	if strings.TrimSpace(in.Baseline) != "" {
		add(in.Baseline, ReasonBaseline)
	}
	for _, v := range in.OpenVersions {
		add(v, ReasonOpenDeploy)
	}
	for _, a := range in.Aliases {
		add(a.Version, ReasonAlias)
		for _, v := range a.AdditionalVersions {
			add(v, ReasonAlias)
		}
	}
	if len(bad) > 0 {
		return Decision{Protected: map[string][]Reason{}, Err: fmt.Errorf("%w: %s", ErrInvalidInput, strings.Join(bad, ", "))}
	}
	for i := max(0, len(vs)-keep); i < len(vs); i++ {
		reasons[vs[i].canon] = append(reasons[vs[i].canon], ReasonRecent)
	}

	d := Decision{Protected: map[string][]Reason{}}
	for _, v := range vs {
		if r, ok := reasons[v.canon]; ok {
			d.Protected[v.canon] = dedupe(r)
		} else {
			d.Delete = append(d.Delete, v.orig)
		}
	}
	return d
}

func dedupe(r []Reason) []Reason {
	out := make([]Reason, 0, len(r))
	for _, x := range []Reason{ReasonBaseline, ReasonOpenDeploy, ReasonAlias, ReasonRecent} {
		if slices.Contains(r, x) {
			out = append(out, x)
		}
	}
	return out
}

// Lister is satisfied by awsapi.LambdaReader.
type Lister interface {
	ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, opts ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error)
}

// Deleter is satisfied by awsapi.LambdaWriter.
type Deleter interface {
	DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error)
}

// Function is the per-function input of Prune. Aliases come from the caller's
// observation (awsapi.LambdaReader has no ListAliases).
//
// Empty data is ambiguous ("none" or "caller bug"), so the caller must declare
// that it obtained each datum, even when it is empty. If any *Observed flag is
// false Prune deletes nothing for the function and reports ErrInputsNotObserved.
type Function struct {
	Name         string
	Aliases      []Alias
	Baseline     string // "" with BaselineObserved means there is no baseline
	OpenVersions []string
	Keep         int

	AliasesObserved      bool
	BaselineObserved     bool
	OpenVersionsObserved bool

	// LoadAliases, when set instead of AliasesObserved, reads the aliases only if the
	// versions listed leave something to delete: the aliases can only PROTECT versions, so
	// when nothing is a candidate without them nothing is a candidate with them and the
	// call (control plane quota) is not made. A read that fails counts as "aliases not
	// observed": nothing is deleted.
	LoadAliases func() ([]Alias, error)
}

// DeleteFailure is one version that could not be deleted.
type DeleteFailure struct {
	Version string
	Err     error
}

// Result reports what happened to one function.
type Result struct {
	Function  string
	Deleted   []string
	Protected map[string][]Reason
	Failed    []DeleteFailure
	ListErr   error // listing failed: nothing was deleted
	InputErr  error // ErrInputsNotObserved or ErrInvalidInput: nothing was deleted
}

// HasFailures reports whether anything went wrong for this function.
func (r Result) HasFailures() bool { return r.ListErr != nil || r.InputErr != nil || len(r.Failed) > 0 }

// Summary is a one-line, human readable report.
func (r Result) Summary() string {
	if r.ListErr != nil {
		return fmt.Sprintf("%s: could not list versions: %v", r.Function, r.ListErr)
	}
	if r.InputErr != nil {
		return fmt.Sprintf("%s: nothing deleted: %v", r.Function, r.InputErr)
	}
	return fmt.Sprintf("%s: deleted %d, protected %d, failed %d", r.Function, len(r.Deleted), len(r.Protected), len(r.Failed))
}

// Prune lists and deletes old versions per function. It never returns an
// error: failures are recorded in the results and the remaining versions and
// functions are still attempted. A cancelled context stops further deletes,
// which are reported as failures.
//
// Telemetry: Prune opens one recovery.prune span under ctx with prune.deleted
// (versions deleted), prune.kept.baseline and prune.kept.open_op (versions kept
// because of a baseline or an open deploy; a version kept for both counts in
// each). Prune still returns no error, but when any function failed the span
// ends with the first failure (in function order), so error.class says why and
// Datadog shows the run in its Errors tab. Function names do not go to the span.
func Prune(ctx context.Context, l Lister, d Deleter, fns []Function) []Result {
	var spanErr error
	ctx, end := telemetry.Start(ctx, telemetry.SpanPrune)
	defer telemetry.EndWith(end, &spanErr)()
	results := make([]Result, 0, len(fns))
	for _, fn := range fns {
		results = append(results, pruneOne(ctx, l, d, fn))
	}
	telemetry.Annotate(ctx, traceInfo(results))
	spanErr = firstFailure(results)
	return results
}

// traceInfo sums the results of every function into PruneInfo.
func traceInfo(results []Result) telemetry.PruneInfo {
	var info telemetry.PruneInfo
	for _, r := range results {
		info.Deleted += int64(len(r.Deleted))
		for _, reasons := range r.Protected {
			if slices.Contains(reasons, ReasonBaseline) {
				info.KeptBaseline++
			}
			if slices.Contains(reasons, ReasonOpenDeploy) {
				info.KeptOpenOp++
			}
		}
	}
	return info
}

// firstFailure returns the first error of the results, nil when none failed.
func firstFailure(results []Result) error {
	for _, r := range results {
		switch {
		case r.ListErr != nil:
			return r.ListErr
		case r.InputErr != nil:
			return r.InputErr
		case len(r.Failed) > 0:
			return r.Failed[0].Err
		}
	}
	return nil
}

func pruneOne(ctx context.Context, l Lister, d Deleter, fn Function) Result {
	res := Result{Function: fn.Name}
	var missing []string
	if !fn.AliasesObserved && fn.LoadAliases == nil {
		missing = append(missing, "aliases")
	}
	if !fn.BaselineObserved {
		missing = append(missing, "baseline")
	}
	if !fn.OpenVersionsObserved {
		missing = append(missing, "open versions")
	}
	if len(missing) > 0 {
		res.InputErr = fmt.Errorf("%w: %s", ErrInputsNotObserved, strings.Join(missing, ", "))
		return res
	}
	versions, err := listAll(ctx, l, fn.Name)
	if err != nil {
		res.ListErr = err
		return res
	}
	if !fn.AliasesObserved {
		if d0 := Decide(Input{Versions: versions, Baseline: fn.Baseline, OpenVersions: fn.OpenVersions, Keep: fn.Keep}); d0.Err == nil && len(d0.Delete) == 0 {
			res.Protected = d0.Protected
			return res // nothing to delete: the aliases could only protect more
		}
		aliases, aerr := fn.LoadAliases()
		if aerr != nil {
			res.InputErr = fmt.Errorf("%w: aliases: %v", ErrInputsNotObserved, aerr)
			return res
		}
		fn.Aliases = aliases
	}
	dec := Decide(Input{
		Versions: versions, Aliases: fn.Aliases, Baseline: fn.Baseline,
		OpenVersions: fn.OpenVersions, Keep: fn.Keep,
	})
	if dec.Err != nil {
		res.InputErr = dec.Err
		return res
	}
	res.Protected = dec.Protected
	for _, v := range dec.Delete {
		if err := ctx.Err(); err != nil {
			res.Failed = append(res.Failed, DeleteFailure{Version: v, Err: err})
			continue
		}
		_, err := d.DeleteFunction(ctx, &lambda.DeleteFunctionInput{
			FunctionName: aws.String(fn.Name), Qualifier: aws.String(v),
		})
		var nf *lambdatypes.ResourceNotFoundException
		if errors.As(err, &nf) {
			continue // already gone (retry): success
		}
		if err != nil {
			res.Failed = append(res.Failed, DeleteFailure{Version: v, Err: err})
			continue
		}
		res.Deleted = append(res.Deleted, v)
	}
	return res
}

func listAll(ctx context.Context, l Lister, name string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	var marker *string
	sent := map[string]bool{}
	for range maxPages {
		page, err := l.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{
			FunctionName: aws.String(name), Marker: marker,
		})
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			if s := aws.ToString(v.Version); !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		if page.NextMarker == nil || *page.NextMarker == "" {
			return out, nil
		}
		if sent[*page.NextMarker] {
			return nil, fmt.Errorf("prune: list versions of %s: repeated marker %q", name, *page.NextMarker)
		}
		sent[*page.NextMarker] = true
		marker = page.NextMarker
	}
	return nil, fmt.Errorf("prune: list versions of %s: more than %d pages", name, maxPages)
}
