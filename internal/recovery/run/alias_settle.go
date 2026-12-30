package run

import (
	"fmt"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// A final read of an alias can lag the move that the deploy just made (AWS is eventually
// consistent): these bounds cover about 15 s of re-reads.
const (
	aliasSettleReads = 5
	aliasSettleWait  = 3 * time.Second
)

// settleAlias re-reads the alias of key until it serves only v, or until a read or observation
// shows a version that is neither v nor the one the alias served before this deploy.
func (x *executor) settleAlias(key, v string, first map[string]float64) (model.FunctionSnapshot, observe.AliasSettle, error) {
	accept := []string{v}
	if prev := x.baselines[key].BlueVersion; prev != "" && prev != v {
		accept = append(accept, prev)
	}
	target := observe.Target{Key: key, Name: x.nameOf(key)}
	return observe.SettleAlias(x.ctx, x.r.d.Clients.reader(), x.r.in.Alias, target,
		observe.AliasWant{Want: v, Accept: accept, First: first}, x.r.clk.Sleep, x.r.clk.Now, aliasSettleReads, aliasSettleWait)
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
