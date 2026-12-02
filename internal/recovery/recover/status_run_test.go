package recover

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// runFactory hands out the in-memory DynamoDB; it counts calls so the
// disabled-mode tests can prove no client was built.
type runFactory struct {
	env   *statusEnv
	calls int
}

func (f *runFactory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	f.calls++
	return statusCombo{DynamoDB: f.env.ddb, statusScanFake: f.env.scan}, nil
}

func (f *runFactory) NewS3(context.Context) (awsapi.S3, error) {
	f.calls++
	return nil, nil
}

func runEnv(e *statusEnv, enabled bool, out *bytes.Buffer) (CommandEnv, *runFactory) {
	f := &runFactory{env: e}
	cfg := recovery.Config{}
	if enabled {
		cfg = recovery.Config{StateTable: statusTestTable, PackageBucket: "bucket"}
	}
	return CommandEnv{
		Config: cfg, Factory: f, Now: statusTestClock, NewID: func() string { return "id1" }, Out: out,
		Identity: func(context.Context) (string, string, error) { return "111111111111", "us-east-1", nil },
		Lease:    func(st *store.Store) CancelLease { return &statusTestLease{st: st} },
	}, f
}

func TestRunStatusDisabledModeDoesNothing(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	var out bytes.Buffer
	env, f := runEnv(e, false, &out)
	for _, o := range []StatusOptions{{Service: "orders", Stage: "prod"}, {Blocked: true}} {
		err := RunStatus(t.Context(), env, o)
		if !errors.Is(err, ErrRecoveryDisabled) || !strings.Contains(err.Error(), "not active") {
			t.Fatalf("err=%v", err)
		}
	}
	if f.calls != 0 || out.Len() != 0 || len(e.scan.calls) != 0 {
		t.Fatalf("calls=%d out=%q scans=%d", f.calls, out.String(), len(e.scan.calls))
	}
}

func TestRunCancelDisabledModeDoesNothing(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	var out bytes.Buffer
	env, f := runEnv(e, false, &out)
	for _, reason := range []string{"why", ""} {
		err := RunCancel(t.Context(), env, CancelOptions{Service: "orders", Stage: "prod", Reason: reason})
		if !errors.Is(err, ErrRecoveryDisabled) {
			t.Fatalf("reason %q: err=%v", reason, err)
		}
	}
	if f.calls != 0 || out.Len() != 0 {
		t.Fatalf("calls=%d out=%q", f.calls, out.String())
	}
}

func TestRunStatusServiceAndBlocked(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	putBlocked(e, "orders", "prod", model.BlockCheckFailed, 1)
	var out bytes.Buffer
	env, _ := runEnv(e, true, &out)

	if err := RunStatus(t.Context(), env, StatusOptions{Service: "orders", Stage: "prod"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Availability: BLOCKED") {
		t.Fatalf("out %q", out.String())
	}
	out.Reset()
	if err := RunStatus(t.Context(), env, StatusOptions{Blocked: true, JSON: true}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"schemaVersion": 1`) || !strings.Contains(out.String(), `"count": 1`) {
		t.Fatalf("out %q", out.String())
	}
	if err := RunStatus(t.Context(), env, StatusOptions{}); err == nil {
		t.Fatal("status without service must fail")
	}
}

func TestRunCancelEndToEndAndErrors(t *testing.T) {
	t.Parallel()
	e := newStatusEnv(t)
	pk := cancelSetup(e)
	var out bytes.Buffer
	env, _ := runEnv(e, true, &out)

	if err := RunCancel(t.Context(), env, CancelOptions{Service: "orders", Stage: "prod"}); !errors.Is(err, ErrCancelInput) {
		t.Fatalf("no reason: err=%v", err)
	}
	if err := RunCancel(t.Context(), env, CancelOptions{Service: "orders", Stage: "prod", Reason: "typo"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Cancelled operation op1 of orders/prod") || !strings.Contains(out.String(), "typo") {
		t.Fatalf("out %q", out.String())
	}
	if st, _ := e.st.GetState(t.Context(), pk); st.Availability != model.AvailabilityAvailable {
		t.Fatalf("state %+v", st)
	}
	env.Lease = nil
	if err := RunCancel(t.Context(), env, CancelOptions{Service: "orders", Stage: "prod", Reason: "x"}); err == nil {
		t.Fatal("cancel without a reservation must refuse")
	}
}
