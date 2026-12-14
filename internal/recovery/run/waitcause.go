package run

import (
	"fmt"
	"sync"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/ratelimit"
)

// QuotaWaits is the cause of the waits the heartbeat reports (heartbeat.SetWaits): it says "the Lambda quota" with the
// throttles and the rate when, since the last time it was asked, the limiter held a call back or AWS throttled one, and ""
// while nothing did. The figures are the totals of the process, so a reader sees them grow from one line to the next.
func QuotaWaits(l *ratelimit.Limiter) func() string {
	if l == nil {
		return func() string { return "" }
	}
	var mu sync.Mutex
	var prev ratelimit.Stats
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		cur := l.Stats()
		held := cur.Control.Waited + cur.GetFunction.Waited + cur.GetPolicy.Waited - (prev.Control.Waited + prev.GetFunction.Waited + prev.GetPolicy.Waited)
		throttled := cur.Control.Throttles + cur.GetFunction.Throttles + cur.GetPolicy.Throttles - (prev.Control.Throttles + prev.GetFunction.Throttles + prev.GetPolicy.Throttles)
		prev = cur
		if held <= 0 && throttled <= 0 {
			return ""
		}
		total := cur.Control.Throttles + cur.GetFunction.Throttles + cur.GetPolicy.Throttles
		waited := cur.Control.Wait + cur.GetFunction.Wait + cur.GetPolicy.Wait
		return fmt.Sprintf("the Lambda quota: %d throttles, rate %.1f req/s (reads %.1f req/s), %s of calls held",
			total, cur.Control.Rate, cur.GetFunction.Rate, waited.Round(time.Second))
	}
}
