package run

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// clearedTriggers names the functions whose list of events became empty: the deploy that closed the base generation
// synchronized triggers for them (a confirmed SYNC_TRIGGERS apply) and this package declares none. Only those get a RemoveAll
// step: a function that never had events costs no call, and one whose triggers were already removed is not visited again.
// A rolled back generation is skipped (it did not change what the live service has); the first deploy found decides.
func clearedTriggers(ctx context.Context, st *store.Store, pk string, base int64, manifest model.Manifest) (map[string]bool, error) {
	declared := func(m model.ManifestFunction) bool {
		v, ok, _ := cfgValue(m, "events")
		list, _ := v.([]any)
		return ok && len(list) > 0
	}
	var candidates []string
	for _, m := range manifest.Functions {
		if !declared(m) {
			candidates = append(candidates, m.Name)
		}
	}
	out := map[string]bool{}
	if len(candidates) == 0 {
		return out, nil
	}
	for g := base; g >= 1 && g > base-liveLookback; g-- {
		found, err := st.ListOpsClosedAt(ctx, pk, g)
		if err != nil {
			return nil, err
		}
		if len(found) != 1 {
			return out, nil
		}
		op := found[0]
		if op.Status == model.OpRolledBack {
			continue
		}
		if op.Kind != model.OpKindDeploy || op.Status != model.OpSucceeded {
			return out, nil
		}
		steps, err := st.ListSteps(ctx, pk, strings.TrimPrefix(op.SK, "OP#"))
		if err != nil {
			return nil, err
		}
		for _, s := range steps {
			if s.Kind == model.StepSyncTriggers && s.Status == model.StepConfirmed && syncMode(s.Desired) == "apply" {
				for _, c := range candidates {
					if s.Function == c {
						out[c] = true
					}
				}
			}
		}
		return out, nil
	}
	return out, nil
}

func syncMode(desired string) string {
	var d struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(desired), &d) != nil {
		return ""
	}
	return d.Mode
}
