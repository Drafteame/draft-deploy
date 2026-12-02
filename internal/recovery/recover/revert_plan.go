package recover

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// maxLedgerGenerations bounds how many generations back the ledger is read to say what a revert
// leaves (one Query and one step listing per generation).
const maxLedgerGenerations = 25

// preflight changes NOTHING: it reads Lambda and refuses, listing every problem, when a version
// the revert would go back to is gone (the prune step keeps the most recent ones), its code hash
// is not the one the target snapshot recorded, the snapshot does not name a single version the alias
// served, or the alias does not exist. It runs in the pool: the 2 minute goal is not a loop of reads.
func (v *reverter) preflight() error {
	problems := make([][]string, len(v.plan))
	errs := make([]error, len(v.plan))
	died := boundedEach(v.in.rollbackInput().concurrency(), len(v.plan), func(i int) { problems[i], errs[i] = v.checkVersion(v.plan[i]) })
	if err := joinInOrder(append(errs, died...)); err != nil {
		return err
	}
	var all []string
	for _, p := range problems {
		all = append(all, p...)
	}
	if len(all) > 0 {
		slices.Sort(all)
		return &RevertRefusedError{Problems: all}
	}
	return nil
}

// checkVersion reads one function: its target version and its alias. An error is a read that
// failed (it decides nothing); a problem is something the revert must not go on over.
func (v *reverter) checkVersion(fn revertFn) (problems []string, err error) {
	if fn.name == "" || fn.alias == "" || fn.version == "" {
		return []string{fmt.Sprintf("function %s: the snapshot of generation %d does not record one version its alias served (name %q, alias %q, version %q)", fn.key, v.target.Generation, fn.name, fn.alias, fn.version)}, nil
	}
	if err := v.lease.Guard(); err != nil { // right before the call to AWS
		return nil, err
	}
	reader := v.d.Clients.reader()
	got, err := reader.GetFunction(v.work, &lambda.GetFunctionInput{FunctionName: aws.String(fn.name), Qualifier: aws.String(fn.version)})
	var nf *lambdatypes.ResourceNotFoundException
	switch {
	case errors.As(err, &nf):
		problems = append(problems, fmt.Sprintf("function %s: version %s no longer exists in Lambda (it was pruned, or the function was deleted)", fn.name, fn.version))
	case err != nil:
		return nil, fmt.Errorf("recover: read version %s of %s: %w", fn.version, fn.name, err)
	case got.Configuration == nil || aws.ToString(got.Configuration.Version) != fn.version:
		problems = append(problems, fmt.Sprintf("function %s: Lambda did not answer with version %s", fn.name, fn.version))
	case fn.codeSHA != "" && aws.ToString(got.Configuration.CodeSha256) != fn.codeSHA:
		problems = append(problems, fmt.Sprintf("function %s: version %s has code hash %s, generation %d recorded %s", fn.name, fn.version, aws.ToString(got.Configuration.CodeSha256), v.target.Generation, fn.codeSHA))
	}
	if _, err := reader.GetAlias(v.work, &lambda.GetAliasInput{FunctionName: aws.String(fn.name), Name: aws.String(fn.alias)}); errors.As(err, &nf) {
		problems = append(problems, fmt.Sprintf("function %s: alias %s does not exist (revert moves aliases, it does not create them)", fn.name, fn.alias))
	} else if err != nil {
		return nil, fmt.Errorf("recover: read the alias of %s: %w", fn.name, err)
	}
	return problems, nil
}

// addLedgerNotes says what the generations AFTER the target changed that revert does not undo, from
// the only record there is of it: the ledger. The baseline snapshot records functions (versions,
// aliases, concurrency, tags) but NOT triggers (event source mappings, filters, batch sizes), the HTTP API
// (routes, integrations, stage) or IAM, so those cannot be compared with what AWS holds now: what
// can be said is which later operations applied them, and that is said as warnings with the operation
// and the generation. A ledger that cannot be read is said too: never a silent "no differences".
func (v *reverter) addLedgerNotes() {
	base := v.target.Current.Generation
	first := v.target.Generation + 1
	if base-first+1 > maxLedgerGenerations {
		first = base - maxLedgerGenerations + 1
		v.note("only the %d most recent generations were read from the ledger (generations %d to %d), the older ones between %d and %d were not", maxLedgerGenerations, first, base, v.target.Generation, first-1)
	}
	var triggers, apis, iam int
	for g := first; g <= base; g++ {
		ops, err := v.d.Store.ListOpsClosedAt(v.work, v.pk, g)
		if err != nil || len(ops) != 1 {
			v.warn("generation %d: its operation cannot be read from the ledger (%d found, error: %v), so what it changed in triggers, the HTTP API or IAM is unknown", g, len(ops), err)
			continue
		}
		op := ops[0]
		steps, err := v.d.Store.ListSteps(v.work, v.pk, opIDOf(op))
		if err != nil {
			v.warn("generation %d (%s): its steps cannot be read from the ledger, so what it changed in triggers, the HTTP API or IAM is unknown", g, opIDOf(op))
			continue
		}
		view := readLedger(steps)
		who := fmt.Sprintf("generation %d (%s %s", g, op.Kind, opIDOf(op))
		if op.ReleaseSHA != "" {
			who += ", commit " + shortSHA(op.ReleaseSHA)
		}
		who += ")"
		if fns := v.triggerFunctions(steps); len(fns) > 0 {
			triggers++
			v.warn("%s synchronized the triggers of %s: its event source mappings, filters and batch sizes stay as they are now, revert does not touch them", who, strings.Join(fns, ", "))
		}
		if view.api != nil {
			apis++
			v.warn("%s reconciled the HTTP API %s: its routes, integrations and stage stay as they are now, revert does not touch them", who, apiLabel(view.api))
		}
		if hasConfirmed(steps, model.StepEnsureIAM) {
			iam++
			v.warn("%s changed IAM permissions: they stay (the version you go back to does not use the new ones, a later deploy removes them)", who)
		}
		if names := createdNames(view); len(names) > 0 && v.function == "" {
			v.warn("%s created function(s) %s: they did not exist at generation %d and are not touched (they keep running the broken release's code)", who, strings.Join(names, ", "), v.target.Generation)
		}
		if len(view.deleted) > 0 {
			v.warn("%s deleted function(s) %s: a deleted function cannot come back", who, strings.Join(view.deleted, ", "))
		}
	}
	v.note("the baseline of generation %d records functions, aliases, concurrency and tags but not triggers, the HTTP API or IAM, so those could NOT be compared with what AWS holds now; the ledger of generations %d to %d is the only source: triggers synchronized by %d operation(s), the HTTP API reconciled by %d, IAM changed by %d", v.target.Generation, first, base, triggers, apis, iam)
}

// triggerFunctions are the functions (in scope) whose triggers an operation synchronized in apply mode.
func (v *reverter) triggerFunctions(steps []model.Step) []string {
	var out []string
	for _, s := range steps {
		var d struct {
			Mode string `json:"mode"`
		}
		if s.Kind != model.StepSyncTriggers || s.Status != model.StepConfirmed || json.Unmarshal([]byte(s.Desired), &d) != nil || d.Mode != "apply" {
			continue
		}
		if v.function != "" && !v.inScope(s.Function) {
			continue
		}
		name := s.Function
		if name == "" {
			name = "the service"
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// inScope: the step is about the function the revert is limited to (by name).
func (v *reverter) inScope(name string) bool {
	for _, fn := range v.plan {
		if fn.name == name {
			return true
		}
	}
	return name == ""
}

func hasConfirmed(steps []model.Step, kind model.StepKind) bool {
	return slices.ContainsFunc(steps, func(s model.Step) bool { return s.Kind == kind && s.Status == model.StepConfirmed })
}

func createdNames(view ledgerView) []string {
	var out []string
	for _, c := range view.created {
		if c.Status == model.StepConfirmed && !view.deletedCreated[c.Name] && !slices.Contains(out, c.Name) {
			out = append(out, c.Name)
		}
	}
	slices.Sort(out)
	return out
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// compareOutsideVersion compares what the target snapshot recorded of each moved function with what
// AWS holds after the move, for the fields that live OUTSIDE the version (the move does not carry them back),
// and warns about every difference. It also names the functions that exist now and did not at the target
// generation (they are carried over untouched).
func (v *reverter) compareOutsideVersion(final model.Snapshot) {
	for _, fn := range v.plan {
		want, got := v.target.Doc.Snapshot.Functions[fn.key], final.Functions[fn.key]
		if !equalInt32Ptr(want.ReservedConcurrency, got.ReservedConcurrency) {
			v.warn("function %s: reserved concurrency was %s at generation %d and is %s now; revert does not change it", fn.name, describeLimit(want.ReservedConcurrency), v.target.Generation, describeLimit(got.ReservedConcurrency))
		}
		if !equalInt32Ptr(want.ProvisionedConcurrency, got.ProvisionedConcurrency) {
			v.warn("function %s: provisioned concurrency was %s at generation %d and is %s now; revert does not change it", fn.name, describeLimit(want.ProvisionedConcurrency), v.target.Generation, describeLimit(got.ProvisionedConcurrency))
		}
		if d := mapDiff(want.AsyncInvoke, got.AsyncInvoke); d != "" {
			v.warn("function %s: the asynchronous invocation configuration differs from generation %d (%s); revert does not change it", fn.name, v.target.Generation, d)
		}
		if d := mapDiff(want.Tags, got.Tags); d != "" {
			v.warn("function %s: the tags differ from generation %d (%s); revert does not change them", fn.name, v.target.Generation, d)
		}
	}
	if v.function != "" {
		return
	}
	var later []string
	for _, k := range sortedKeys(v.target.Current.Snapshot.Functions) {
		if fs := v.target.Current.Snapshot.Functions[k]; fs.Exists && !v.target.Doc.Snapshot.Functions[k].Exists {
			later = append(later, fs.Name)
		}
	}
	if len(later) > 0 {
		v.warn("function(s) %s did not exist at generation %d: they stay as they are (the revert does not touch a function created after the target)", strings.Join(later, ", "), v.target.Generation)
	}
}

// mapDiff says, by key only (never a value: tags and configuration can carry data), how b differs
// from a: "" when they are equal.
func mapDiff(a, b map[string]string) string {
	var parts []string
	for _, k := range sortedKeys(a) {
		switch bv, ok := b[k]; {
		case !ok:
			parts = append(parts, "missing now: "+k)
		case bv != a[k]:
			parts = append(parts, "changed: "+k)
		}
	}
	for _, k := range sortedKeys(b) {
		if _, ok := a[k]; !ok {
			parts = append(parts, "added since: "+k)
		}
	}
	return strings.Join(parts, "; ")
}

func (v *reverter) warn(format string, a ...any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.res.Warnings = append(v.res.Warnings, fmt.Sprintf(format, a...))
}

func (v *reverter) note(format string, a ...any) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.res.Notes = append(v.res.Notes, fmt.Sprintf(format, a...))
}
