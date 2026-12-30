package observe

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// AliasWant is what a final read of an alias must show: the alias serves only Want, with weight 1.
// Accept lists the versions a re-read may show while AWS settles: Want, and the version the alias
// served before the move. First is the routing of the observation that asked for the re-reads; a
// version in it that is not in Accept is foreign, and nothing is re-read.
type AliasWant struct {
	Want   string
	Accept []string
	First  map[string]float64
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
	Version    string             // FunctionVersion of the last read (or the foreign one)
	Weights    map[string]float64 // routing of the last read
	RevisionID string             // RevisionId of the alias in the last read
	ReadAt     time.Time          // when the last read was made
}

// Re-read bounds. An alias that has provisioned concurrency is re-provisioned by its move: AWS
// shows the routing between the two versions for minutes, so it gets the bound of the wait for
// that concurrency (90 reads 10 s apart, the runtime step's own 15 minutes). Any other alias
// settles in about 15 s.
const (
	shortSettleReads       = 5
	shortSettleWait        = 3 * time.Second
	provisionedSettleReads = 90
	provisionedSettleWait  = 10 * time.Second
)

// SettleBounds returns the re-reads and the wait between them for an alias, by whether its function has
// provisioned concurrency.
func SettleBounds(provisioned bool) (int, time.Duration) {
	if provisioned {
		return provisionedSettleReads, provisionedSettleWait
	}
	return shortSettleReads, shortSettleWait
}

// SettleAlias re-reads one alias directly from AWS (GetAlias, not cached), waiting wait before each
// read and making at most maxReads of them. A read whose routing is only want is followed by a full
// observation of the function; the outcome is matched only if that observation also shows only want,
// so the snapshot the baseline is written from is not one read before the move. A routing with a
// version outside Accept, in a read or in that observation, stops at once. A routing between Accept
// versions is waited for. sleep and now are injected.
func SettleAlias(ctx context.Context, r awsapi.LambdaReader, aliasName string, t Target, want AliasWant,
	sleep func(context.Context, time.Duration) error, now func() time.Time, maxReads int, wait time.Duration) (model.FunctionSnapshot, AliasSettle, error) {
	var st AliasSettle
	if v, ok := foreignKey(want.First, want.Accept); ok {
		st.Outcome, st.Version, st.Weights = SettleForeign, v, want.First
		return model.FunctionSnapshot{}, st, nil
	}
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
		if v, ok := foreignKey(st.Weights, want.Accept); ok {
			st.Outcome, st.Version = SettleForeign, v
			return model.FunctionSnapshot{}, st, nil
		}
		if !onlyWeight(st.Weights, want.Want) {
			continue
		}
		fs, err := observeFunction(ctx, r, aliasName, t.Name)
		if err != nil {
			return model.FunctionSnapshot{}, st, err
		}
		st.Weights = fs.AliasRouting
		if v, ok := foreignKey(fs.AliasRouting, want.Accept); ok {
			st.Outcome, st.Version = SettleForeign, v
			return model.FunctionSnapshot{}, st, nil
		}
		if onlyWeight(fs.AliasRouting, want.Want) {
			st.Outcome = SettleMatched
			return fs, st, nil
		}
	}
	st.Outcome = SettleDiffers
	return model.FunctionSnapshot{}, st, nil
}

// AllAccepted reports whether every version of a routing is in accept.
func AllAccepted(w map[string]float64, accept []string) bool {
	_, foreign := foreignKey(w, accept)
	return !foreign
}

// foreignKey returns the lowest version of a routing that accept does not list, if there is one.
func foreignKey(w map[string]float64, accept []string) (string, bool) {
	for _, k := range sortedVersions(w) {
		if !slices.Contains(accept, k) {
			return k, true
		}
	}
	return "", false
}

// Describe is the one text of a refused alias, shared by every check that refuses it: the function,
// the alias, what was expected, what the last read saw and when, and what the first observation saw.
func (st AliasSettle) Describe(function, alias, want string, first map[string]float64) string {
	if st.Reads == 0 {
		return fmt.Sprintf("function %q, alias %q, expected version %s, not re-read: the first observation already shows a version outside the accepted ones, weights %s",
			function, alias, want, weights(first))
	}
	return fmt.Sprintf("function %q, alias %q, expected version %s, read version %s, weights %s, RevisionId %s, read at %s, re-reads %d (%s); first observation: weights %s",
		function, alias, want, st.Version, weights(st.Weights), st.RevisionID, st.ReadAt.UTC().Format(time.RFC3339), st.Reads, st.Outcome, weights(first))
}

// onlyWeight: the routing is exactly {v: 1}.
func onlyWeight(w map[string]float64, v string) bool {
	x, ok := w[v]
	return len(w) == 1 && ok && x == 1
}

func weights(w map[string]float64) string {
	if len(w) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(w))
	for _, k := range sortedVersions(w) {
		parts = append(parts, fmt.Sprintf("%s=%g", k, w[k]))
	}
	return strings.Join(parts, ",")
}

func sortedVersions(w map[string]float64) []string {
	keys := make([]string, 0, len(w))
	for k := range w {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
