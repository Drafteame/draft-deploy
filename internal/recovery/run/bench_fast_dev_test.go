package run

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// TestBenchFastDev70 runs a whole direct dev deploy of 70 changed functions against fakes with 80 ms of latency on every
// Lambda call, the real limiter of a dev release and REAL waits, and prints when the code went live and when the deploy
// ended, with the old defaults (60 s watch, pings 1 s apart) and the new ones (no watch, pings 7 s apart). It takes a few
// minutes: BENCH_FAST_DEV=1 enables it.
func TestBenchFastDev70(t *testing.T) {
	if os.Getenv("BENCH_FAST_DEV") == "" {
		t.Skip("BENCH_FAST_DEV not set")
	}
	for _, sc := range []struct {
		name string
		old  bool
	}{{"before (60 s watch, pings 1 s apart)", true}, {"after (no watch, pings 7 s apart)", false}} {
		t.Run(sc.name, func(t *testing.T) {
			e := newEnv(t)
			e.realSHA = true
			for i := range 70 {
				e.serverlessFn(fmt.Sprintf("f%02d", i), fmt.Sprintf("code-f%02d", i))
			}
			e.seedService()
			var fns []pkgFn
			for i := range 70 {
				fns = append(fns, pkgFn{key: fmt.Sprintf("f%02d", i), code: fmt.Sprintf("code2-f%02d", i)})
			}
			in := e.execInput(e.uploadPkg(i64(1), fns...), "x1")
			in.Concurrency = DefaultConcurrency
			flags := strategy.Flags{}
			if sc.old {
				sixty := 60
				flags.WatchSeconds = &sixty
			}
			r, err := strategy.Resolve("dev", nil, flags)
			if err != nil {
				t.Fatal(err)
			}
			if sc.old {
				r.PingSpacing = time.Second
			}
			in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyDirect, r.Policy()
			lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
			if err != nil {
				t.Fatal(err)
			}
			d := profileDepsWrapped(e, func(l awsapi.Lambda) awsapi.Lambda {
				return ratelimit.WrapLambda(lim, benchLam{Lambda: l, lat: 80 * time.Millisecond, log: &benchLog{}})
			})
			d.Clients.Metrics = &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
			d.Sleep = nil // real waits
			start := time.Now()
			var mu sync.Mutex
			var live, last time.Time
			var maxGap time.Duration
			d.Progress = func(line string) {
				now := time.Now()
				mu.Lock()
				defer mu.Unlock()
				if gap := now.Sub(maxTime(last, start)); gap > maxGap {
					maxGap = gap
				}
				last = now
				if strings.HasPrefix(line, "traffic swap") && strings.Contains(line, "live at") {
					live = now
				}
				t.Logf("%6.1fs  [INFO] %s", now.Sub(start).Seconds(), line)
			}
			s, err := Run(t.Context(), d, in)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			t.Cleanup(func() { s.Finish(nil) })
			res, err := s.Execute()
			end := time.Now()
			if err != nil || res.Status != model.OpSucceeded {
				t.Fatalf("deploy: %v %+v", err, res)
			}
			t.Logf("RESULT %s: live at %.1fs, ended at %.1fs, %.1fs after live, longest gap between lines %.1fs", sc.name, live.Sub(start).Seconds(), end.Sub(start).Seconds(), end.Sub(live).Seconds(), maxGap.Seconds())
		})
	}
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
