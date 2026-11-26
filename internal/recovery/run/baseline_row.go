package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/alias"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// persistBaselines writes X6's Baseline of each function that will roll out (its
// BlueVersion and traffic class) into the FUNCTION row of the operation, ONCE and
// before the alias of any function moves: under the lease fence, with a condition
// that neither attribute exists yet, so it is never overwritten. A new alias
// (empty BlueVersion) has nothing to record; an empty class means "not measured".
func (x *executor) persistBaselines() error {
	for _, key := range slices.Sorted(maps.Keys(x.baselines)) {
		b := x.baselines[key]
		if b.BlueVersion == "" {
			continue
		}
		changes := []store.Change{store.Set("blueVersion", b.BlueVersion)}
		if b.Traffic != "" {
			changes = append(changes, store.Set("trafficClass", model.TrafficClass(b.Traffic)))
		}
		fk := model.Key{PK: x.s.PK, SK: model.FunctionSK(x.opID, key)}
		row, err := x.r.d.Store.GetFunction(x.ctx, x.s.PK, x.opID, key)
		if err != nil {
			return fmt.Errorf("run: read the FUNCTION row of %q: %w", key, err)
		}
		w := store.UpdateRow(fk, row.Revision, changes, store.NotExists("blueVersion"), store.NotExists("trafficClass"))
		for range maxUnknownRetries {
			if _, err = x.s.Lease.TransactInfo(x.ctx, w); !errors.Is(err, store.ErrResultUnknown) {
				break
			}
		}
		if err != nil {
			return fmt.Errorf("run: persist the alias baseline of %q: %w", key, err)
		}
	}
	return nil
}

// ReadAliasBaseline rebuilds X6's Baseline of a function from the ledger, with no
// memory of the process that ran it: what R3 and R4 call instead of
// alias.Controller.Baseline, which would answer BlueVersion=green or ErrSplitTraffic
// once the alias moved. An unknown class reads as low traffic (the stricter one).
func ReadAliasBaseline(ctx context.Context, s *store.Store, pk, opID, functionKey string) (alias.Baseline, error) {
	row, err := s.GetFunction(ctx, pk, opID, functionKey)
	if err != nil {
		return alias.Baseline{}, fmt.Errorf("run: read the alias baseline of %q: %w", functionKey, err)
	}
	ab := row.AliasBaseline()
	traffic := telemetry.TrafficClass(ab.Traffic)
	if ab.BlueVersion != "" && traffic == "" {
		// The class was not recorded for an alias that existed: X6 reads an empty class as
		// "with traffic" (the laxer judgement), so read it as low, the stricter one.
		traffic = telemetry.TrafficLow
	}
	return alias.Baseline{BlueVersion: ab.BlueVersion, Traffic: traffic}, nil
}
