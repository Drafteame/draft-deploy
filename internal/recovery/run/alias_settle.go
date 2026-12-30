package run

import (
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// acceptFor lists the versions the alias of key may show while AWS settles after the move to v: v,
// and the version the alias served before this deploy.
func (x *executor) acceptFor(key, v string) []string {
	accept := []string{v}
	if prev := x.baselines[key].BlueVersion; prev != "" && prev != v {
		accept = append(accept, prev)
	}
	return accept
}

// settleAlias re-reads the alias of key until it serves only v, or until a read or observation
// shows a version that is neither v nor the one the alias served before this deploy. The bounds
// depend on whether the function has provisioned concurrency (see observe.SettleBounds).
func (x *executor) settleAlias(key, v string, fs model.FunctionSnapshot, first map[string]float64) (model.FunctionSnapshot, observe.AliasSettle, error) {
	target := observe.Target{Key: key, Name: x.nameOf(key)}
	reads, wait := observe.SettleBounds(fs.ProvisionedConcurrency != nil)
	return observe.SettleAlias(x.ctx, x.r.d.Clients.reader(), x.r.in.Alias, target,
		observe.AliasWant{Want: v, Accept: x.acceptFor(key, v), First: first}, x.r.clk.Sleep, x.r.clk.Now, reads, wait)
}

// aliasMismatch is the refusal of checkFinal when the alias does not settle.
func (x *executor) aliasMismatch(key, want string, first map[string]float64, st observe.AliasSettle) error {
	return fmt.Errorf("%w: the alias of %q does not serve only the version this run published: %s",
		ErrAliasMismatch, key, st.Describe(x.nameOf(key), x.r.in.Alias, want, first))
}

// settledLine is the job log line of an alias that the re-reads settled.
func (x *executor) settledLine(key, want string, first map[string]float64, st observe.AliasSettle) string {
	return fmt.Sprintf("alias of %s settled after %d re-read(s) to serve only %s (first observation: weights %v)", key, st.Reads, want, first)
}
