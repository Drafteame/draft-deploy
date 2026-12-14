package run

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/heartbeat"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// timedLog is a deploy log that remembers when each line was written.
type timedLog struct {
	mu    sync.Mutex
	lines []string
	at    []time.Time
}

func (l *timedLog) add(line string) {
	l.mu.Lock()
	l.lines, l.at = append(l.lines, line), append(l.at, time.Now())
	l.mu.Unlock()
}

func (l *timedLog) last() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.at) == 0 {
		return time.Time{}
	}
	return l.at[len(l.at)-1]
}

// maxGap is the longest silence between start, every line and end.
func (l *timedLog) maxGap(start, end time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	prev, gap := start, time.Duration(0)
	for _, t := range append(append([]time.Time{}, l.at...), end) {
		gap, prev = max(gap, t.Sub(prev)), t
	}
	return gap
}

// stallLam makes every UpdateAlias slow and throttles the first ones, as the account's Lambda quota does when a full release
// runs alongside the deploy.
type stallLam struct {
	awsapi.Lambda
	stall     time.Duration
	throttles *atomic.Int64
}

func (s stallLam) UpdateAlias(ctx context.Context, in *lambda.UpdateAliasInput, o ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	time.Sleep(s.stall)
	if s.throttles.Add(-1) >= 0 {
		return nil, &lambdatypes.TooManyRequestsException{Message: aws.String("Rate exceeded"), RetryAfterSeconds: aws.String("1")}
	}
	return s.Lambda.UpdateAlias(ctx, in, o...)
}

// While the Lambda quota throttles the alias moves, the deploy log never stays silent for longer than the heartbeat period
// (15 s in production, 100 ms here), and the heartbeat says what the deploy waits for and why.
func TestLogNeverGoesSilentWhileThrottled(t *testing.T) {
	const every = 100 * time.Millisecond
	e := newEnv(t)
	e.realSHA = true
	for i := range 4 {
		e.serverlessFn(fmt.Sprintf("f%02d", i), fmt.Sprintf("code-f%02d", i))
	}
	e.seedService()
	var fns []pkgFn
	for i := range 4 {
		fns = append(fns, pkgFn{key: fmt.Sprintf("f%02d", i), code: fmt.Sprintf("code2-f%02d", i)})
	}
	in := e.execInput(e.uploadPkg(i64(1), fns...), "x1")
	in.Concurrency = 3
	r, err := strategy.Resolve("dev", nil, strategy.Flags{})
	if err != nil {
		t.Fatal(err)
	}
	r.PingSpacing = 50 * time.Millisecond // the pings of the final check are not what this test is about
	in.Resolved, in.Strategy, in.Rollout = &r, deployer.RolloutStrategyDirect, r.Policy()
	lim, err := ratelimit.New(ratelimit.ForParallelDeploys(1))
	if err != nil {
		t.Fatal(err)
	}
	throttles := &atomic.Int64{}
	throttles.Store(2)
	d := profileDepsWrapped(e, func(l awsapi.Lambda) awsapi.Lambda {
		return ratelimit.WrapLambda(lim, stallLam{Lambda: l, stall: 150 * time.Millisecond, throttles: throttles})
	})
	d.Clients.Metrics = &cwBatch{traffic: func(string) bool { return true }, green: func(string) float64 { return 0 }}
	d.Sleep = nil // real waits: the throttle holds and the retries take real time
	tl := &timedLog{}
	d.Progress = tl.add
	b := heartbeat.New(heartbeat.Options{Every: every, Last: tl.last, Emit: tl.add})
	defer heartbeat.Use(b)()
	stop := heartbeat.Start(t.Context())
	heartbeat.SetWaits(QuotaWaits(lim))

	start := time.Now()
	s, err := Run(t.Context(), d, in)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	t.Cleanup(func() { s.Finish(nil) })
	res, err := s.Execute()
	end := time.Now()
	stop()
	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("deploy: %v %+v", err, res)
	}
	if throttles.Load() >= 0 {
		t.Fatalf("the throttling did not happen (%d left)", throttles.Load())
	}
	if gap := tl.maxGap(start, end); gap > 3*every {
		t.Errorf("the log was silent for %s (heartbeat every %s):\n%s", gap, every, strings.Join(tl.lines, "\n"))
	}
	quota := false
	for _, l := range tl.lines {
		quota = quota || (strings.Contains(l, "waiting on the Lambda quota") && strings.Contains(l, "throttles") && strings.Contains(l, "req/s"))
	}
	if !quota {
		t.Errorf("no heartbeat line says it waits on the Lambda quota:\n%s", strings.Join(tl.lines, "\n"))
	}
}
