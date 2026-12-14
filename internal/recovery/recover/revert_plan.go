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

// addLedgerNotes says what the generations AFTER the target changed that revert does not undo, from the only record
// there is of it: the ledger. The baseline snapshot records functions (versions, aliases, concurrency, tags) but NOT
// triggers, the HTTP API or IAM, so those cannot be read from it. What the ledger records is the DESIRED configuration each
// deploy applied: the digest of a function's events (SYNC_TRIGGERS), the hash of the compiled HTTP API (RECONCILE_HTTP_API)
// and the digests of the role's policies (ENSURE_IAM). Those are compared between the state at the target generation (the
// latest record at or before it) and the later operations: a warning only when the desired configuration CHANGED, naming
// the first generation that changed it. Nothing is said when it did not. A Note only when the comparison is not possible
// (a generation whose operation cannot be read, a history longer than the bound): never a silent "no differences".
func (v *reverter) addLedgerNotes() {
	base, target := v.target.Current.Generation, v.target.Generation
	first := target + 1
	if base-first+1 > maxLedgerGenerations {
		first = base - maxLedgerGenerations + 1
	}
	var unknown []string
	if first > target+1 {
		unknown = append(unknown, fmt.Sprintf("the %d most recent generations were read from the ledger (%d to %d), the ones between %d and %d were not", maxLedgerGenerations, first, base, target, first-1))
	}
	before, complete := v.configAtTarget(&unknown)
	cur := before.clone()
	changed := map[string]bool{}
	for g := first; g <= base; g++ {
		op, steps, err := v.opAt(g)
		if err != nil {
			unknown = append(unknown, fmt.Sprintf("generation %d: %v", g, err))
			complete = false
			continue
		}
		view := readLedger(steps)
		who := fmt.Sprintf("generation %d (%s %s", g, op.Kind, opIDOf(op))
		if op.ReleaseSHA != "" {
			who += ", commit " + shortSHA(op.ReleaseSHA)
		}
		who += ")"
		for _, c := range v.configSigs(steps) {
			prev, had := cur[c.key]
			switch {
			case had && prev == c.sig, changed[c.key]:
			case !had && !complete:
				unknown = append(unknown, "the "+c.what+" at generation "+fmt.Sprint(target)+" cannot be read from the ledger, so whether "+who+" changed them is unknown")
				changed[c.key] = true // said once
			default:
				changed[c.key] = true
				v.warn("%s changed the desired %s since generation %d: %s stay as they are now, revert does not touch them", who, c.what, target, c.stays)
			}
			cur[c.key] = c.sig
		}
		if names := createdNames(view); len(names) > 0 && v.function == "" {
			v.warn("%s created function(s) %s: they did not exist at generation %d and are not touched (they keep running the broken release's code)", who, strings.Join(names, ", "), target)
		}
		for _, note := range secretsNotes(op, steps) {
			v.warn("%s: %s", who, note)
		}
		if len(view.deleted) > 0 {
			v.warn("%s deleted function(s) %s: a deleted function cannot come back", who, strings.Join(view.deleted, ", "))
		}
	}
	for _, u := range unknown {
		v.note("could not compare the triggers, HTTP API or IAM with generation %d: %s", target, u)
	}
}

// cfgSig is the desired configuration one step recorded: key says what it is about, sig is its comparable value.
type cfgSig struct {
	key, sig, what, stays string
}

type cfgState map[string]string

func (c cfgState) clone() cfgState {
	out := make(cfgState, len(c))
	for k, v := range c {
		out[k] = v
	}
	return out
}

// configSigs reads, from the steps of one operation, the desired configuration it applied (the last CONFIRMED step per key).
// A removal of stale triggers that deleted something is a change by itself (its signature is the count, never equal to before).
func (v *reverter) configSigs(steps []model.Step) []cfgSig {
	last := map[string]cfgSig{}
	for _, s := range steps {
		if s.Status != model.StepConfirmed {
			continue
		}
		switch s.Kind {
		case model.StepSyncTriggers:
			var d struct {
				Mode, Function, Digest string
			}
			var raw map[string]any
			if json.Unmarshal([]byte(s.Desired), &raw) != nil || !v.inScope(s.Function) {
				continue
			}
			d.Mode, _ = raw["mode"].(string)
			d.Digest, _ = raw["eventsDigest"].(string)
			name := s.Function
			if name == "" {
				name = "the service"
			}
			c := cfgSig{key: "triggers:" + name, what: "triggers of " + name, stays: "its event source mappings, filters and batch sizes"}
			switch d.Mode {
			case "apply":
				c.sig = d.Digest
			case "remove_stale":
				var res struct {
					Maps, Rules int
				}
				var rr map[string]any
				if json.Unmarshal([]byte(s.Result), &rr) != nil {
					continue
				}
				m, _ := rr["deletedMappings"].(float64)
				r, _ := rr["deletedRules"].(float64)
				res.Maps, res.Rules = int(m), int(r)
				if res.Maps+res.Rules == 0 {
					continue
				}
				c.key, c.sig = "triggers-removed:"+name+":"+s.SK, "removed"
			default:
				continue
			}
			last[c.key] = c
		case model.StepReconcileHTTPAPI:
			var d struct {
				Action, APIID, Name, Hash string
			}
			var raw map[string]any
			if json.Unmarshal([]byte(s.Desired), &raw) != nil {
				continue
			}
			d.Action, _ = raw["action"].(string)
			d.APIID, _ = raw["apiId"].(string)
			d.Name, _ = raw["name"].(string)
			d.Hash, _ = raw["openapiHash"].(string)
			if d.Action != "reconcile" || d.Hash == "" {
				continue
			}
			id := d.Name
			if id == "" {
				id = d.APIID
			}
			last["api:"+id] = cfgSig{key: "api:" + id, sig: d.Hash, what: "routes and integrations of the HTTP API " + id, stays: "its routes, integrations and stage"}
		case model.StepEnsureIAM:
			last["iam"] = cfgSig{key: "iam", sig: s.Desired, what: "IAM permissions", stays: "the permissions (the version you go back to does not use the new ones, a later deploy removes them); they"}
		}
	}
	out := make([]cfgSig, 0, len(last))
	for _, k := range sortedKeys(last) {
		out = append(out, last[k])
	}
	return out
}

// configAtTarget is the desired configuration in force at the target generation: for each key the latest record at or before
// it, found by reading the operations from the target generation down. complete is false when the search could not reach
// the first generation (a gap in the ledger, or the bound), so the absence of a key proves nothing.
func (v *reverter) configAtTarget(unknown *[]string) (cfgState, bool) {
	state := cfgState{}
	lowest := max(v.target.Generation-maxLedgerGenerations+1, 1)
	for g := v.target.Generation; g >= lowest; g-- {
		_, steps, err := v.opAt(g)
		if err != nil {
			*unknown = append(*unknown, fmt.Sprintf("generation %d: %v", g, err))
			return state, false
		}
		for _, c := range v.configSigs(steps) {
			if _, ok := state[c.key]; !ok {
				state[c.key] = c.sig
			}
		}
	}
	return state, lowest == 1
}

// opAt reads the operation that closed generation g and its steps.
func (v *reverter) opAt(g int64) (model.Op, []model.Step, error) {
	ops, err := v.d.Store.ListOpsClosedAt(v.work, v.pk, g)
	if err != nil {
		return model.Op{}, nil, fmt.Errorf("its operation cannot be read from the ledger: %w", err)
	}
	if len(ops) == 0 && g == 1 {
		return model.Op{}, nil, nil // the first generation of a service registered with no record of its own: nothing was applied
	}
	if len(ops) != 1 {
		return model.Op{}, nil, fmt.Errorf("its operation is not in the ledger (%d found)", len(ops))
	}
	steps, err := v.d.Store.ListSteps(v.work, v.pk, opIDOf(ops[0]))
	if err != nil {
		return model.Op{}, nil, fmt.Errorf("the steps of its operation cannot be read from the ledger: %w", err)
	}
	return ops[0], steps, nil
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
