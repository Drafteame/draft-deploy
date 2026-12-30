package observe_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// staleAlias answers the first staleN GetAlias calls with the alias as it was before the move.
type staleAlias struct {
	awsapi.LambdaReader
	stale  *lambda.GetAliasOutput
	staleN int
	calls  int
}

func (s *staleAlias) GetAlias(ctx context.Context, in *lambda.GetAliasInput, opts ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	s.calls++
	if s.calls <= s.staleN {
		return s.stale, nil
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
	reader := &staleAlias{LambdaReader: l, staleN: 2, stale: &lambda.GetAliasOutput{FunctionVersion: aws.String(v1), Name: aws.String(aliasLive)}}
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
