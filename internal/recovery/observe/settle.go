package observe

import (
	"context"
	"slices"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// AliasWant is what a final read of an alias must show: the alias serves only Want, with weight 1.
// Accept lists the versions a re-read may show while AWS settles: Want, and the version the alias
// served before the move. Any other version is foreign to this operation and is not retried.
type AliasWant struct {
	Want   string
	Accept []string
}

// Outcomes of SettleAlias.
const (
	SettleMatched = "matched"
	SettleDiffers = "differs"
	SettleForeign = "foreign-version"
)

// AliasSettle is what the re-reads of one alias saw.
type AliasSettle struct {
	Reads      int                // re-reads made; the observation before them is not counted
	Outcome    string             // SettleMatched, SettleDiffers or SettleForeign
	Version    string             // FunctionVersion of the last read
	Weights    map[string]float64 // routing of the last read
	RevisionID string             // RevisionId of the alias in the last read
	ReadAt     time.Time          // when the last read was made
}

// SettleAlias re-reads one alias directly from AWS (GetAlias, not cached), waiting wait before each
// read and making at most maxReads of them. A read that matches want is followed by a full
// observation of the function, so the snapshot the baseline is written from carries that read's
// RevisionIds, version and configuration, not the ones from before it. A read that shows a version
// outside want.Accept stops at once. sleep and now are injected.
func SettleAlias(ctx context.Context, r awsapi.LambdaReader, aliasName string, t Target, want AliasWant,
	sleep func(context.Context, time.Duration) error, now func() time.Time, maxReads int, wait time.Duration) (model.FunctionSnapshot, AliasSettle, error) {
	var st AliasSettle
	for st.Reads < maxReads {
		if err := sleep(ctx, wait); err != nil {
			return model.FunctionSnapshot{}, st, err
		}
		st.Reads++
		out, err := readAlias(ctx, r, t.Name, aliasName)
		if err != nil {
			return model.FunctionSnapshot{}, st, err
		}
		st.ReadAt = now()
		if out == nil {
			st.Outcome = SettleDiffers
			return model.FunctionSnapshot{}, st, nil
		}
		st.Version = aws.ToString(out.FunctionVersion)
		st.Weights = routing(out)
		st.RevisionID = aws.ToString(out.RevisionId)
		if onlyWeight(st.Weights, want.Want) {
			fs, err := observeFunction(ctx, r, aliasName, t.Name)
			if err != nil {
				return model.FunctionSnapshot{}, st, err
			}
			st.Outcome = SettleMatched
			return fs, st, nil
		}
		if !slices.Contains(want.Accept, st.Version) {
			st.Outcome = SettleForeign
			return model.FunctionSnapshot{}, st, nil
		}
	}
	st.Outcome = SettleDiffers
	return model.FunctionSnapshot{}, st, nil
}

// onlyWeight: the routing is exactly {v: 1}.
func onlyWeight(w map[string]float64, v string) bool {
	x, ok := w[v]
	return len(w) == 1 && ok && x == 1
}
