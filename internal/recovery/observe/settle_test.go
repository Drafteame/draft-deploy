package observe_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// scriptedAlias answers the GetAlias calls listed in stale (by call number, from 1) with the alias as
// it was before the move; every other call reads AWS.
type scriptedAlias struct {
	awsapi.LambdaReader
	stale map[int]*lambda.GetAliasOutput
	calls int
}

func (s *scriptedAlias) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	s.calls++
	if out, ok := s.stale[s.calls]; ok {
		return out, nil
	}
	return s.LambdaReader.GetAlias(ctx, in, opts...)
}

// settleSetup: fn with v1 published, then v2 published and the alias moved to v2 (the deploy's move).
func settleSetup(t *testing.T) (*fakes.Lambda, string, string) {
	t.Helper()
	l := newFake()
	create(t, l, "fn")
	v1 := publish(t, l, "fn")
	v2 := publishNew(t, l, "fn", 256)
	makeAlias(t, l, "fn", v1, nil)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive), FunctionVersion: aws.String(v2)}); err != nil {
		t.Fatal(err)
	}
	return l, v1, v2
}

func recordSleep(calls *[]time.Duration) func(context.Context, time.Duration) error {
	return func(_ context.Context, d time.Duration) error {
		*calls = append(*calls, d)
		return nil
	}
}

func TestSettleAliasStaleReadIsCorrectedAndFunctionIsObservedAgain(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	old := &lambda.GetAliasOutput{FunctionVersion: aws.String(v1), Name: aws.String(aliasLive)}
	reader := &scriptedAlias{LambdaReader: l, stale: map[int]*lambda.GetAliasOutput{1: old, 2: old}}
	var sleeps []time.Duration
	fs, st, err := observe.SettleAlias(t.Context(), reader, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}}, recordSleep(&sleeps), time.Now, 5, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleMatched || st.Reads != 3 {
		t.Fatalf("outcome %q after %d reads, want matched after 3", st.Outcome, st.Reads)
	}
	if len(sleeps) != 3 || sleeps[0] != 3*time.Second {
		t.Errorf("sleeps %v, want three waits of 3s", sleeps)
	}
	if fs.AliasRouting[v2] != 1 || len(fs.AliasRouting) != 1 {
		t.Errorf("observed routing %v, want only %s", fs.AliasRouting, v2)
	}
	if fs.RevisionID == "" || fs.Published.RevisionID == "" {
		t.Errorf("function observed again without RevisionIds: revision %q, published %q", fs.RevisionID, fs.Published.RevisionID)
	}
}

func TestSettleAliasPersistentDifferenceStopsAfterMaxReads(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive), FunctionVersion: aws.String(v1)}); err != nil {
		t.Fatal(err)
	}
	var sleeps []time.Duration
	_, st, err := observe.SettleAlias(t.Context(), l, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}}, recordSleep(&sleeps), time.Now, 5, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleDiffers || st.Reads != 5 || len(sleeps) != 5 {
		t.Errorf("outcome %q, reads %d, waits %d; want differs after 5 reads and 5 waits", st.Outcome, st.Reads, len(sleeps))
	}
	if st.Version != v1 {
		t.Errorf("last read version %s, want %s", st.Version, v1)
	}
}

func TestSettleAliasForeignVersionIsNotRetried(t *testing.T) {
	t.Parallel()
	l, _, v2 := settleSetup(t)
	v3 := publishNew(t, l, "fn", 512)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive), FunctionVersion: aws.String(v3)}); err != nil {
		t.Fatal(err)
	}
	var sleeps []time.Duration
	_, st, err := observe.SettleAlias(t.Context(), l, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2}}, recordSleep(&sleeps), time.Now, 5, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleForeign || st.Reads != 1 || len(sleeps) != 1 {
		t.Errorf("outcome %q, reads %d; want foreign after one read", st.Outcome, st.Reads)
	}
}

func TestSettleAliasCancelledContextStopsWithoutReading(t *testing.T) {
	t.Parallel()
	l, _, v2 := settleSetup(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sleep := func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	_, st, err := observe.SettleAlias(ctx, l, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2}}, sleep, time.Now, 5, 3*time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
	if st.Reads != 0 {
		t.Errorf("reads %d after cancel, want 0", st.Reads)
	}
}

func TestSettleAliasStaleObservationIsNotMatched(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	old := &lambda.GetAliasOutput{FunctionVersion: aws.String(v1), Name: aws.String(aliasLive)}
	// Read 1 (the re-read) is current; the full observation that follows it reads the alias before
	// the move. That observation must not count as matched: the next re-read settles it.
	reader := &scriptedAlias{LambdaReader: l, stale: map[int]*lambda.GetAliasOutput{2: old}}
	var sleeps []time.Duration
	fs, st, err := observe.SettleAlias(t.Context(), reader, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}}, recordSleep(&sleeps), time.Now, 5, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleMatched || st.Reads != 2 {
		t.Fatalf("outcome %q after %d reads, want matched after 2", st.Outcome, st.Reads)
	}
	if fs.AliasRouting[v2] != 1 || len(fs.AliasRouting) != 1 {
		t.Errorf("snapshot routing %v, want only %s", fs.AliasRouting, v2)
	}
}

func TestSettleAliasForeignFirstObservationIsNotReread(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	var sleeps []time.Duration
	_, st, err := observe.SettleAlias(t.Context(), l, aliasLive, observe.Target{Key: "h", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}, First: map[string]float64{"99": 1}}, recordSleep(&sleeps), time.Now, 5, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleForeign || st.Reads != 0 || len(sleeps) != 0 {
		t.Errorf("outcome %q, reads %d, waits %d; want foreign with no read", st.Outcome, st.Reads, len(sleeps))
	}
}

// A first observation that already shows a foreign version says that nothing was re-read, and does not
// print the zero ReadAt or an empty RevisionId of a read that never happened.
func TestSettleAliasDescribeWithoutReadsSaysNotReread(t *testing.T) {
	t.Parallel()
	msg := observe.AliasSettle{Outcome: observe.SettleForeign}.Describe("fn", "live", "2", map[string]float64{"99": 1})
	if !strings.Contains(msg, "not re-read") || !strings.Contains(msg, "99=1") {
		t.Fatalf("message = %q", msg)
	}
	for _, bad := range []string{"0001-01-01", "RevisionId", "read version"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("message = %q, contains %q of a read that did not happen", msg, bad)
		}
	}
}

// settleProvisioned is settleSetup for an alias that has provisioned concurrency: the move re-provisions
// it, and the fake shows the routing between the two versions in its next weighted GetAlias reads.
func settleProvisioned(t *testing.T, one, zero int) (*fakes.Lambda, string, string) {
	t.Helper()
	l := newFake()
	create(t, l, "fn")
	v1 := publish(t, l, "fn")
	v2 := publishNew(t, l, "fn", 256)
	makeAlias(t, l, "fn", v1, nil)
	if _, err := l.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{
		FunctionName: aws.String("fn"), Qualifier: aws.String(aliasLive), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	l.SetWeightedAfterMove(one, zero)
	if _, err := l.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{FunctionName: aws.String("fn"), Name: aws.String(aliasLive), FunctionVersion: aws.String(v2)}); err != nil {
		t.Fatal(err)
	}
	return l, v1, v2
}

// The routing between the old and the new version of a provisioned alias is waited for with the
// provisioned bounds, and the settled alias is observed again in full.
func TestSettleAliasWaitsForTheRoutingOfAProvisionedMove(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleProvisioned(t, 4, 4)
	reads, wait := observe.SettleBounds(true)
	var sleeps []time.Duration
	fs, st, err := observe.SettleAlias(t.Context(), l, aliasLive, observe.Target{Key: "fn", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}, First: map[string]float64{v1: 0.5, v2: 0.5}},
		recordSleep(&sleeps), time.Now, reads, wait)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleMatched || st.Reads != 9 || len(sleeps) != 9 {
		t.Fatalf("outcome %s after %d reads (%d sleeps), want matched after 9", st.Outcome, st.Reads, len(sleeps))
	}
	if fs.AliasRouting[v2] != 1 || len(fs.AliasRouting) != 1 {
		t.Fatalf("routing = %v, want only %s", fs.AliasRouting, v2)
	}
}

// The short bounds of a function without provisioned concurrency give up before the routing of a
// provisioned move settles.
func TestSettleAliasShortBoundsGiveUpBeforeTheRoutingOfAProvisionedMoveSettles(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleProvisioned(t, 4, 4)
	reads, wait := observe.SettleBounds(false)
	var sleeps []time.Duration
	_, st, err := observe.SettleAlias(t.Context(), l, aliasLive, observe.Target{Key: "fn", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}, First: map[string]float64{v1: 0.5, v2: 0.5}},
		recordSleep(&sleeps), time.Now, reads, wait)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleDiffers || st.Reads != 5 {
		t.Fatalf("outcome %s after %d reads, want differs after 5", st.Outcome, st.Reads)
	}
}

// A version outside Accept that shows up in the weights, not only as the FunctionVersion, is refused
// at the read that shows it.
func TestSettleAliasForeignVersionInTheWeightsIsRefusedAtOnce(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	foreign := &lambda.GetAliasOutput{FunctionVersion: aws.String(v2), Name: aws.String(aliasLive),
		RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"99": 0.5}}}
	reader := &scriptedAlias{LambdaReader: l, stale: map[int]*lambda.GetAliasOutput{1: foreign}}
	var sleeps []time.Duration
	_, st, err := observe.SettleAlias(t.Context(), reader, aliasLive, observe.Target{Key: "fn", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}, First: map[string]float64{v1: 1}},
		recordSleep(&sleeps), time.Now, 5, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleForeign || st.Reads != 1 || st.Version != "99" {
		t.Fatalf("outcome %s after %d reads, version %s; want foreign-version after 1 read on 99", st.Outcome, st.Reads, st.Version)
	}
}

// The reads AWS showed for a provisioned move (E27): the new version with the old one at weight 1.0,
// then at 0.0 while the provisioned concurrency is IN_PROGRESS and then READY, then the single new
// version. The settle matches on the fourth read, after the observation of the function.
func TestSettleAliasFollowsTheMeasuredSequenceOfAProvisionedMove(t *testing.T) {
	t.Parallel()
	l, v1, v2 := settleSetup(t)
	routed := func(old float64) *lambda.GetAliasOutput {
		return &lambda.GetAliasOutput{FunctionVersion: aws.String(v2), Name: aws.String(aliasLive),
			RoutingConfig: &lambdatypes.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{v1: old}}}
	}
	reader := &scriptedAlias{LambdaReader: l, stale: map[int]*lambda.GetAliasOutput{1: routed(1), 2: routed(0), 3: routed(0)}}
	var sleeps []time.Duration
	fs, st, err := observe.SettleAlias(t.Context(), reader, aliasLive, observe.Target{Key: "fn", Name: "fn"},
		observe.AliasWant{Want: v2, Accept: []string{v2, v1}, First: map[string]float64{v1: 1}},
		recordSleep(&sleeps), time.Now, 9, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if st.Outcome != observe.SettleMatched || st.Reads != 4 {
		t.Fatalf("outcome %s after %d reads, want matched after 4", st.Outcome, st.Reads)
	}
	if len(fs.AliasRouting) != 1 || fs.AliasRouting[v2] != 1 {
		t.Fatalf("routing = %v, want only %s", fs.AliasRouting, v2)
	}
}
