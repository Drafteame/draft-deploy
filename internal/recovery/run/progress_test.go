package run

import (
	"strings"
	"sync"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/strategy"
)

// progressLog collects the lines of Deps.Progress.
type progressLog struct {
	mu    sync.Mutex
	lines []string
}

func (p *progressLog) add(l string) {
	p.mu.Lock()
	p.lines = append(p.lines, l)
	p.mu.Unlock()
}

func (p *progressLog) has(prefix string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// One line per phase end, named like the spans of the trace, and a progress line every 10 functions, not one per function.
func TestProgressLinesOfADirectDeploy(t *testing.T) {
	_, in, _, d := parService(t, 25, 8)
	pl := &progressLog{}
	d.Progress = pl.add
	rep, err := Deploy(t.Context(), d, fastDevInput(t, "dev", in, strategy.Flags{}))
	if err != nil || rep.Result != string(model.OpSucceeded) {
		t.Fatalf("Deploy: %v %+v", err, rep)
	}
	for _, want := range []string{
		"prepare: observed 10/25 functions", "prepare: observed 20/25 functions", "prepare: lease, verify, observe, plan in ",
		"publish: 10/25 functions", "publish: 20/25 functions", "publish: 25/25 in ",
		"traffic swap: 10/25 aliases", "traffic swap: 20/25 aliases", "traffic swap: 25 aliases at 100%, live at ",
		"traffic swap: validated in ",
		"finalize: ",
		// The sub-steps of prepare, as each ends, the traffic baselines and the strategy that runs.
		"prepare: verify done in ", "prepare: lease done in ", "prepare: observe done in ", "prepare: plan done in ",
		"prepare: traffic baselines 10/25 functions", "prepare: traffic baselines 20/25 functions", "prepare: baselines done in ",
		"Rollout: strategy=direct",
	} {
		if !pl.has(want) {
			t.Errorf("no progress line starting %q in %q", want, pl.lines)
		}
	}
	// About one line per 10 functions: 25 functions make 2 intermediate lines per phase, never 25 (25 lines: the 11 of the phases,
	// 5 sub-steps of prepare, 2 of the baselines, the Rollout line and the 6 finalize sub-steps: tail step, log retention,
	// prune, prune secrets, final observation, close).
	if n := len(pl.lines); n != 25 {
		t.Errorf("%d progress lines, want 25: %q", n, pl.lines)
	}
	for _, bad := range []string{"prepare: observed 25/25", "publish: 5/25", "publish: 11/25", "traffic swap: 25/25"} {
		if pl.has(bad) {
			t.Errorf("unexpected line %q", bad)
		}
	}
	// The phases come in order.
	order := []string{"prepare:", "publish: 25/25", "traffic swap: 25 aliases", "traffic swap: validated", "finalize:"}
	at := -1
	for _, prefix := range order {
		found := -1
		for i, l := range pl.lines {
			if strings.HasPrefix(l, prefix) {
				found = i
			}
		}
		if found <= at {
			t.Errorf("%q is out of order in %q", prefix, pl.lines)
		}
		at = found
	}
}

// A safe deploy says it is watching, so a 60 s wait is not mistaken for a hang.
func TestProgressSaysTheWatchBegan(t *testing.T) {
	_, in, _, d := parService(t, 2, 2)
	pl := &progressLog{}
	d.Progress = pl.add
	if _, err := Deploy(t.Context(), d, fastDevInput(t, "dev", in, strategy.Flags{SafeDeploy: true})); err != nil {
		t.Fatal(err)
	}
	if !pl.has("traffic swap: watching CloudWatch for 1m0s") {
		t.Errorf("lines %q", pl.lines)
	}
}
