package prune

import (
	"context"
	"fmt"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
)

// DefaultKeep is the number of most recent versions that are never deleted.
const DefaultKeep = 5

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
}

// Decide is pure. Only numeric versions are ever candidates; "$LATEST" and
// anything unparsable are left alone.
func Decide(in Input) Decision {
	keep := in.Keep
	if keep <= 0 {
		keep = DefaultKeep
	}
	type ver struct {
		s string
		n uint64
	}
	var vs []ver
	for _, s := range in.Versions {
		if n, err := strconv.ParseUint(s, 10, 64); err == nil {
			vs = append(vs, ver{s, n})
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
	add := func(v string, r Reason) {
		if v != "" {
			reasons[v] = append(reasons[v], r)
		}
	}
	add(in.Baseline, ReasonBaseline)
	for _, v := range in.OpenVersions {
		add(v, ReasonOpenDeploy)
	}
	for _, a := range in.Aliases {
		add(a.Version, ReasonAlias)
		for _, v := range a.AdditionalVersions {
			add(v, ReasonAlias)
		}
	}
	for i := max(0, len(vs)-keep); i < len(vs); i++ {
		add(vs[i].s, ReasonRecent)
	}

	d := Decision{Protected: map[string][]Reason{}}
	for _, v := range vs {
		if r, ok := reasons[v.s]; ok {
			d.Protected[v.s] = dedupe(r)
		} else {
			d.Delete = append(d.Delete, v.s)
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
type Function struct {
	Name         string
	Aliases      []Alias
	Baseline     string
	OpenVersions []string
	Keep         int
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
}

// HasFailures reports whether anything went wrong for this function.
func (r Result) HasFailures() bool { return r.ListErr != nil || len(r.Failed) > 0 }

// Summary is a one-line, human readable report.
func (r Result) Summary() string {
	if r.ListErr != nil {
		return fmt.Sprintf("%s: could not list versions: %v", r.Function, r.ListErr)
	}
	return fmt.Sprintf("%s: deleted %d, protected %d, failed %d", r.Function, len(r.Deleted), len(r.Protected), len(r.Failed))
}

// Prune lists and deletes old versions per function. It never returns an
// error: failures are recorded in the results and the remaining versions and
// functions are still attempted. A cancelled context stops further deletes,
// which are reported as failures.
func Prune(ctx context.Context, l Lister, d Deleter, fns []Function) []Result {
	results := make([]Result, 0, len(fns))
	for _, fn := range fns {
		results = append(results, pruneOne(ctx, l, d, fn))
	}
	return results
}

func pruneOne(ctx context.Context, l Lister, d Deleter, fn Function) Result {
	res := Result{Function: fn.Name}
	versions, err := listAll(ctx, l, fn.Name)
	if err != nil {
		res.ListErr = err
		return res
	}
	dec := Decide(Input{
		Versions: versions, Aliases: fn.Aliases, Baseline: fn.Baseline,
		OpenVersions: fn.OpenVersions, Keep: fn.Keep,
	})
	res.Protected = dec.Protected
	for _, v := range dec.Delete {
		if err := ctx.Err(); err != nil {
			res.Failed = append(res.Failed, DeleteFailure{Version: v, Err: err})
			continue
		}
		_, err := d.DeleteFunction(ctx, &lambda.DeleteFunctionInput{
			FunctionName: aws.String(fn.Name), Qualifier: aws.String(v),
		})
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
	var marker *string
	for {
		page, err := l.ListVersionsByFunction(ctx, &lambda.ListVersionsByFunctionInput{
			FunctionName: aws.String(name), Marker: marker,
		})
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			out = append(out, aws.ToString(v.Version))
		}
		if page.NextMarker == nil || *page.NextMarker == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}
