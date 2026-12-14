package run

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// previousLedger is what the previous commit of a rollback is read from.
type previousLedger interface {
	LedgerReader
	ListFunctions(ctx context.Context, pk, opID string) ([]model.FunctionRow, error)
}

var commitSHA40 = regexp.MustCompile(`^[0-9a-f]{40}$`)

// previousCommitOf is the commit (and, when recorded, the release version) of the code the rolled back functions went back to,
// read from the ledger: for each function, the closing operation is the newest generation (at or before base, the generation
// the rolled back deploy started from) that a SUCCEEDED deploy closed with the function in it; its release SHA is the commit and
// its releaseVersion the version. A close that ended ROLLED_BACK did not change the code and is skipped. The commit is "" when it
// is not known for certain: a generation that is missing or was closed by something else than a deploy (adopt, revert, onboard),
// a deploy without a valid 40 character SHA, the lookback exhausted, or functions that went back to different commits. The
// version is "" when the commit is, when the closing deploy recorded none (old generations) or when the functions went back to
// different versions. Every omission is logged. It never returns the SHA of the deploy that rolled back.
func previousCommitOf(ctx context.Context, st previousLedger, pk string, base int64, fns []string) (sha, version string) {
	if len(fns) == 0 {
		return "", ""
	}
	shas, vers := map[string]string{}, map[string]string{}
	for _, fn := range fns {
		s, v, why := previousCommitOfFunction(ctx, st, pk, base, fn)
		if why != "" {
			log.Infof("outcome: previousCommit omitted: %s for function %s", why, fn)
			return "", ""
		}
		shas[fn], vers[fn] = s, v
	}
	sha = shas[fns[0]]
	for _, fn := range fns {
		if shas[fn] != sha {
			log.Infof("outcome: previousCommit omitted: the rolled back functions went back to different commits (%s)", describeCommits(shas))
			return "", ""
		}
	}
	version = vers[fns[0]]
	for _, fn := range fns {
		switch {
		case vers[fn] == "":
			log.Infof("outcome: previousVersion omitted: the deploy of commit %s recorded no release version (function %s)", sha[:7], fn)
			return sha, ""
		case vers[fn] != version:
			log.Infof("outcome: previousVersion omitted: the rolled back functions went back to different versions (%s)", describeVersions(vers))
			return sha, ""
		}
	}
	return sha, version
}

func previousCommitOfFunction(ctx context.Context, st previousLedger, pk string, base int64, fn string) (sha, version, why string) {
	for g := base; g >= 1 && g > base-liveLookback; g-- {
		ops, err := st.ListOpsClosedAt(ctx, pk, g)
		if err != nil {
			return "", "", "the ledger could not be read"
		}
		if len(ops) != 1 {
			return "", "", "generation " + itoa(g) + " has no single closing operation"
		}
		op := ops[0]
		switch {
		case op.Status == model.OpRolledBack:
			continue
		case op.Kind != model.OpKindDeploy || op.Status != model.OpSucceeded:
			return "", "", "generation " + itoa(g) + " was not closed by a deploy"
		}
		opID := strings.TrimPrefix(op.SK, "OP#")
		rows, err := st.ListFunctions(ctx, pk, opID)
		if err != nil {
			return "", "", "the ledger could not be read"
		}
		if !slices.ContainsFunc(rows, func(r model.FunctionRow) bool {
			return r.SK == model.FunctionSK(opID, fn) && r.Classification != model.ClassNoop
		}) {
			continue // the deploy did not touch this function: its code is older
		}
		if !commitSHA40.MatchString(op.ReleaseSHA) {
			return "", "", "the deploy of generation " + itoa(g) + " has no valid release SHA"
		}
		return op.ReleaseSHA, op.ReleaseVersion, ""
	}
	return "", "", "no deploy that touched the function within " + itoa(liveLookback) + " generations"
}

func describeVersions(byFn map[string]string) string {
	var parts []string
	for fn, v := range byFn {
		parts = append(parts, fn+"="+v)
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

func describeCommits(byFn map[string]string) string {
	var parts []string
	for fn, sha := range byFn {
		parts = append(parts, fn+"="+sha[:7])
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

func itoa[T ~int | ~int64](n T) string { return strconv.FormatInt(int64(n), 10) }

// noteRestore records when an alias went back, for the rollback times of outcome.json.
func (x *executor) noteRestore(start, end time.Time) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.rbStart.IsZero() || start.Before(x.rbStart) {
		x.rbStart = start
	}
	if end.After(x.rbEnd) {
		x.rbEnd = end
	}
}

// timedRestore runs one alias restore and notes its times when the alias really went back.
func (x *executor) timedRestore(f func() (bool, error)) (bool, error) {
	t0 := x.r.clk.Now()
	ok, err := f()
	if ok {
		x.noteRestore(t0, x.r.clk.Now())
	}
	return ok, err
}
