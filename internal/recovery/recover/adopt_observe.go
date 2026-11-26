package recover

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
)

// The observation of adopt is retried while AWS settles: the same bounds as the
// deploy's (run: stableTries and stableWait).
const (
	adoptTries = 5
	adoptWait  = 10 * time.Second
)

// observeStable reads AWS until the observation can be trusted as "what is in
// AWS": every function that exists is stable (Active or Inactive, no update in
// progress, none Failed) and two consecutive photos are equal in everything that
// reaches the baseline. A function that is still updating, or a service that
// keeps changing between the two photos, is waited for a bounded time and then
// refused (ErrAdoptUnstable): adopting a moving target would record a state that
// never was. A failed function is refused at once (waiting does not fix it).
func observeStable(ctx context.Context, d AdoptDeps, targets []observe.Target) (model.Snapshot, error) {
	sleep := d.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	var last string
	for try := 1; ; try++ {
		first, err := d.Observe(ctx, targets)
		if err != nil {
			return model.Snapshot{}, fmt.Errorf("adopt: observe AWS: %w", err)
		}
		verdict, err := judge(first)
		if err != nil {
			return model.Snapshot{}, err
		}
		if verdict == settled {
			second, err := d.Observe(ctx, targets)
			if err != nil {
				return model.Snapshot{}, fmt.Errorf("adopt: observe AWS: %w", err)
			}
			if v2, err := judge(second); err != nil {
				return model.Snapshot{}, err
			} else if v2 == settled {
				a, b := fingerprint(first), fingerprint(second)
				if a != "" && a == b {
					return second, nil
				}
				last = "AWS changed between two consecutive observations"
			} else {
				last = "a function is still updating"
			}
		} else {
			last = "a function is still updating"
		}
		if try >= adoptTries {
			return model.Snapshot{}, fmt.Errorf("%w: %s after %d tries", ErrAdoptUnstable, last, adoptTries)
		}
		if err := sleep(ctx, adoptWait); err != nil {
			return model.Snapshot{}, err
		}
	}
}

type verdict int

const (
	settled verdict = iota
	updating
)

// judge classifies a photo with L3's stability rule: Active and Inactive are
// stable (an idle function in a VPC is Inactive), Pending or an update in
// progress is retryable, anything else (Failed, empty, unknown) is terminal.
func judge(snap model.Snapshot) (verdict, error) {
	out := settled
	for _, k := range slices.Sorted(maps.Keys(snap.Functions)) {
		f := snap.Functions[k]
		if !f.Exists {
			continue
		}
		switch {
		case f.State == "Pending" || f.LastUpdateStatus == "InProgress":
			out = updating
		case f.State != "Active" && f.State != "Inactive", f.LastUpdateStatus == "Failed":
			return 0, fmt.Errorf("%w: function %q is %s (last update %s): fix it before adopting", ErrAdoptUnstable, k,
				orDash(f.State), orDash(f.LastUpdateStatus))
		}
	}
	return out, nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// fingerprint is the canonical encoding of what would be persisted (the same
// bytes the baseline hashes): two photos with the same fingerprint are equal for
// the baseline. Env values are not part of it (they are never serialized); a
// change of an env value shows in the RevisionId of the published configuration.
func fingerprint(snap model.Snapshot) string {
	b, _, err := baseline.Encode(baseline.Doc{Version: baseline.FormatVersion, Snapshot: snap})
	if err != nil {
		return ""
	}
	return string(b)
}

// checkBaselineable refuses an observation the next deploy could not compare
// against: a function without an alias, without the RevisionId of its published
// configuration (L3 would read the missing side as "not comparable" and report no
// drift, ever) or without the version the alias serves.
func checkBaselineable(snap model.Snapshot) error {
	for _, k := range slices.Sorted(maps.Keys(snap.Functions)) {
		f := snap.Functions[k]
		var missing string
		switch {
		case f.AliasName == "":
			missing = "no alias"
		case len(f.AliasRouting) == 0:
			missing = "the alias serves no version"
		case len(f.AliasRouting) != 1 || !servesWhole(f.AliasRouting):
			missing = "the alias splits traffic between versions (a canary or gradual rollout in progress): a rollback would restore that split; finish or revert it first"
		case f.Published.RevisionID == "":
			missing = "no RevisionId of the published configuration"
		}
		if missing != "" {
			return fmt.Errorf("%w: function %q: %s (the baseline would not be comparable)", ErrAdoptIncomplete, k, missing)
		}
	}
	return nil
}

// servesWhole reports whether the routing sends all traffic to one version.
func servesWhole(routing map[string]float64) bool {
	for _, w := range routing {
		return w == 1
	}
	return false
}
