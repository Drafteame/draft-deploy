package adopt

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/baseline"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const (
	table  = "recovery-test"
	bucket = "pkg-bucket"
	secret = "ENVVALUE-cmd-do-not-persist"
)

var pk = model.PartitionKey("123456789012", "us-east-1", "svc", "dev")

type harness struct {
	opID     string
	st       *store.Store
	s3       *fakes.S3
	newDeps  int
	observed int
}

// capStore records the id of the operation a reservation names.
type capStore struct {
	recoverpkg.AdoptStore
	h *harness
}

func (c *capStore) AcquireWrite(seen model.State, owner store.Owner, base int64, opID string) (store.Write, *store.Lease, error) {
	c.h.opID = opID
	return c.AdoptStore.AcquireWrite(seen, owner, base, opID)
}

func fn(version string) model.FunctionSnapshot {
	return model.FunctionSnapshot{
		Name: "svc-dev-api", Exists: true, RevisionID: "rf", AliasName: "live", AliasRevID: "ra", AliasRouting: map[string]float64{version: 1},
		Versions: []string{version}, State: "Active", LastUpdateStatus: "Successful", PublishedCodeSHA256: "c" + version,
		Published: model.PublishedConfig{Runtime: "go", MemoryMB: 128, Env: map[string]string{"S": secret}, EnvKeys: []string{"S"}, RevisionID: "rp" + version},
	}
}

// setup leaves svc/dev AVAILABLE at generation 3 (alias on v7); AWS holds v8. The
// command is wired to fakes: newDeps is counted, so a test can prove that a
// request refused early never built a client.
func setup(t *testing.T) *harness {
	t.Helper()
	oldDeps, oldExit, oldFlags := newDeps, exit, recovery.Flags
	t.Cleanup(func() { newDeps, exit, recovery.Flags = oldDeps, oldExit, oldFlags })
	now := time.UnixMilli(1_700_000_000_000)
	st, err := store.New(fault.NewDynamoDB(table), table, store.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	s3 := fakes.NewS3(func() time.Time { return now })
	s3.CreateBucket(bucket, false)
	bl := baseline.NewS3(s3, bucket)
	ref, err := bl.Put(t.Context(), "svc", "dev", 3, model.Snapshot{Functions: map[string]model.FunctionSnapshot{"api": fn("7")}})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Do(t.Context(), store.Create(model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityAvailable,
		Generation: 3, BaselineRef: ref.URI, BaselineSHA256: ref.SHA256})); err != nil {
		t.Fatal(err)
	}
	h := &harness{st: st, s3: s3}
	newDeps = func(context.Context, recovery.Config, options) (deps, error) {
		h.newDeps++
		return deps{PK: pk, AdoptRunDeps: recoverpkg.AdoptRunDeps{AdoptDeps: recoverpkg.AdoptDeps{
			Store: &capStore{AdoptStore: st, h: h}, Baseline: bl,
			Observe: func(context.Context, []observe.Target) (model.Snapshot, error) {
				h.observed++
				return model.Snapshot{Functions: map[string]model.FunctionSnapshot{"api": fn("8")}}, nil
			},
			Sleep: func(context.Context, time.Duration) error { return nil },
		}}}, nil
	}
	return h
}

func execute(t *testing.T, args ...string) (stdout string, code int, err error) {
	t.Helper()
	code = -1
	exit = func(c int) { code = c }
	cmd := newCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String() + errOut.String(), code, err
}

func enable(t *testing.T, actor string) {
	t.Helper()
	recovery.Flags = recovery.Config{StateTable: table, PackageBucket: bucket}
	t.Setenv("GITHUB_ACTOR", actor)
	// GitHub Actions also defines GITHUB_TRIGGERING_ACTOR, which is read first: pin it too so the
	// test does not depend on the environment it runs in.
	t.Setenv("GITHUB_TRIGGERING_ACTOR", actor)
	t.Setenv("GITHUB_RUN_ID", "4822")
	t.Setenv("GITHUB_RUN_ATTEMPT", "1")
	t.Setenv("GITHUB_REPOSITORY", "Drafteame/platform-test")
}

func args(extra ...string) []string {
	return append([]string{"--service-name", "svc", "--stage", "dev"}, extra...)
}

// Rule: without a reason the command is rejected before any client exists.
func TestAdoptWithoutReasonIsRejectedBeforeAnyClient(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	for _, a := range [][]string{args(), args("--reason", ""), args("--reason", "   ")} {
		if _, _, err := execute(t, a...); !errors.Is(err, recoverpkg.ErrAdoptInput) || !strings.Contains(err.Error(), "--reason") {
			t.Fatalf("args %v: err=%v", a, err)
		}
	}
	if h.newDeps != 0 || h.observed != 0 {
		t.Fatalf("a client was built (%d) or AWS observed (%d)", h.newDeps, h.observed)
	}
}

// Rule: the actor is who signs; without it (a laptop, no CI) it is rejected early.
func TestAdoptWithoutActorIsRejectedBeforeAnyClient(t *testing.T) {
	h := setup(t)
	enable(t, "")
	if _, _, err := execute(t, args("--reason", "x")...); !errors.Is(err, recoverpkg.ErrAdoptInput) || !strings.Contains(err.Error(), "GITHUB_ACTOR") {
		t.Fatalf("err=%v", err)
	}
	if h.newDeps != 0 {
		t.Fatal("a client was built")
	}
}

// Rule: without the recoverable mode there is nothing to adopt and nothing is built.
func TestAdoptNeedsTheRecoverableMode(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	recovery.Flags = recovery.Config{}
	t.Setenv(recovery.EnvStateTable, "")
	t.Setenv(recovery.EnvPackageBucket, "")
	if _, _, err := execute(t, args("--reason", "x")...); !errors.Is(err, recoverpkg.ErrRecoveryDisabled) {
		t.Fatalf("err=%v", err)
	}
	if h.newDeps != 0 {
		t.Fatal("a client was built")
	}
}

func TestAdoptNeedsTheProcessIdentity(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	t.Setenv("GITHUB_RUN_ID", "")
	if _, _, err := execute(t, args("--reason", "x")...); err == nil || !strings.Contains(err.Error(), "run-id") {
		t.Fatalf("err=%v", err)
	}
	if h.newDeps != 0 {
		t.Fatal("a client was built")
	}
}

// With a reason and the actor it adopts a free service: signed, generation+1,
// and the output says so without any value.
func TestAdoptCommandAdoptsAndSigns(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	out, code, err := execute(t, args("--reason", "alias moved by hand")...)
	if err != nil || code != -1 {
		t.Fatalf("err=%v code=%d out=%s", err, code, out)
	}
	if !strings.Contains(out, "generation 4") || strings.Contains(out, secret) {
		t.Fatalf("output %q", out)
	}
	st, err := h.st.GetState(t.Context(), pk)
	if err != nil || st.Generation != 4 || st.Availability != model.AvailabilityAvailable {
		t.Fatalf("STATE %+v err %v", st, err)
	}
	var adopted int
	for _, v := range h.s3.Versions(bucket, baseline.Key("svc", "dev", 4, st.BaselineSHA256)) {
		adopted++
		if strings.Contains(string(v.Body), secret) {
			t.Fatal("an env value reached S3")
		}
	}
	if adopted != 1 {
		t.Fatalf("%d baselines of generation 4", adopted)
	}
}

// A service that is held by another process: exit code 3 (retry later), nothing
// adopted.
func TestAdoptCommandBusyExitsThree(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	other, err := store.NewOwner(77, 1, "exec-x")
	if err != nil {
		t.Fatal(err)
	}
	l, err := h.st.Acquire(t.Context(), pk, other, 3, "op-live")
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Transact(t.Context(), store.Create(model.Op{Key: model.Key{PK: pk, SK: model.OpSK("op-live")}, Kind: model.OpKindDeploy,
		Status: model.OpRunning, Direction: model.DirectionForward, Revision: 1, BaseGeneration: 3})); err != nil {
		t.Fatal(err)
	}
	_, code, err := execute(t, args("--reason", "x")...)
	if code != ExitNotConfirmed {
		t.Fatalf("exit code %d, err %v", code, err)
	}
	if st, _ := h.st.GetState(t.Context(), pk); st.Generation != 3 {
		t.Fatalf("STATE %+v", st)
	}
}

func TestAdoptIsRegisteredWithItsFlags(t *testing.T) {
	cmd := GetCmd()
	if cmd.RunE == nil || cmd.Name() != "adopt" {
		t.Fatal("adopt is not a real command")
	}
	for _, f := range []string{"service-name", "stage", "reason", "operation", "alias", "repo", "run-id", "run-attempt", "account", "region", "profile"} {
		if cmd.Flags().Lookup(f) == nil {
			t.Fatalf("missing --%s", f)
		}
	}
}

// The actor is who triggered the run, then who started the workflow; one that is not a
// GitHub login is rejected before any client.
func TestAdoptCommandActor(t *testing.T) {
	h := setup(t)
	enable(t, "starter")
	t.Setenv("GITHUB_TRIGGERING_ACTOR", "bad actor!")
	if _, _, err := execute(t, args("--reason", "x")...); !errors.Is(err, recoverpkg.ErrAdoptInput) || h.newDeps != 0 {
		t.Fatalf("err=%v newDeps=%d", err, h.newDeps)
	}
	t.Setenv("GITHUB_TRIGGERING_ACTOR", "rerunner")
	if _, _, err := execute(t, args("--reason", "x")...); err != nil {
		t.Fatal(err)
	}
	ops, err := h.st.ListSteps(t.Context(), pk, lastOp(t, h))
	if err != nil || len(ops) != 1 || ops[0].Actor != "rerunner" {
		t.Fatalf("steps %+v err %v", ops, err)
	}
}

// lastOp finds the ADOPT operation the command opened through STATE's history: the
// service is free again, so it is the one the single step belongs to.
func lastOp(t *testing.T, h *harness) string {
	t.Helper()
	return h.opID
}

// Rule: a hostile reason (line break, bidi override, zero-width character) is
// rejected by the command before any client exists.
func TestAdoptRejectsHostileReason(t *testing.T) {
	h := setup(t)
	enable(t, "octocat")
	for _, r := range []string{"x\nINJECT", "a‮b", "a​b", "a\tb"} {
		if _, _, err := execute(t, args("--reason", r)...); !errors.Is(err, recoverpkg.ErrAdoptInput) {
			t.Errorf("%q: got %v", r, err)
		}
	}
	if h.newDeps != 0 || h.observed != 0 {
		t.Fatalf("a client was built (%d) or AWS observed (%d)", h.newDeps, h.observed)
	}
}
