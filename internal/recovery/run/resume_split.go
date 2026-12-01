package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// CheckSplitAliases is the part of the split-alias preflight that a resume cannot judge from the alias alone. The preflight of
// the deploy refuses an alias that already splits traffic (deployer.RoleCompatibilityError with SplitAlias); a resume of a
// canary or gradual rollout finds exactly that alias, because the dead process left it at a stage. The split is the operation's
// OWN when a rollout step of this operation explains it: an UPDATE_ALIAS row of the function, CONFIRMED or still pending (the
// resume verifies a pending one), whose version is the live version and whose weight on the base version is what the percentage
// of the step leaves. Any other split is somebody else's and is refused with the same error the preflight gives.
//
// splits are the refusals the preflight deferred. It reads only: it runs before the lease is taken.
func CheckSplitAliases(ctx context.Context, d Deps, in Input, splits []deployer.RoleCompatibilityError) error {
	if len(splits) == 0 {
		return nil
	}
	if d.Store == nil {
		return splits[0]
	}
	pk := model.PartitionKey(in.Account, in.Region, in.Service, in.Stage)
	state, err := d.Store.GetState(ctx, pk)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return splits[0]
		}
		return fmt.Errorf("resume: read STATE: %w", err)
	}
	if state.ActiveOperationID == "" {
		return splits[0]
	}
	rows, err := d.Store.ListSteps(ctx, pk, state.ActiveOperationID)
	if err != nil {
		return fmt.Errorf("resume: read the ledger: %w", err)
	}
	alias := in.Alias
	if alias == "" {
		alias = "live"
	}
	for _, s := range splits {
		out, err := d.Clients.reader().GetAlias(ctx, &lambda.GetAliasInput{FunctionName: aws.String(s.FunctionName), Name: aws.String(alias)})
		if err != nil {
			if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
				continue // no alias, no split
			}
			return fmt.Errorf("resume: read alias %s of %s: %w", alias, s.FunctionName, err)
		}
		var weights map[string]float64
		if out.RoutingConfig != nil {
			weights = out.RoutingConfig.AdditionalVersionWeights
		}
		if !ownSplit(rows, s.FunctionName, alias, aws.ToString(out.FunctionVersion), weights) {
			return s
		}
	}
	return nil
}

// ownSplit says whether a rollout step of the operation put the alias where it is.
func ownSplit(rows []model.Step, function, alias, version string, weights map[string]float64) bool {
	if len(weights) != 1 {
		return false
	}
	for _, r := range rows {
		if r.Kind != model.StepUpdateAlias || r.Function != function {
			continue
		}
		if r.Status != model.StepConfirmed && r.Status != model.StepIntent && r.Status != model.StepUnknown {
			continue
		}
		var d struct {
			Alias        string `json:"alias"`
			Blue         string `json:"blue"`
			From         string `json:"from"`
			GreenPercent int    `json:"greenPercent"`
			Version      string `json:"version"`
		}
		if json.Unmarshal([]byte(r.Desired), &d) != nil || d.GreenPercent <= 0 || d.GreenPercent >= 100 || d.Version == "" {
			continue
		}
		base := d.Blue
		if base == "" {
			base = d.From
		}
		if (d.Alias != "" && d.Alias != alias) || d.Version != version {
			continue
		}
		if w, ok := weights[base]; ok && math.Abs(w-float64(100-d.GreenPercent)/100) < 1e-6 {
			return true
		}
	}
	return false
}
