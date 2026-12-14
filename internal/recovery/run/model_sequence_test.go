package run

// DEV-1018: a model-based test of sequences of operations, on the fakes of the testkit, through the real paths of every command
// (Deploy, Resume, recover.Rollback, recover.Revert, recover.RunAdopt, recover.Takeover and the store).
//
// A seeded generator builds a sequence of operations on one service of one function. A small reference machine (mModel) says what each
// operation must do from the state the service is in (what is open, who holds the reservation, which generation, whether someone changed
// AWS by hand). After every operation the real state is compared with the model and four invariants are checked:
//
//  1. one owner: the reservation is held by at most one owner, the turn (leaseEpoch) never goes down, a takeover, a resume or a rollback
//     that took the turn raised it, and the ledger of an operation never has a step of an older turn after a step of a newer one;
//  2. the generation only goes up, one closed operation per generation, and it is the one the model predicted;
//  3. an operation that is open always has a way out: a readable baseline and package, a reservation that ends (or none) and, when it is
//     blocked, a reason. At the end of every sequence the way out is walked for real (rollback, or adopt for a block by drift) and the
//     service must deploy again;
//  4. the alias is what the ledger says: the last CONFIRMED move of the open operation (version and share), or, with nothing open, the
//     version the baseline records.
//
// The short version runs in the normal suite (fixed seeds); TestChaosModelSequences is the long one, in the Chaos line (see its comment).
// A violation prints the seed and the sequence. Replay one with
//
//	go test ./internal/recovery/run -run 'TestModelSequences' -seed N          (or DRAFT_DEPLOY_MODEL_SEED=N)
//
// Limits: one function (the parallel executor stops in places the test cannot choose, which would make a cancel flaky), definitions
// that add or remove functions are not part of the sequences, and CloudWatch answers at once (no late datapoints).

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

var modelSeedFlag = flag.Int64("seed", 0, "model-based test: replay this seed only (0: the fixed seeds)")

const (
	envModelSeed  = "DRAFT_DEPLOY_MODEL_SEED"  // replay one seed
	envModelSeeds = "DRAFT_DEPLOY_MODEL_SEEDS" // how many seeds the long version runs
	envModelLen   = "DRAFT_DEPLOY_MODEL_LEN"   // the longest sequence of the long version
)

// mKind is an operation of a sequence.
type mKind int

const (
	mDeploy           mKind = iota // a deploy that succeeds
	mDeployFailPre                 // a deploy whose new version fails its healthcheck before any traffic (FAILED, nothing moved)
	mDeployFailVal                 // a deploy whose new version has errors after the alias moved (rolled back by itself)
	mCleanCancelLate               // the run is canceled between steps, after the alias moved (interrupted, the reservation released)
	mCleanCancelEarly              // the run is canceled between steps, before any alias moved
	mDirtyCancel                   // the run is canceled while an alias move is in flight (blocked, the reservation held)
	mResume
	mRollback
	mAdopt
	mStale // a deploy of a package prepared before another deploy closed
	mTakeover
	mRevert
	mHandEdit // someone changes the function by hand (drift)
	mTick     // time passes: every reservation ends
	mKinds
)

var mNames = [...]string{"deploy", "deploy-fail-preflight", "deploy-fail-validation", "cancel-clean-late", "cancel-clean-early", "cancel-dirty",
	"resume", "rollback", "adopt", "old-package", "takeover", "revert", "hand-edit", "time-passes"}

// mWeights say how often the generator picks each operation.
var mWeights = [mKinds]int{mDeploy: 5, mDeployFailPre: 2, mDeployFailVal: 2, mCleanCancelLate: 2, mCleanCancelEarly: 1, mDirtyCancel: 2,
	mResume: 3, mRollback: 3, mAdopt: 2, mStale: 1, mTakeover: 2, mRevert: 2, mHandEdit: 1, mTick: 3}

type mStep struct {
	kind mKind
	// to is the generation a revert goes to (chosen when the step runs, from the generations that exist).
	to int64
}

func (s mStep) String() string {
	if s.kind == mRevert && s.to > 0 {
		return fmt.Sprintf("revert(to=%d)", s.to)
	}
	return mNames[s.kind]
}

// mGenerate builds the sequence of a seed: n operations drawn by weight.
func mGenerate(seed int64, n int) []mStep {
	r := rand.New(rand.NewSource(seed))
	total := 0
	for _, w := range mWeights {
		total += w
	}
	out := make([]mStep, n)
	for i := range out {
		x := r.Intn(total)
		for k, w := range mWeights {
			if x < w {
				out[i] = mStep{kind: mKind(k)}
				break
			}
			x -= w
		}
	}
	return out
}

// mModel is the reference machine: what the service should be, written from the contracts, not from the code.
type mModel struct {
	gen   int64
	open  *mOpen           // the operation that holds the service, nil when it is free
	drift bool             // someone changed AWS by hand and nobody adopted it
	hist  map[int64]string // generation -> the version the alias served when it closed
	live  string           // the version the alias serves now (what the model last saw; "" never)
	epoch int64            // the turn of the reservation
}

// mOpen is an operation that did not close.
type mOpen struct {
	blocked    bool   // BLOCKED (else RUNNING and interrupted)
	held       bool   // somebody holds the reservation: it has not ended and nobody released it
	driftBlock bool   // blocked by drift before it planned anything
	pre        string // the version the alias served before the operation
}

// mOutcome is what the model allows an operation to do: the state it may leave (more than one when the contracts leave it open).
type mOutcome struct {
	name string
	gen  int64
	open *mOpen
	// version is how the alias must end: "pre" the one before the operation, "new" another one, "keep" unchanged, a number: that one.
	version string
	drift   bool
	// turn: the operation took the turn of an open operation, so the epoch must have gone up.
	turn bool
}

// mWorld runs the sequence on the fakes.
type mWorld struct {
	t    *testing.T
	e    *env
	gh   *fakes.GitHub
	seed int64
	m    *mModel
	log  []string
	n    int // operations run (ids of packages, requests and owners)
	// failed is set when a violation was already reported (the sequence stops).
	prevEpoch int64
	prevGen   int64
	// onFail, when set, receives the violation instead of ending the test (the test of the invariants themselves).
	onFail func(msg string)
}

func newMWorld(t *testing.T, seed int64) *mWorld {
	t.Helper()
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	e.seedService()
	// The fixture reports a made-up hash for any code that is not the first one. From here on every read of AWS (the deploy, resume,
	// the baselines) goes through the client that hashes the code in the bucket, so the baseline and the next observation agree.
	e.realSHA = false
	gh := fakes.NewGitHub()
	for run := int64(4821); run < 4821+200; run++ { // every process of the sequence ran in a workflow that has ended by the time another takes over
		gh.SetRun(resumeRepo, run, 1, awsapi.RunCompleted)
	}
	st := e.state(t)
	w := &mWorld{t: t, e: e, gh: gh, seed: seed, prevEpoch: st.LeaseEpoch, prevGen: st.Generation}
	w.m = &mModel{gen: st.Generation, hist: map[int64]string{}, epoch: st.LeaseEpoch}
	w.m.live = w.alias().version
	w.m.hist[1] = w.m.live
	return w
}

// fail reports a violation with everything needed to reproduce it.
func (w *mWorld) fail(format string, args ...any) {
	w.t.Helper()
	if w.onFail != nil {
		w.onFail(fmt.Sprintf(format, args...))
		return
	}
	w.t.Fatalf("MODEL VIOLATION (seed %d): %s\nsequence so far:\n  %s\nstate: %s\nreplay: go test ./internal/recovery/run -run 'TestModelSequences|TestChaosModelSequences' -seed %d   (or %s=%d)",
		w.seed, fmt.Sprintf(format, args...), strings.Join(w.log, "\n  "), w.dump(), w.seed, envModelSeed, w.seed)
}

func (w *mWorld) dump() string {
	st := w.e.state(w.t)
	s := fmt.Sprintf("%s gen=%d epoch=%d owner=%q expires=%d active=%q alias=%s", st.Availability, st.Generation, st.LeaseEpoch, st.LeaseOwner, st.LeaseExpiresAt, st.ActiveOperationID, w.alias())
	if st.ActiveOperationID != "" {
		op := w.e.op(w.t, st.ActiveOperationID)
		s += fmt.Sprintf(" op=%s/%s block=%s", op.Status, op.Direction, op.BlockReason)
		for _, r := range w.e.steps(w.t, st.ActiveOperationID) {
			s += fmt.Sprintf("\n    %s %s %s epoch=%d %s", r.SK[strings.LastIndex(r.SK, "#")+1:], r.Kind, r.Status, r.LeaseEpoch, r.Desired)
		}
	}
	return s
}

// mAlias is where the alias of the function is: the version it serves and the share of it (100 when not split).
type mAlias struct {
	version string
	percent int
}

func (a mAlias) String() string { return fmt.Sprintf("v%s@%d%%", a.version, a.percent) }

func (w *mWorld) alias() mAlias {
	out, err := w.e.lam.GetAlias(w.t.Context(), &lambda.GetAliasInput{FunctionName: ptr(w.e.names["a"]), Name: ptr("live")})
	if err != nil {
		w.t.Fatal(err)
	}
	rest := 0.0
	if out.RoutingConfig != nil {
		for _, x := range out.RoutingConfig.AdditionalVersionWeights {
			rest += x
		}
	}
	return mAlias{version: ptrVal(out.FunctionVersion), percent: int(100*(1-rest) + 0.5)}
}

func (w *mWorld) nextVersion() string {
	max := 0
	for _, v := range w.e.versionsOf(w.t, "a") {
		if n, err := strconv.Atoi(v); err == nil && n > max {
			max = n
		}
	}
	return strconv.Itoa(max + 1)
}

// ---------------------------------------------------------------------------------------------------------------------------
// The operations, as a person or a workflow runs them.

// deployDeps are the dependencies of a deploy: the rollout the tests use, with CloudWatch saying blue has traffic (a gradual rollout
// judged by the metrics) and green has the errors the test says.
// reader is the Lambda client that reports the real hash of the code a version holds.
func (w *mWorld) reader() awsapi.Lambda { return w.e.execDeps().Clients.Lambda }

// observeFn is the observation of AWS that becomes a baseline, through that client.
func (w *mWorld) observeFn() func(context.Context, string, []observe.Target) (model.Snapshot, error) {
	r := w.reader()
	return func(ctx context.Context, aliasName string, targets []observe.Target) (model.Snapshot, error) {
		return w.e.observeOn(ctx, r, aliasName, targets)
	}
}

func (w *mWorld) deployDeps(bad string) Deps {
	m := &cbvMetrics{answer: func(metric, version string) (float64, int, error) {
		switch {
		case metric == "Invocations":
			return 1000, 1, nil
		case version == bad:
			return 500, 1, nil
		}
		return 0, 1, nil
	}}
	d := w.e.cbvDeps(m)
	d.Clients.Aliases = seqAliases{w.e.lam}
	d.Observe = w.observeFn()
	return d
}

func (w *mWorld) deployInput(base int64) Input {
	w.n++
	tag := strconv.Itoa(w.n)
	h := w.e.uploadPkg(i64(base), pkgFn{key: "a", code: "code-a-" + tag})
	in := withRequest(w.e.execInput(h, "m"+tag), "req-"+tag)
	in.KeepVersions = 50 // a revert must never find a version pruned: the model does not predict the prune
	in.ReleaseSHA = fmt.Sprintf("%040x", w.n)
	return in
}

// deploy runs one deploy with the failure the kind asks for and returns its error.
func (w *mWorld) deploy(kind mKind, base int64) error {
	in := w.deployInput(base)
	ctx, cancel := context.WithCancel(w.t.Context())
	defer cancel()
	next := w.nextVersion()
	bad := ""
	if kind == mDeployFailVal {
		bad = next
	}
	d := w.deployDeps(bad)
	switch kind {
	case mDeployFailPre:
		w.e.failHealth("a", next)
		defer w.e.lam.SetInvokeHandler(w.e.names["a"], next, nil)
	case mCleanCancelLate:
		d.Clients.Lambda = &cancelAfterAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
	case mCleanCancelEarly:
		w.e.lam.SetInvokeHandler(w.e.names["a"], next, func(string, []byte) (fakes.InvokeResult, error) {
			cancel()
			return fakes.InvokeResult{}, nil
		})
		defer w.e.lam.SetInvokeHandler(w.e.names["a"], next, nil)
	case mDirtyCancel:
		d.Clients.Lambda = &failAliasMove{Lambda: d.Clients.Lambda, cancel: cancel}
	}
	_, err := Deploy(ctx, d, in)
	return err
}

func (w *mWorld) openOp() (model.Op, bool) {
	st := w.e.state(w.t)
	if st.ActiveOperationID == "" {
		return model.Op{}, false
	}
	return w.e.op(w.t, st.ActiveOperationID), true
}

func (w *mWorld) resume() error {
	op, ok := w.openOp()
	hash := ""
	if ok {
		h, err := recoverpkg.PackageHashOf(op.PackageRef)
		if err == nil {
			hash = h
		}
	}
	w.n++
	in, _ := w.e.resumeInput(w.t, hash)
	in.GitHub = w.gh
	in.Owner = w.owner()
	in.KeepVersions = 50
	d := w.deployDeps("")
	_, err := Resume(w.t.Context(), d, in)
	return err
}

// owner is a distinct process: another run of the workflow for every operation.
func (w *mWorld) owner() store.Owner {
	o, err := store.NewOwner(int64(4822+w.n), 1, fmt.Sprintf("m%d", w.n))
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

func (w *mWorld) rollbackDeps() recoverpkg.RollbackDeps {
	return recoverpkg.RollbackDeps{
		Store: w.e.store, Baseline: w.e.bl, GitHub: w.gh, Clock: w.e.clk, Sleep: w.e.clk.Sleep, Observe: w.observeFn(),
		Clients: recoverpkg.RollbackClients{Lambda: w.reader(), Reader: w.reader(), Invoker: w.e.lam, Metrics: stubMetrics{}, Aliases: seqAliases{w.e.lam}, Lifecycle: stubLister{}},
	}
}

func (w *mWorld) rollback() error {
	w.n++
	_, err := recoverpkg.Rollback(w.t.Context(), w.rollbackDeps(), recoverpkg.RollbackInput{
		Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: w.owner(), SkipHealthcheck: true,
	})
	return err
}

func (w *mWorld) revert(to int64) error {
	w.n++
	_, err := recoverpkg.Revert(w.t.Context(), recoverpkg.RevertDeps{RollbackDeps: w.rollbackDeps()}, recoverpkg.RevertInput{
		Service: rService, Stage: rStage, Account: rAccount, Region: rRegion, Repo: resumeRepo, Owner: w.owner(), ToGeneration: to, SkipHealthcheck: true,
	})
	return err
}

func (w *mWorld) adopt() error {
	w.n++
	_, err := recoverpkg.RunAdopt(w.t.Context(), recoverpkg.AdoptRunDeps{
		AdoptDeps: recoverpkg.AdoptDeps{Store: w.e.store, Baseline: w.e.bl, Sleep: w.e.clk.Sleep, Observe: func(ctx context.Context, targets []observe.Target) (model.Snapshot, error) {
			return w.observeFn()(ctx, "live", targets)
		}},
		GitHub: w.gh,
	}, recoverpkg.AdoptRequest{
		PK: rPK, Service: rService, Stage: rStage, Alias: "live", Actor: "octocat", Reason: "model: adopt what AWS holds",
		Repo: resumeRepo, Owner: w.owner(), Sleep: w.e.clk.Sleep,
	})
	return err
}

func (w *mWorld) takeover() error {
	w.n++
	_, err := recoverpkg.Takeover(w.t.Context(), w.e.store, w.gh, recoverpkg.TakeoverInput{PK: rPK, Repo: resumeRepo, Owner: w.owner(), Sleep: w.e.clk.Sleep})
	return err
}

// ---------------------------------------------------------------------------------------------------------------------------
// The model: what each operation must do.

func (m *mModel) copyOpen() *mOpen {
	if m.open == nil {
		return nil
	}
	o := *m.open
	return &o
}

// predict says what the operation may leave. skip is true when the operation does not apply to the state (the generator may draw
// any operation; one that cannot run is not run).
func (m *mModel) predict(s mStep, base int64) (outs []mOutcome, skip bool) {
	refused := mOutcome{name: "refused", gen: m.gen, open: m.copyOpen(), version: "keep", drift: m.drift}
	closed := func(name, version string) mOutcome { return mOutcome{name: name, gen: m.gen + 1, version: version} }
	free := m.open == nil
	switch s.kind {
	case mDeploy, mDeployFailPre, mDeployFailVal, mCleanCancelLate, mCleanCancelEarly, mDirtyCancel:
		switch {
		case !free || base != m.gen:
			return []mOutcome{refused}, false
		case m.drift: // the preflight finds the change before it plans anything and blocks the service
			return []mOutcome{{name: "blocked by drift", gen: m.gen, open: &mOpen{blocked: true, held: true, driftBlock: true, pre: m.live}, version: "keep", drift: true}}, false
		}
		pre := m.live
		switch s.kind {
		case mDeploy:
			return []mOutcome{closed("succeeded", "new")}, false
		case mDeployFailPre:
			return []mOutcome{{name: "failed", gen: m.gen, version: "keep"}}, false
		case mDeployFailVal:
			return []mOutcome{closed("rolled back by itself", "pre")}, false
		case mCleanCancelLate:
			return []mOutcome{{name: "interrupted", gen: m.gen, open: &mOpen{held: false, pre: pre}, version: "any"}}, false
		case mCleanCancelEarly:
			return []mOutcome{{name: "interrupted", gen: m.gen, open: &mOpen{held: false, pre: pre}, version: "keep"}}, false
		default: // mDirtyCancel
			return []mOutcome{{name: "blocked", gen: m.gen, open: &mOpen{blocked: true, held: true, pre: pre}, version: "any"}}, false
		}
	case mStale:
		return []mOutcome{refused}, false
	case mResume:
		switch {
		case free, m.open.held, m.open.driftBlock:
			return []mOutcome{refused}, false
		}
		return []mOutcome{closed("succeeded", "new")}, false
	case mRollback:
		switch {
		case free, m.open.held:
			return []mOutcome{refused}, false
		}
		o := closed("rolled back", "pre")
		o.turn = true
		return []mOutcome{o}, false
	case mTakeover:
		switch {
		case free, m.open.held:
			return []mOutcome{refused}, false
		}
		held := *m.open
		held.held = true
		return []mOutcome{{name: "took over", gen: m.gen, open: &held, version: "keep", drift: m.drift, turn: true}}, false
	case mAdopt:
		switch {
		case !free && m.open.held:
			return []mOutcome{refused}, false
		case !free && !m.open.blocked: // an operation that is only interrupted is a deploy that can still finish: nothing to adopt
			return []mOutcome{refused}, false
		}
		// What AWS holds becomes the baseline. A split alias is not stable: adopt may refuse it.
		o := closed("adopted", "keep")
		o.turn = !free
		if free {
			return []mOutcome{o}, false
		}
		return []mOutcome{o, refused}, false
	case mRevert:
		if m.drift {
			return nil, true // the contracts do not say what a revert does on a service somebody changed by hand
		}
		if !free {
			return []mOutcome{refused}, false
		}
		if m.gen < 2 {
			return nil, true
		}
		to := s.to
		return []mOutcome{closed("reverted", strconv.FormatInt(to, 10))}, false
	case mHandEdit:
		if !free || m.drift {
			return nil, true
		}
		return []mOutcome{{name: "edited by hand", gen: m.gen, version: "new", drift: true}}, false
	case mTick:
		o := refused
		o.name = "time passed"
		if m.open != nil {
			held := *m.open
			held.held = false
			o.open = &held
		}
		return []mOutcome{o}, false
	}
	return nil, true
}

// ---------------------------------------------------------------------------------------------------------------------------
// The sequence.

// run executes the sequence of a seed and checks the model and the invariants after every operation.
func (w *mWorld) run(seq []mStep) {
	w.t.Helper()
	w.check("the starting state")
	for i, s := range seq {
		base := w.m.gen
		if s.kind == mStale {
			base = w.m.gen - 1 // a package prepared before the last deploy closed
			if base < 1 {
				w.log = append(w.log, fmt.Sprintf("%2d. %s (skipped: nothing closed yet)", i+1, s))
				continue
			}
		}
		if s.kind == mRevert && w.m.gen >= 2 {
			s.to = int64(1 + w.rngInt(int(w.m.gen-1), i))
		}
		outs, skip := w.m.predict(s, base)
		if skip {
			w.log = append(w.log, fmt.Sprintf("%2d. %s (skipped: does not apply)", i+1, s))
			continue
		}
		before := w.e.state(w.t)
		pre := w.alias()
		err := w.exec(s, base)
		got := w.observe()
		w.log = append(w.log, fmt.Sprintf("%2d. %s -> %s", i+1, s, got.describe(err)))
		w.match(s, outs, got, pre, before, err)
		w.check(s.String())
	}
	w.drain()
}

// rngInt is a number in [0, n) that is a function of the seed and the position, so a replay picks the same generation.
func (w *mWorld) rngInt(n, i int) int {
	return rand.New(rand.NewSource(w.seed*7919 + int64(i))).Intn(n)
}

func (w *mWorld) exec(s mStep, base int64) error {
	switch s.kind {
	case mDeploy, mDeployFailPre, mDeployFailVal, mCleanCancelLate, mCleanCancelEarly, mDirtyCancel, mStale:
		k := s.kind
		if k == mStale {
			k = mDeploy
		}
		return w.deploy(k, base)
	case mResume:
		return w.resume()
	case mRollback:
		return w.rollback()
	case mAdopt:
		return w.adopt()
	case mTakeover:
		return w.takeover()
	case mRevert:
		return w.revert(s.to)
	case mHandEdit:
		w.e.handEdit(w.t, "a")
	case mTick:
		w.e.clk.Advance(store.LeaseDuration + time.Minute)
	}
	return nil
}

// mObserved is the real state, read as the model describes it.
type mObserved struct {
	gen        int64
	epoch      int64
	open       bool
	blocked    bool
	held       bool
	driftBlock bool
	alias      mAlias
}

func (o mObserved) describe(err error) string {
	s := fmt.Sprintf("gen %d, alias %s", o.gen, o.alias)
	if o.open {
		s += ", operation open"
		if o.blocked {
			s += " BLOCKED"
		} else {
			s += " RUNNING"
		}
		if o.held {
			s += ", reservation held"
		} else {
			s += ", reservation free"
		}
	}
	if err != nil {
		s += fmt.Sprintf(" [%v]", firstLineOf(err))
	}
	return s
}

func firstLineOf(err error) string {
	s, _, _ := strings.Cut(err.Error(), "\n")
	if len(s) > 140 {
		s = s[:140] + "..."
	}
	return s
}

func (w *mWorld) observe() mObserved {
	st := w.e.state(w.t)
	o := mObserved{gen: st.Generation, epoch: st.LeaseEpoch, alias: w.alias()}
	if st.ActiveOperationID != "" {
		op := w.e.op(w.t, st.ActiveOperationID)
		o.open = true
		o.blocked = op.Status == model.OpBlocked
		o.driftBlock = op.BlockReason == model.BlockDrift
		o.held = st.LeaseOwner != "" && st.LeaseExpiresAt > w.e.clk.Now().UnixMilli()
	}
	return o
}

// match compares the real state with what the model allows, and takes the matching outcome as the new state of the model.
func (w *mWorld) match(s mStep, outs []mOutcome, got mObserved, pre mAlias, before model.State, err error) {
	w.t.Helper()
	var why []string
	for _, o := range outs {
		if reason := w.matches(o, got, pre); reason == "" {
			w.m.apply(o, got)
			if o.turn && got.epoch <= before.LeaseEpoch {
				w.fail("invariant 1 (one owner, the turn only goes up): %s took the turn of an open operation but leaseEpoch is %d (was %d)", s, got.epoch, before.LeaseEpoch)
			}
			return
		} else {
			why = append(why, o.name+": "+reason)
		}
	}
	w.fail("the model predicted %q for %s and the service did something else:\n    %s\n    error: %v", outNames(outs), s, strings.Join(why, "\n    "), err)
}

func outNames(outs []mOutcome) string {
	var ns []string
	for _, o := range outs {
		ns = append(ns, o.name)
	}
	return strings.Join(ns, " or ")
}

// matches returns why the real state is not the outcome ("" when it is).
func (w *mWorld) matches(o mOutcome, got mObserved, pre mAlias) string {
	if got.gen != o.gen {
		return fmt.Sprintf("generation %d, want %d", got.gen, o.gen)
	}
	if got.open != (o.open != nil) {
		return fmt.Sprintf("operation open = %v, want %v", got.open, o.open != nil)
	}
	if o.open != nil {
		if got.blocked != o.open.blocked {
			return fmt.Sprintf("operation blocked = %v, want %v", got.blocked, o.open.blocked)
		}
		if got.held != o.open.held {
			return fmt.Sprintf("reservation held = %v, want %v", got.held, o.open.held)
		}
		if o.open.driftBlock && !got.driftBlock {
			return "the block is not DRIFT"
		}
	}
	switch o.version {
	case "keep":
		if got.alias != pre {
			return fmt.Sprintf("alias moved from %s to %s", pre, got.alias)
		}
	case "pre":
		if got.alias.percent != 100 || got.alias.version != w.m.openPre(pre) {
			return fmt.Sprintf("alias %s, want the version it had before the operation (v%s)", got.alias, w.m.openPre(pre))
		}
	case "new":
		if was := w.m.openPre(pre); got.alias.percent != 100 || got.alias.version == was {
			return fmt.Sprintf("alias %s, want a new version at 100%% (v%s before the operation)", got.alias, was)
		}
	case "any":
	default: // a generation: the version it closed with
		to, _ := strconv.ParseInt(o.version, 10, 64)
		if got.alias.percent != 100 || got.alias.version != w.m.hist[to] {
			return fmt.Sprintf("alias %s, want v%s (what generation %d closed with)", got.alias, w.m.hist[to], to)
		}
	}
	return ""
}

// openPre is the version the alias served before the operation that is open now (or the version before this one when none is).
func (m *mModel) openPre(pre mAlias) string {
	if m.open != nil {
		return m.open.pre
	}
	return pre.version
}

// apply makes the outcome the state of the model, with what only the real run knows (the version of a new alias).
func (m *mModel) apply(o mOutcome, got mObserved) {
	m.gen = o.gen
	m.open = o.open
	m.drift = o.drift
	m.live = got.alias.version
	m.epoch = got.epoch
	if o.gen > 0 && o.open == nil {
		if _, ok := m.hist[o.gen]; !ok || o.name == "adopted" || o.name == "reverted" || o.name == "succeeded" || o.name == "rolled back" || o.name == "rolled back by itself" {
			m.hist[o.gen] = got.alias.version
		}
	}
}

// ---------------------------------------------------------------------------------------------------------------------------
// The invariants.

func (w *mWorld) check(after string) {
	w.t.Helper()
	ctx := w.t.Context()
	st := w.e.state(w.t)

	// 1. One owner and the turn.
	if st.LeaseOwner == "" && st.LeaseExpiresAt != 0 {
		w.fail("invariant 1 (one owner) after %s: no owner but the reservation ends at %d", after, st.LeaseExpiresAt)
	}
	if st.Availability == model.AvailabilityAvailable && (st.LeaseOwner != "" || st.ActiveOperationID != "") {
		w.fail("invariant 1 (one owner) after %s: the service is AVAILABLE but %q holds it with operation %q", after, st.LeaseOwner, st.ActiveOperationID)
	}
	if st.LeaseEpoch < w.prevEpoch {
		w.fail("invariant 1 (the turn only goes up) after %s: leaseEpoch went from %d to %d", after, w.prevEpoch, st.LeaseEpoch)
	}
	w.prevEpoch = st.LeaseEpoch
	if st.ActiveOperationID != "" {
		var last int64
		for _, r := range w.e.steps(w.t, st.ActiveOperationID) {
			if r.LeaseEpoch < last {
				w.fail("invariant 1 (one owner) after %s: step %s was written under turn %d after a step of turn %d: a process that lost the reservation still wrote", after, r.SK, r.LeaseEpoch, last)
			}
			last = r.LeaseEpoch
		}
		if last > st.LeaseEpoch {
			w.fail("invariant 1 (one owner) after %s: a step of turn %d but the reservation is at turn %d", after, last, st.LeaseEpoch)
		}
	}

	// 2. The generation only goes up, one closed operation per generation.
	if st.Generation < w.prevGen {
		w.fail("invariant 2 (the generation only goes up) after %s: %d -> %d", after, w.prevGen, st.Generation)
	}
	w.prevGen = st.Generation
	for g := int64(2); g <= st.Generation; g++ {
		ops, err := w.e.store.ListOpsClosedAt(ctx, rPK, g)
		if err != nil || len(ops) != 1 {
			w.fail("invariant 2 after %s: generation %d was closed by %d operation(s) (%v), want exactly one", after, g, len(ops), err)
		}
	}

	// 3. An open operation always has a way out.
	if st.ActiveOperationID != "" {
		op := w.e.op(w.t, st.ActiveOperationID)
		if op.Status != model.OpRunning && op.Status != model.OpBlocked {
			w.fail("invariant 3 (a way out) after %s: STATE holds operation %s which is %s, not open", after, op.SK, op.Status)
		}
		if op.Status == model.OpBlocked && op.BlockReason == "" {
			w.fail("invariant 3 (a way out) after %s: the operation is BLOCKED and says no reason", after)
		}
		if _, err := recoverpkg.PackageHashOf(op.PackageRef); err != nil || !w.e.packageExists(w.t, op) {
			w.fail("invariant 3 (a way out) after %s: resume has no package to run (%v)", after, err)
		}
		if _, err := w.e.bl.Get(ctx, rService, rStage, refOf(st)); err != nil {
			w.fail("invariant 3 (a way out) after %s: rollback has no baseline to go back to: %v", after, err)
		}
		if op.ReleaseSHA == "" {
			w.fail("invariant 3 (a way out) after %s: resume needs the release sha of the operation and it has none", after)
		}
		if st.LeaseOwner != "" && st.LeaseExpiresAt == 0 {
			w.fail("invariant 3 (a way out) after %s: a reservation that never ends holds the service", after)
		}
	}

	// 4. The alias is what the ledger says.
	w.checkAlias(after, st)
}

func (w *mWorld) checkAlias(after string, st model.State) {
	w.t.Helper()
	got := w.alias()
	if st.ActiveOperationID == "" {
		if w.m.drift {
			return // somebody changed it by hand: AWS is not what the baseline says until adopt
		}
		doc, err := w.e.bl.Get(w.t.Context(), rService, rStage, refOf(st))
		if err != nil {
			w.fail("invariant 4 after %s: cannot read the baseline: %v", after, err)
		}
		if want := servedVersion(doc.Snapshot.Functions["a"]); got.version != want || got.percent != 100 {
			w.fail("invariant 4 (the alias is what the ledger says) after %s: nothing is open and the baseline of generation %d records v%s, the alias is %s", after, st.Generation, want, got)
		}
		// And AWS is the baseline in everything else too: with nothing changed from outside the next deploy cannot find a drift.
		now, err := w.observeFn()(w.t.Context(), "live", w.e.targets())
		if err != nil {
			w.fail("invariant 4 after %s: cannot observe AWS: %v", after, err)
		}
		if rep := planner.DetectDrift(&doc.Snapshot, now); rep.Drifted() {
			w.fail("invariant 4 after %s: nothing changed from outside and nothing is open, but AWS differs from the baseline of generation %d: %+v", after, st.Generation, rep.Drifts)
		}
		return
	}
	if op := w.e.op(w.t, st.ActiveOperationID); op.BlockReason == model.BlockDrift {
		return // blocked because AWS is not what the baseline says: that is what the block is
	}
	rows := w.e.steps(w.t, st.ActiveOperationID)
	name := w.e.names["a"]
	var last *model.Step
	for i := range rows {
		r := rows[i]
		if r.Kind != model.StepUpdateAlias || r.Function != name {
			continue
		}
		if r.Status != model.StepConfirmed {
			return // a move that is INTENT or UNKNOWN: the ledger does not say where the alias is
		}
		last = &rows[i]
	}
	if last == nil {
		// No move was confirmed: the alias is where the baseline of the generation the operation started from says.
		doc, err := w.e.bl.Get(w.t.Context(), rService, rStage, refOf(st))
		if err != nil {
			w.fail("invariant 4 after %s: cannot read the baseline: %v", after, err)
		}
		if want := servedVersion(doc.Snapshot.Functions["a"]); got.version != want || got.percent != 100 {
			w.fail("invariant 4 (the alias is what the ledger says) after %s: no move of the open operation is confirmed, so the alias must be v%s, it is %s", after, want, got)
		}
		return
	}
	var d struct {
		Version      string `json:"version"`
		GreenPercent int    `json:"greenPercent"`
	}
	if err := json.Unmarshal([]byte(last.Desired), &d); err != nil {
		w.fail("invariant 4 after %s: the move %s has a desired state that does not parse: %v", after, last.SK, err)
	}
	if got.version != d.Version || got.percent != d.GreenPercent {
		w.fail("invariant 4 (the alias is what the ledger says) after %s: the last CONFIRMED move is %s (v%s at %d%%), the alias is %s", after, last.SK, d.Version, d.GreenPercent, got)
	}
}

// packageExists says whether the package the operation ran from is still in the bucket.
func (e *env) packageExists(t *testing.T, op model.Op) bool {
	t.Helper()
	hash, err := recoverpkg.PackageHashOf(op.PackageRef)
	if err != nil {
		return false
	}
	_, verr := e.pkgs.Verify(t.Context(), rService, rStage, rAccount, rRegion, hash)
	return verr == nil
}

// drain walks the way out of whatever is left open, as a person would, and checks the service is healthy again: it ends free, with the alias
// where the baseline says, and the next deploy goes through. It is the dynamic form of invariant 3.
func (w *mWorld) drain() {
	w.t.Helper()
	w.e.clk.Advance(store.LeaseDuration + time.Minute)
	if w.m.open != nil {
		w.m.open.held = false
		switch {
		case w.m.open.driftBlock:
			if err := w.adopt(); err != nil {
				w.fail("invariant 3 (a way out): the operation is blocked by drift and adopt, the way out, failed: %v", err)
			}
		default:
			if err := w.rollback(); err != nil {
				w.fail("invariant 3 (a way out): an operation is open and rollback, the way out, failed: %v", err)
			}
		}
		w.log = append(w.log, "drain: the open operation was closed")
		got := w.observe()
		if got.open {
			w.fail("invariant 3 (a way out): the way out ran and the operation is still open")
		}
		w.m.open, w.m.gen, w.m.live, w.m.drift = nil, got.gen, got.alias.version, false
		w.check("drain")
	}
	if w.m.drift {
		if err := w.adopt(); err != nil {
			w.fail("a change by hand cannot be adopted: %v", err)
		}
		w.m.drift = false
		w.m.gen = w.e.state(w.t).Generation
		w.check("drain adopt")
	}
	if err := w.deploy(mDeploy, w.e.state(w.t).Generation); err != nil {
		w.fail("the service did not deploy again after its operations were closed (nothing changed from outside): %v", err)
	}
	w.check("final deploy")
}

// ---------------------------------------------------------------------------------------------------------------------------
// The tests.

// modelSeeds are the seeds of a run: the one replayed, or the fixed ones.
func modelSeeds(def int) []int64 {
	if *modelSeedFlag != 0 {
		return []int64{*modelSeedFlag}
	}
	if v := os.Getenv(envModelSeed); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			panic(fmt.Sprintf("%s=%q is not a number", envModelSeed, v))
		}
		return []int64{n}
	}
	out := make([]int64, def)
	for i := range out {
		out[i] = int64(i + 1)
	}
	return out
}

func runModelSeeds(t *testing.T, seeds []int64, maxLen int) {
	t.Helper()
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			n := 5 + int(seed%int64(maxLen-4)) // 5 .. maxLen operations
			w := newMWorld(t, seed)
			t.Logf("seed %d, %d operations", seed, n)
			w.run(mGenerate(seed, n))
			t.Logf("sequence:\n  %s", strings.Join(w.log, "\n  "))
		})
	}
}

// TestModelSequences is the short version: fixed seeds, sequences of at most 12 operations, a few seconds. It runs in the normal suite.
func TestModelSequences(t *testing.T) {
	runModelSeeds(t, modelSeeds(40), 12)
}

// TestChaosModelSequences is the long version: many more seeds and sequences of up to 20 operations (DRAFT_DEPLOY_MODEL_SEEDS and
// DRAFT_DEPLOY_MODEL_LEN change both). It is gated by its name like the rest of the Chaos line: the unit job skips TestChaos and the
// Chaos job runs it (`go test -race -run TestChaos ./internal/recovery/...`), so no workflow changes. Seeds start after the short ones.
func TestChaosModelSequences(t *testing.T) {
	count, maxLen := 300, 20
	if v, err := strconv.Atoi(os.Getenv(envModelSeeds)); err == nil && v > 0 {
		count = v
	}
	if v, err := strconv.Atoi(os.Getenv(envModelLen)); err == nil && v >= 5 {
		maxLen = v
	}
	seeds := modelSeeds(0)
	if *modelSeedFlag == 0 && os.Getenv(envModelSeed) == "" {
		for i := range count {
			seeds = append(seeds, int64(1000+i))
		}
	}
	runModelSeeds(t, seeds, maxLen)
}

// The generator is a function of the seed, so a printed seed replays the same sequence.
func TestModelGeneratorIsDeterministic(t *testing.T) {
	a, b := mGenerate(42, 20), mGenerate(42, 20)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("operation %d differs between two runs of the same seed: %v and %v", i, a[i], b[i])
		}
	}
	if len(mGenerate(43, 20)) != 20 {
		t.Fatal("the length is not the one asked for")
	}
}

// The invariants are not decoration: each one fails on a state that breaks it.
func TestModelInvariantsFailOnABrokenState(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		break_     func(w *mWorld)
	}{
		{"alias moved by hand without being recorded", "invariant 4", func(w *mWorld) { w.e.handEdit(t, "a") }},
		{"the turn went down", "invariant 1", func(w *mWorld) { w.prevEpoch = w.e.state(t).LeaseEpoch + 5 }},
		{"the generation went down", "invariant 2", func(w *mWorld) { w.prevGen = w.e.state(t).Generation + 1 }},
		{"an operation holds the service with no way out", "invariant 3", func(w *mWorld) {
			if err := w.deploy(mCleanCancelLate, 1); err == nil {
				t.Fatal("the cancel did not interrupt the deploy")
			}
			op, _ := w.openOp()
			w.e.setReleaseSHA(t, strings.TrimPrefix(op.SK, "OP#"), "") // resume could not tell which commit to run from
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newMWorld(t, 1)
			var got string
			w.onFail = func(msg string) { got = msg }
			tc.break_(w)
			w.check("a broken state")
			if !strings.Contains(got, tc.want) {
				t.Fatalf("the check reported %q, want a violation of %s", got, tc.want)
			}
		})
	}
}
