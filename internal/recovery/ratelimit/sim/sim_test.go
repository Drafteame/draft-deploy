package sim

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

func hugeAccount() AccountConfig {
	a := DefaultAccount()
	a.Control, a.GetFunction, a.GetPolicy = 1e6, 1e6, 1e6
	return a
}

// The script of a recoverable function does exactly the calls that were measured
// by running the real executor (internal/recovery/run TestRateLimitProfile asserts
// the same numbers against the fake Lambda), so the simulated load is the real load.
func TestScriptMatchesTheMeasuredProfile(t *testing.T) {
	for _, s := range []Strategy{Direct, Canary, Progressive} {
		synctest.Test(t, func(t *testing.T) {
			acct := NewAccount(hugeAccount())
			r := RunRecoverable(context.Background(), Service{Path: "x", Functions: 1}, ProcessConfig{
				Account: acct, Strategy: s, Workers: 1, Timing: DefaultTiming(), Extras: NoExtras(), Seed: 1,
			})
			if r.Failed {
				t.Fatalf("failed: %s", r.FailedAt)
			}
			got := map[string]int{}
			for op, n := range acct.Ops() {
				got[op] = int(n)
			}
			want := MeasuredProfile(s)
			for op, n := range MeasuredPerDeploy() {
				want[op] += n
			}
			if !maps.Equal(got, want) {
				t.Fatalf("%s: calls = %v, want %v", s, got, want)
			}
		})
	}
}

func TestMeasuredControlPlaneCalls(t *testing.T) {
	if got := ControlCalls(MeasuredProfile(Direct)); got != 10 {
		t.Errorf("direct control plane calls = %d, want 10", got)
	}
	if got := ControlCalls(MeasuredProfile(Canary)); got != 11 {
		t.Errorf("canary control plane calls = %d, want 11", got)
	}
	if got := ControlCalls(MeasuredProfile(Progressive)); got != 14 {
		t.Errorf("progressive control plane calls = %d, want 14", got)
	}
	// GetFunction (its own 100 req/s quota) never counts against the control plane.
	if got := MeasuredProfile(Progressive)["GetFunction"]; got != 17 {
		t.Errorf("progressive GetFunction calls = %d, want 17", got)
	}
	// main's legacy deployer makes about half of them.
	if got := ControlCalls(LegacyProfile(Direct)); got != 9 {
		t.Errorf("legacy direct control plane calls = %d, want 9", got)
	}
}

func TestServiceSizesAreTheAPIRepo(t *testing.T) {
	if len(APIServices) != 71 || TotalFunctions(APIServices) != 685 {
		t.Fatalf("%d services, %d functions", len(APIServices), TotalFunctions(APIServices))
	}
	sizes := make([]int, len(APIServices))
	for i, s := range APIServices {
		sizes[i] = s.Functions
	}
	slices.Sort(sizes)
	if sizes[len(sizes)/2] != 5 || sizes[len(sizes)-1] != 76 {
		t.Fatalf("median %d max %d", sizes[len(sizes)/2], sizes[len(sizes)-1])
	}
}

// ---- scenarios ----

func aimd(p int) Gate { l, _ := ratelimit.New(ratelimit.ForParallelDeploys(p)); return l }

// fixed10 is the old design: a token bucket of 10 req/s per process (burst 5, its
// own GetFunction bucket of 60 req/s), no adaptation and no Retry-After.
func fixed10(int) Gate {
	cfg := ratelimit.Config{
		Control:     ratelimit.ClassConfig{Quota: 10, Floor: 10, Cap: 10},
		GetFunction: ratelimit.ClassConfig{Quota: 60, Floor: 60, Cap: 60},
		GetPolicy:   ratelimit.ClassConfig{Quota: 10, Floor: 10, Cap: 10},
		Burst:       5, MaxHold: time.Nanosecond,
	}
	l, err := ratelimit.New(cfg)
	if err != nil {
		panic(err)
	}
	return l
}

type design struct {
	name  string
	build func(sc *Scenario)
}

var designs = []design{
	{"ideal (no quota)", func(sc *Scenario) { sc.Account = hugeAccount() }},
	{"a  fixed 10/s, engine 6", func(sc *Scenario) { sc.NewGate = fixed10 }},
	{"b  AIMD P=30, engine 6", func(sc *Scenario) { sc.NewGate = aimd }},
	{"b2 AIMD + engine 12 + Retry-After", func(sc *Scenario) {
		sc.NewGate, sc.Policy, sc.HonorRetryAfter = aimd, engine.Policy{MaxAttempts: 12}, true
	}},
	{"b3 b2 + reads through the gate", func(sc *Scenario) {
		sc.NewGate, sc.Policy, sc.HonorRetryAfter, sc.ReadAttempts = aimd, engine.Policy{MaxAttempts: 12}, true, 12
	}},
	{"c  no limiter, engine 6", func(sc *Scenario) {}},
	{"d  main legacy (4 workers)", func(sc *Scenario) { sc.Mode, sc.Workers = Legacy, 4 }},
	{"d0 main legacy, no quota", func(sc *Scenario) { sc.Mode, sc.Workers, sc.Account = Legacy, 4, hugeAccount() }},
}

// overlap is how the jobs start their deploy: none (all at t=0), tight (builds end
// within about a minute of each other) or calibrated (see scenario).
type overlap int

const (
	aligned overlap = iota
	tight
	calibrated
)

func scenario(d design, st Strategy, svcs []Service, seed uint64, ov overlap, background float64) Scenario {
	sc := Scenario{
		Name: d.name, Mode: Recoverable, Strategy: st, Services: svcs, Parallel: 30, Workers: 10,
		Timing: DefaultTiming(), Legacy: DefaultLegacyTiming(), Extras: DefaultExtras(), Account: DefaultAccount(), Seed: seed, Background: background,
	}
	if ov == tight {
		sc.BuildBase, sc.BuildPerFunction, sc.BuildSigma = 90*time.Second, 2*time.Second, 0.25
	}
	if ov == calibrated {
		// A job spends (210 s + 8 s per function) x lognormal(0.5) before it deploys:
		// calibrated so the median service (5 functions) takes about 6 minutes end to
		// end, the owner's manual redeploy median.
		sc.BuildBase, sc.BuildPerFunction, sc.BuildSigma = 210*time.Second, 8*time.Second, 0.5
	}
	d.build(&sc)
	if sc.Mode == Legacy {
		sc.NewGate = nil
	}
	return sc
}

func median[T cmp.Ordered](v []T) T {
	s := slices.Clone(v)
	slices.Sort(s)
	return s[len(s)/2]
}

func durations(r Result) (p50, p95, last time.Duration) {
	var d []time.Duration
	var end time.Time
	for _, p := range r.Procs {
		d = append(d, p.End.Sub(p.Start))
		if p.End.After(end) {
			end, last = p.End, p.End.Sub(p.Start)
		}
	}
	slices.Sort(d)
	return d[len(d)/2], d[len(d)*95/100], last
}

type row struct {
	name                                     string
	makespan, floor, p50, p95, last          []time.Duration
	throttles, failed, ctl, decreases, funcs []int
}

func runFamily(t *testing.T, st Strategy, ov overlap, seeds int, background float64) []row {
	var rows []row
	for _, d := range designs {
		r := row{name: d.name}
		for seed := uint64(1); seed <= uint64(seeds); seed++ {
			sc := scenario(d, st, Sample(APIServices, 46, seed), seed, ov, background)
			synctest.Test(t, func(t *testing.T) {
				res := Run(context.Background(), sc)
				p50, p95, last := durations(res)
				r.makespan = append(r.makespan, res.Makespan)
				r.floor = append(r.floor, res.FloorControl)
				r.p50, r.p95, r.last = append(r.p50, p50), append(r.p95, p95), append(r.last, last)
				r.throttles = append(r.throttles, int(res.Throttles))
				r.failed = append(r.failed, res.FailedServices)
				r.ctl = append(r.ctl, int(res.ControlCalls))
				r.decreases = append(r.decreases, int(res.Decreases))
				r.funcs = append(r.funcs, res.Functions)
				// The account never accepted more than its bucket allows: at most
				// quota (refill) + quota (burst) in any one second.
				if pk := res.Account.Control.PeakPerSecond; pk > 2*int(sc.Account.Control) {
					t.Errorf("%s: %d control plane calls accepted in one second, quota %v", sc.Name, pk, sc.Account.Control)
				}
				// With background traffic the floor assumes the others use their AVERAGE share; random arrivals
				// leave a little more room in some seconds, so allow 10 percent.
				if res.FailedServices == 0 && res.Makespan < res.FloorControl*90/100 {
					t.Errorf("%s: makespan %v below the quota floor %v", sc.Name, res.Makespan, res.FloorControl)
				}
			})
		}
		rows = append(rows, r)
	}
	return rows
}

func fmtD(v []time.Duration) string {
	m := median(v)
	lo, hi := slices.Min(v), slices.Max(v)
	return fmt.Sprintf("%s [%s-%s]", m.Round(time.Second), lo.Round(time.Second), hi.Round(time.Second))
}

func logTable(t *testing.T, title string, rows []row) {
	var b strings.Builder
	fmt.Fprintf(&b, "\n%s\n", title)
	fmt.Fprintf(&b, "%-36s | %-24s | %-10s | %-9s | %-9s | %-8s | %-8s | %-8s | %-6s\n", "design", "release wall-clock", "quota floor", "svc p50", "svc p95", "throttles", "failed svc", "ctl calls", "AIMD dec")
	for _, r := range rows {
		fmt.Fprintf(&b, "%-36s | %-24s | %-10s | %-9s | %-9s | %-8d | %-8d | %-8d | %-6d\n", r.name, fmtD(r.makespan), median(r.floor).Round(time.Second),
			median(r.p50).Round(time.Second), median(r.p95).Round(time.Second), median(r.throttles), median(r.failed), median(r.ctl), median(r.decreases))
	}
	t.Log(b.String())
}

// TestReleaseTable prints the numbers of docs/recovery/RATE-LIMIT.md: a release of
// 46 services drawn from the api repo (5 samples), 30 at a time. Run it with
// `go test -v -run TestReleaseTable ./internal/recovery/ratelimit/sim`.
func TestReleaseTable(t *testing.T) {
	const seeds = 5
	var sizes []string
	for s := uint64(1); s <= seeds; s++ {
		sizes = append(sizes, fmt.Sprint(TotalFunctions(Sample(APIServices, 46, s))))
	}
	t.Logf("functions per sample (46 services each): %s", strings.Join(sizes, ", "))
	logTable(t, "DIRECT, calibrated build stagger (release wall-clock includes the build)", runFamily(t, Direct, calibrated, seeds, 0))
	logTable(t, "DIRECT, tight build stagger (heavy overlap of the deploy phases)", runFamily(t, Direct, tight, seeds, 0))
	logTable(t, "DIRECT, no build: the first 30 jobs deploy at t=0 (worst case for the quota)", runFamily(t, Direct, aligned, seeds, 0))
	logTable(t, "CANARY, calibrated build stagger", runFamily(t, Canary, calibrated, seeds, 0))
}

// TestReleaseTableBackground is TestReleaseTable with OTHER callers on the account quota: they
// use 20 percent (3 req/s) and 40 percent (6 req/s) of the 15 req/s of the control plane for the
// whole release, at random. Run it with
// `go test -v -run TestReleaseTableBackground ./internal/recovery/ratelimit/sim`.
func TestReleaseTableBackground(t *testing.T) {
	const seeds = 5
	for _, bg := range []float64{0.2, 0.4} {
		pct := int(bg * 100)
		logTable(t, fmt.Sprintf("DIRECT, calibrated build stagger, background %d%%", pct), runFamily(t, Direct, calibrated, seeds, bg))
		logTable(t, fmt.Sprintf("DIRECT, tight build stagger, background %d%%", pct), runFamily(t, Direct, tight, seeds, bg))
		logTable(t, fmt.Sprintf("DIRECT, no build (all 30 at t=0), background %d%%", pct), runFamily(t, Direct, aligned, seeds, bg))
		logTable(t, fmt.Sprintf("CANARY, calibrated build stagger, background %d%%", pct), runFamily(t, Canary, calibrated, seeds, bg))
	}
}

// The same model with a quota nobody can exceed finishes every service, so the
// failures of the other rows come from the quota and not from the model.
func TestNoQuotaNoFailures(t *testing.T) {
	for _, st := range []Strategy{Direct, Canary} {
		for _, d := range []design{designs[0], designs[7]} {
			sc := scenario(d, st, Sample(APIServices, 46, 3), 3, calibrated, 0)
			if d.name == designs[7].name && st == Canary {
				continue // hours of virtual time, nothing new
			}
			synctest.Test(t, func(t *testing.T) {
				r := Run(context.Background(), sc)
				if r.FailedServices != 0 || r.Throttles != 0 {
					t.Fatalf("%s %s: failed %d throttles %d: %v", d.name, st, r.FailedServices, r.Throttles, r.Failures)
				}
			})
		}
	}
}

// One big service alone in the account: the AIMD rate starts at its fair share of
// 30 deploys (0.5 req/s) and has to climb; with parallelDeploys=1 it starts at the
// cap. This is the price of a conservative R0 in the tail of a release.
func TestLargeServiceAlone(t *testing.T) {
	svc := Service{Path: "services/admins", Functions: 76}
	for _, tc := range []struct {
		name     string
		parallel int
		legacy   bool
	}{{"AIMD parallelDeploys=1", 1, false}, {"AIMD parallelDeploys=30", 30, false}, {"legacy", 0, true}} {
		synctest.Test(t, func(t *testing.T) {
			acct := NewAccount(DefaultAccount())
			cfg := ProcessConfig{Account: acct, Strategy: Direct, Workers: 10, Timing: DefaultTiming(), Extras: DefaultExtras(), Seed: 1}
			var r ProcResult
			if tc.legacy {
				cfg.Workers = 4
				r = RunLegacy(context.Background(), svc, cfg, DefaultLegacyTiming())
			} else {
				cfg.Gate = aimd(tc.parallel)
				r = RunRecoverable(context.Background(), svc, cfg)
			}
			t.Logf("%-26s: %v, failed=%v, control calls=%d, throttles=%d", tc.name, r.End.Sub(r.Start).Round(time.Second), r.Failed, acct.Stats().Control.Accepted, acct.Stats().Control.Throttled)
		})
	}
}
