package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/prune"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// finish is the end of a plan that ran to the last step: X9, a NEW observation of
// AWS, the baseline of the new generation written from it, and the close (S5),
// which releases the lease in the same transaction.
func (x *executor) finish() (*Result, error) {
	if err := x.ctx.Err(); err != nil {
		return x.fail(err)
	}
	x.prune()
	final, err := x.r.observe(targetsFor(x.s.Manifest, nil))
	if err != nil {
		return x.fail(fmt.Errorf("observing AWS after the steps: %w", err))
	}
	if err := x.checkFinal(final); err != nil {
		return x.fail(err)
	}
	op, err := x.r.d.Store.GetOp(x.ctx, x.s.PK, x.opID)
	if err != nil {
		return x.fail(fmt.Errorf("run: read OP before closing: %w", err))
	}
	next := op.BaseGeneration + 1
	ref, err := x.r.d.Baseline.Put(x.ctx, x.r.in.Service, x.r.in.Stage, next, final)
	if err != nil {
		return x.fail(fmt.Errorf("run: write the baseline of generation %d: %w", next, err))
	}
	// The renewal ends before the close: the close releases the lease, and a renewal
	// that lands after it would be refused by the fence and report a lost lease.
	if x.s.renewer != nil {
		x.s.renewer.Stop()
	}
	cin := store.CloseInput{
		PK: x.s.PK, OpID: x.opID, OpRevision: op.Revision, Fence: x.s.Lease.Fence(), BaseGeneration: op.BaseGeneration,
		Baseline: ref, Direction: model.DirectionForward,
	}
	for range maxUnknownRetries {
		if err = x.r.d.Store.Close(x.ctx, cin); !errors.Is(err, store.ErrResultUnknown) {
			break
		}
	}
	if err != nil {
		return x.fail(fmt.Errorf("run: close the operation: %w", err))
	}
	telemetry.UpdateRun(x.s.Ctx, telemetry.RunInfo{ClosedGeneration: next})
	telemetry.FinishRun(x.s.Ctx, telemetry.RunResult{Outcome: telemetry.OutcomeClosed})
	res := x.result()
	res.Status, res.ClosedGeneration = model.OpSucceeded, next
	return res, nil
}

// IncompleteBaselineError says which function the final observation cannot turn
// into a baseline that the next deploy can compare against. A baseline without
// the RevisionId of the published configuration would read as "no drift" later
// (L3 treats a missing side as not comparable), so closing refuses instead.
type IncompleteBaselineError struct {
	Function string
	Missing  string
}

func (e *IncompleteBaselineError) Error() string {
	return fmt.Sprintf("%v: function %q: %s (the baseline would not be comparable)", ErrIncompleteSnapshot, e.Function, e.Missing)
}

// Is makes errors.Is(err, ErrIncompleteSnapshot) true.
func (e *IncompleteBaselineError) Is(t error) bool { return t == ErrIncompleteSnapshot }

// checkFinal compares the new observation with what this run did, before it
// becomes the baseline: every function of the package exists, its alias serves
// only the version this run published (when it published one), and the
// observation carries what a later comparison needs.
func (x *executor) checkFinal(final model.Snapshot) error {
	for _, key := range slices.Sorted(maps.Keys(x.s.Manifest.Functions)) {
		fs, ok := final.Functions[key]
		if !ok || !fs.Exists {
			return fmt.Errorf("%w: function %q does not exist after the steps", ErrIncompleteSnapshot, key)
		}
		if fs.Published.RevisionID == "" {
			return &IncompleteBaselineError{Function: key, Missing: "no RevisionId of the published configuration"}
		}
		if fs.AliasName == "" {
			return &IncompleteBaselineError{Function: key, Missing: "no alias"}
		}
		if v := x.versions[key]; v != "" {
			if w, only := fs.AliasRouting[v]; len(fs.AliasRouting) != 1 || !only || w != 1 {
				return fmt.Errorf("%w: the alias of %q does not serve only the version this run published", ErrAliasMismatch, key)
			}
		}
	}
	return nil
}

// ErrAliasMismatch: the alias is not where this run left it.
var ErrAliasMismatch = errors.New("run: the alias is not where the deploy left it")

func init() {
	telemetry.RegisterClassifier(func(err error) (string, bool) {
		if errors.Is(err, ErrAliasMismatch) || errors.Is(err, ErrUnsupportedPlan) {
			return telemetry.ClassValidation, true
		}
		return "", false
	})
}

// prune is X9. It never fails the deploy: a prune error is information. It runs
// BEFORE the close, while the lease is held, so a deploy that starts right after
// the release cannot interleave with it, and it protects the version of the last
// good baseline (still the rollback target until the close) and every version an
// alias serves. Every delete goes through the lease Guard.
func (x *executor) prune() {
	keep := x.r.in.KeepVersions
	if keep <= 0 {
		return
	}
	var fns []prune.Function
	for _, key := range slices.Sorted(maps.Keys(x.s.Manifest.Functions)) {
		name := x.s.Manifest.Functions[key].Name
		fn := prune.Function{Name: name, Keep: keep, BaselineObserved: true, OpenVersionsObserved: true}
		fn.Baseline = servedVersion(x.s.Baseline.Functions[key])
		// No other operation is open: this run holds the service (the lease), so the
		// only open versions are its own, and those are the alias target or newer.
		if aliases, err := x.listAliases(name); err == nil {
			fn.Aliases, fn.AliasesObserved = aliases, true
		}
		fns = append(fns, fn)
	}
	results := prune.Prune(x.ctx, x.r.d.Clients.Lambda, guardedDeleter{del: x.r.d.Clients.Lambda, guard: x.s.Lease.Guard}, fns)
	for _, r := range results {
		if r.HasFailures() {
			x.warn("prune: " + r.Summary())
		}
	}
}

// servedVersion is the version the alias of a snapshot serves ("" when none).
func servedVersion(fs model.FunctionSnapshot) string {
	for _, v := range slices.Sorted(maps.Keys(fs.AliasRouting)) {
		if _, err := strconv.Atoi(v); err == nil && fs.AliasRouting[v] >= 1 {
			return v
		}
	}
	return ""
}

// listAliases lists every alias of a function (all pages).
func (x *executor) listAliases(name string) ([]prune.Alias, error) {
	if x.r.d.Clients.Aliases == nil {
		return nil, errors.New("no alias lister")
	}
	var out []prune.Alias
	var marker *string
	for {
		page, err := x.r.d.Clients.Aliases.ListAliases(x.ctx, &lambda.ListAliasesInput{FunctionName: aws.String(name), Marker: marker})
		if err != nil {
			return nil, err
		}
		for _, a := range page.Aliases {
			al := prune.Alias{Name: aws.ToString(a.Name), Version: aws.ToString(a.FunctionVersion)}
			if a.RoutingConfig != nil {
				al.AdditionalVersions = slices.Sorted(maps.Keys(a.RoutingConfig.AdditionalVersionWeights))
			}
			out = append(out, al)
		}
		if marker = page.NextMarker; marker == nil || *marker == "" {
			return out, nil
		}
	}
}

// guardedDeleter puts the lease Guard (rule 5) in front of every DeleteFunction of
// X9: Prune calls AWS directly, outside the step engine.
type guardedDeleter struct {
	del   prune.Deleter
	guard func() error
}

func (g guardedDeleter) DeleteFunction(ctx context.Context, in *lambda.DeleteFunctionInput, opts ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	if err := g.guard(); err != nil {
		return nil, err
	}
	return g.del.DeleteFunction(ctx, in, opts...)
}
