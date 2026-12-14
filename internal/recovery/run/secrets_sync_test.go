package run

// The `secrets` block in the recoverable deploy: SYNC_SECRETS is a recorded step after ENSURE_IAM and before the first
// function step, the keys that left the file are deleted once the rollout completed, and the ledger, the OP, the log and
// the report carry key NAMES and secret versions, never a value.

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

const (
	chiSecretName = "dev/svc/secrets"
	// sentinelValue is the value of the key under test: it must show up in the secret and nowhere else.
	sentinelValue = "S3NTINEL-do-not-leak-7f3a"
)

// secretsWorld is a Secrets Manager secret with versions and the failures of a real one.
type secretsWorld struct {
	mu      sync.Mutex
	values  map[string]any
	exists  bool
	version int
	creates int
	puts    int
	gets    int
	// killBeforePut and killAfterPut kill the process at the nth Put (1-based): before it lands or right after.
	killBeforePut, killAfterPut int
	// refusePutFrom refuses the nth Put and every later one.
	refusePutFrom int
	// putErr, when set, is what a refused Put says (a real error text can quote what was sent).
	putErr string
}

func newSecretsWorld(existing map[string]any) *secretsWorld {
	w := &secretsWorld{}
	if existing != nil {
		w.values, w.exists, w.version = maps.Clone(existing), true, 1
	}
	return w
}

func (w *secretsWorld) current() string { return fmt.Sprintf("v%d", w.version) }

func (w *secretsWorld) Get(context.Context, string) (secrets.Secret, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.gets++
	if !w.exists {
		return secrets.Secret{}, secrets.ErrNotFound
	}
	return secrets.Secret{Values: maps.Clone(w.values), Version: w.current()}, nil
}

func (w *secretsWorld) Create(_ context.Context, _ string, values map[string]any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.exists {
		return secrets.ErrExists
	}
	w.creates++
	w.values, w.exists, w.version = maps.Clone(values), true, 1
	return nil
}

func (w *secretsWorld) Put(_ context.Context, _ string, values map[string]any) (string, error) {
	w.mu.Lock()
	n := w.puts + 1
	if w.refusePutFrom > 0 && n >= w.refusePutFrom {
		w.mu.Unlock()
		if w.putErr != "" {
			return "", &smithy.GenericAPIError{Code: "ValidationException", Message: w.putErr}
		}
		return "", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "User is not authorized to perform secretsmanager:PutSecretValue"}
	}
	if w.killBeforePut == n {
		w.mu.Unlock()
		panic(chiDied{op: "PutSecretValue"})
	}
	w.puts = n
	w.values, w.version = maps.Clone(values), w.version+1
	v, kill := w.current(), w.killAfterPut == n
	w.mu.Unlock()
	if kill {
		panic(chiDied{op: "PutSecretValue"})
	}
	return v, nil
}

func (w *secretsWorld) keys() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Sorted(maps.Keys(w.values))
}

func (w *secretsWorld) writes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.puts + w.creates
}

// chiSecrets gives the service a secrets block: the secret holds existing (nil: it does not exist) and the file has file.
func chiSecrets(existing map[string]any, file map[string]string) chiOption {
	return func(s *chiSvc) {
		s.sw, s.file = newSecretsWorld(existing), file
		s.refreshSecrets()
	}
}

// refreshSecrets is the preflight: the file against the secret as it is now (a resume runs it again).
func (s *chiSvc) refreshSecrets() {
	ch, err := secrets.Check(context.Background(), s.sw, chiSecretName, s.file)
	if err != nil {
		panic(err)
	}
	s.secrets = &SecretsDesired{Name: chiSecretName, File: "secrets.ejson", Values: secretsync.Values(s.file), Changes: ch}
}

func secretValues(kv map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range kv {
		out[k] = v
	}
	return out
}

// requireNoValue fails when any value of the file appears in anything the run persisted or reported: every row of the
// ledger, the OP, the STATE and the report.
func (s *chiSvc) requireNoValue(t *testing.T, rep Report, opID string, extra ...string) {
	t.Helper()
	var dump strings.Builder
	for _, r := range s.e.steps(t, opID) {
		b, _ := json.Marshal(r)
		dump.Write(b)
	}
	for _, v := range []any{s.e.op(t, opID), s.e.state(t), rep} {
		b, _ := json.Marshal(v)
		dump.Write(b)
		fmt.Fprintf(&dump, "%+v", v)
	}
	for _, e := range extra {
		dump.WriteString(e)
	}
	for _, v := range s.file {
		if strings.Contains(dump.String(), v) {
			t.Fatalf("the value %q reached the ledger, the OP, the STATE, the report or the log", v)
		}
	}
}

func (s *chiSvc) deployWithLog(t *testing.T) (Report, error, string) {
	t.Helper()
	d := s.deps()
	var log strings.Builder
	d.Progress = func(l string) { log.WriteString(l + "\n") }
	rep, err := Deploy(t.Context(), d, s.input("x1"))
	return rep, err, log.String()
}

func kindIndex(rows []model.Step, kind model.StepKind) int {
	for i, r := range rows {
		if r.Kind == kind {
			return i
		}
	}
	return -1
}

// The sync is a step of the plan: after ENSURE_IAM (the role the functions run with exists) and before the first function
// step (a function that deploys reads the keys), confirmed, with names and versions only.
func TestSecretsSync_IsAStepAfterIAMAndBeforeTheFirstFunctionStep(t *testing.T) {
	file := map[string]string{"API_KEY": sentinelValue, "DB_URL": "postgres://u:p4ss@h/db"}
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old"}), file))

	rep, err, log := s.deployWithLog(t)

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	rows := s.e.steps(t, rep.OperationID)
	iam, sync, first := kindIndex(rows, model.StepEnsureIAM), kindIndex(rows, model.StepSyncSecrets), kindIndex(rows, model.StepCreateFunction)
	if first < 0 {
		first = kindIndex(rows, model.StepUpdateCode)
	}
	if iam < 0 || sync < 0 || !(iam < sync && sync < first) {
		t.Fatalf("order = %v, want ENSURE_IAM < SYNC_SECRETS < the first function step", stepKinds(rows))
	}
	if rows[sync].Status != model.StepConfirmed {
		t.Fatalf("SYNC_SECRETS is %s", rows[sync].Status)
	}
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "DB_URL"}) {
		t.Fatalf("secret keys = %v", got)
	}
	res, ok := secretsync.ParseResult(rows[sync].Result)
	if !ok || !slices.Equal(res.Added, []string{"DB_URL"}) || !slices.Equal(res.Modified, []string{"API_KEY"}) || res.PreviousVersion != "v1" || res.Version != "v2" {
		t.Fatalf("step result = %q", rows[sync].Result)
	}
	if op := s.e.op(t, rep.OperationID); op.SecretsSyncName != chiSecretName {
		t.Fatalf("OP secretsSyncName = %q", op.SecretsSyncName)
	}
	s.requireNoValue(t, rep, rep.OperationID, log)
}

// A secret that does not exist is created by the step.
func TestSecretsSync_CreatesTheSecret(t *testing.T) {
	s := newChiSvc(t, chiSecrets(nil, map[string]string{"API_KEY": sentinelValue}))

	rep, err, log := s.deployWithLog(t)

	if err != nil || rep.Result != "SUCCEEDED" || s.sw.creates != 1 || !slices.Equal(s.sw.keys(), []string{"API_KEY"}) {
		t.Fatalf("deploy: %v (%+v) creates=%d keys=%v", err, rep, s.sw.creates, s.sw.keys())
	}
	s.requireNoValue(t, rep, rep.OperationID, log)
}

// Nothing to add or modify: no step and no write. The file may still have fewer keys than the secret (that is the close).
func TestSecretsSync_NothingToSyncHasNoStepAndNoWrite(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": sentinelValue}), map[string]string{"API_KEY": sentinelValue}))

	rep, err, _ := s.deployWithLog(t)

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if kindIndex(s.e.steps(t, rep.OperationID), model.StepSyncSecrets) >= 0 || s.sw.writes() != 0 {
		t.Fatalf("a no-change sync wrote %d times or left a step", s.sw.writes())
	}
	if op := s.e.op(t, rep.OperationID); op.SecretsSyncName != "" {
		t.Fatalf("OP secretsSyncName = %q with no step", op.SecretsSyncName)
	}
}

// The keys that left the file are deleted once the rollout completed, and the OP says which (names), from which secret and
// the versions around the deletion.
func TestSecretsPrune_DeletesTheKeysAfterTheRolloutAndRecordsTheirNames(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}), map[string]string{"API_KEY": sentinelValue}))

	rep, err, log := s.deployWithLog(t)

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY"}) {
		t.Fatalf("keys after the deploy = %v, OLD_KEY must be gone", got)
	}
	op := s.e.op(t, rep.OperationID)
	if got := secretsync.DecodeKeys(op.SecretsDeletedKeys); !slices.Equal(got, []string{"OLD_KEY"}) || op.SecretsDeletedFrom != chiSecretName || op.SecretsPrunePreviousVersion != "v2" || op.SecretsPruneVersion != "v3" {
		t.Fatalf("OP = keys %q from %q versions %q -> %q", op.SecretsDeletedKeys, op.SecretsDeletedFrom, op.SecretsPrunePreviousVersion, op.SecretsPruneVersion)
	}
	if !strings.Contains(log, "OLD_KEY") {
		t.Fatalf("the log does not name the deleted key:\n%s", log)
	}
	if s.e.aliasVersion(t, "a") != "2" {
		t.Fatal("the alias did not move")
	}
	s.requireNoValue(t, rep, rep.OperationID, log)
}

// A deploy that does not complete deletes nothing: the previous release may still read the key.
func TestSecretsPrune_NeverRunsWhenTheDeployDoesNotComplete(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}), map[string]string{"API_KEY": sentinelValue}))
	s.e.lam.SetInvokeHandler(s.e.names["a"], "2", failingInvoke)

	rep, _, _ := s.deployWithLog(t)

	if rep.Result == "SUCCEEDED" {
		t.Fatalf("the deploy was meant to fail: %+v", rep)
	}
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "OLD_KEY"}) {
		t.Fatalf("keys = %v, OLD_KEY must stay until a deploy completes", got)
	}
	if op := s.e.op(t, rep.OperationID); op.SecretsDeletedKeys != "" {
		t.Fatalf("OP records deleted keys %q", op.SecretsDeletedKeys)
	}
}

// A failed deletion is a warning: the deploy has already moved the traffic, the next deploy deletes the keys.
func TestSecretsPrune_AFailedDeletionIsAWarningAndNotAFailure(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": sentinelValue, "OLD_KEY": "gone"}), map[string]string{"API_KEY": sentinelValue}))
	s.sw.refusePutFrom = 1 // nothing to add or modify: the first write would be the deletion

	rep, err, _ := s.deployWithLog(t)

	if err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	if !slices.ContainsFunc(rep.Warnings, func(w string) bool {
		return strings.Contains(w, "were not deleted") && strings.Contains(w, chiSecretName)
	}) {
		t.Fatalf("warnings = %q", rep.Warnings)
	}
	if op := s.e.op(t, rep.OperationID); op.SecretsDeletedKeys != "" {
		t.Fatalf("OP records deleted keys %q for a deletion that failed", op.SecretsDeletedKeys)
	}
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "OLD_KEY"}) {
		t.Fatalf("keys = %v", got)
	}
}

// failingInvoke is a version whose healthcheck always fails.
func failingInvoke(string, []byte) (fakes.InvokeResult, error) {
	return fakes.InvokeResult{FunctionError: "Unhandled", Payload: []byte(`{"errorMessage":"boom"}`)}, nil
}

// dies runs the deploy until the process dies and leaves the operation for resume or rollback.
func (s *chiSvc) dies(t *testing.T) string {
	t.Helper()
	sess, _, died := s.runUntilDeath(t, "x1")
	if !died {
		t.Fatal("the process did not die")
	}
	s.e.die(sess)
	return s.e.state(t).ActiveOperationID
}

func (s *chiSvc) requireResumed(t *testing.T, opID string) []model.Step {
	t.Helper()
	rep, err := Resume(t.Context(), s.deps(), s.resumeInput(t))
	if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
		t.Fatalf("Resume: %v (%+v)", err, rep)
	}
	if v := s.e.aliasVersion(t, "a"); v != "2" {
		t.Fatalf("alias on %q after the resume", v)
	}
	s.requireNoValue(t, rep, opID)
	return s.e.steps(t, opID)
}

// The process dies after the write landed and before the step is confirmed. The resume (which reads the file again and
// finds nothing to change) must still plan the step, because the OP says the deploy syncs, and confirm it from the secret
// without writing again.
func TestSecretsSync_ResumeAfterTheWriteLandedConfirmsWithoutWritingAgain(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old"}), map[string]string{"API_KEY": sentinelValue}))
	s.sw.killAfterPut = 1
	opID := s.dies(t)
	if op := s.e.op(t, opID); op.SecretsSyncName != chiSecretName {
		t.Fatalf("the OP lost the flag the resume needs: %q", op.SecretsSyncName)
	}
	s.refreshSecrets()
	if s.secrets.Changes.Created || len(s.secrets.Changes.Modified) != 0 {
		t.Fatalf("setup: the write did not land: %+v", s.secrets.Changes)
	}

	rows := s.requireResumed(t, opID)

	i := kindIndex(rows, model.StepSyncSecrets)
	if i < 0 || rows[i].Status != model.StepConfirmed || s.sw.puts != 1 {
		t.Fatalf("SYNC_SECRETS = %v, puts = %d", rows[i].Status, s.sw.puts)
	}
}

// The process dies before the write: the resume closes the pending step as not applied and writes.
func TestSecretsSync_ResumeAfterACutBeforeTheWriteWritesOnce(t *testing.T) {
	// No trigger sync: a plan that removes triggers cannot go on behind a FAILED step (LedgerNotCleanError), whichever step it is.
	s := newChiSvc(t, func(s *chiSvc) { s.events = nil }, chiSecrets(secretValues(map[string]string{"API_KEY": "old"}), map[string]string{"API_KEY": sentinelValue, "NEW_KEY": "N3W-VALUE-91c2"}))
	s.sw.killBeforePut = 1
	opID := s.dies(t)
	if s.sw.puts != 0 {
		t.Fatalf("setup: %d writes before the cut", s.sw.puts)
	}
	s.sw.killBeforePut = 0
	s.refreshSecrets()

	rows := s.requireResumed(t, opID)

	var statuses []model.StepStatus
	for _, r := range rows {
		if r.Kind == model.StepSyncSecrets {
			statuses = append(statuses, r.Status)
		}
	}
	if !slices.Equal(statuses, []model.StepStatus{model.StepFailed, model.StepConfirmed}) || s.sw.puts != 1 || !slices.Equal(s.sw.keys(), []string{"API_KEY", "NEW_KEY"}) {
		t.Fatalf("SYNC_SECRETS rows = %v, puts = %d, keys = %v", statuses, s.sw.puts, s.sw.keys())
	}
}

// Rollback does not change the secret: it warns what stays and gives the command that restores the previous version.
func TestSecretsSync_RollbackLeavesTheSecretAndSaysHowToRestoreIt(t *testing.T) {
	c, _ := chiAtValidation(t, "die", chiSecrets(secretValues(map[string]string{"API_KEY": "old"}), map[string]string{"API_KEY": sentinelValue}))
	writes, keys := c.sw.writes(), c.sw.keys()

	res, err := c.rollback(t)

	if err != nil || res.Status != model.OpRolledBack {
		t.Fatalf("rollback: %v (%+v)", err, res)
	}
	requireWarning(t, res, "secret "+chiSecretName+" was updated by the deploy")
	requireWarning(t, res, "aws secretsmanager update-secret-version-stage --secret-id "+chiSecretName+" --version-stage AWSCURRENT --move-to-version-id v1 --remove-from-version-id v2")
	if c.sw.writes() != writes || !slices.Equal(c.sw.keys(), keys) {
		t.Fatalf("rollback wrote to the secret: writes %d -> %d", writes, c.sw.writes())
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, sentinelValue) {
			t.Fatalf("a warning carries a value: %q", w)
		}
	}
}

// A SYNC_SECRETS left pending by a dead process is closed FAILED without reading the secret (rollback has no client for it)
// and the warning says the secret keeps whatever the call wrote.
func TestSecretsSync_RollbackClosesAPendingSyncWithoutReadingTheSecret(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old"}), map[string]string{"API_KEY": sentinelValue}))
	s.sw.killBeforePut = 1
	opID := s.dies(t)
	gets := s.sw.gets

	res, err := s.rollback(t)

	if err != nil || res.Status != model.OpRolledBack {
		t.Fatalf("rollback: %v (%+v)", err, res)
	}
	i := kindIndex(s.e.steps(t, opID), model.StepSyncSecrets)
	row := s.e.steps(t, opID)[i]
	if row.Status != model.StepFailed || row.Result != "superseded by rollback; effect not verified" {
		t.Fatalf("SYNC_SECRETS = %s %q", row.Status, row.Result)
	}
	requireWarning(t, res, "the secret keeps whatever the sync wrote")
	if s.sw.gets != gets || s.sw.writes() != 0 {
		t.Fatalf("rollback touched the secret: gets %d -> %d, writes %d", gets, s.sw.gets, s.sw.writes())
	}
}

// Revert of a deploy that synced the secret and deleted keys from it: it does not touch the secret, and warns what the
// generations after the target did to it, with the commands that put the previous versions back.
func TestSecrets_RevertWarnsWhatTheDeploysDidToTheSecret(t *testing.T) {
	s := newSeq(t, 2)
	sw := newSecretsWorld(secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}))
	file := map[string]string{"API_KEY": sentinelValue, "NEW_KEY": "N3W-VALUE-91c2"}
	ch, err := secrets.Check(t.Context(), sw, chiSecretName, file)
	if err != nil {
		t.Fatal(err)
	}
	st := s.e.cbvState(t)
	h := s.e.uploadPkg(i64(st.generation), pkgFn{key: "a", code: "code-a-B"}, pkgFn{key: "b", code: "code-b-B"})
	in := withRequest(s.e.execInput(h, "x-B"), "req-B")
	in.KeepVersions = s.keep
	in.ReleaseSHA = strings.Repeat("b", 40)
	in.Secrets = &SecretsDesired{Name: chiSecretName, File: "secrets.ejson", Values: secretsync.Values(file), Changes: ch}
	d := s.e.cbvDeps(cbvTraffic(0))
	d.Clients.Aliases = seqAliases{s.e.lam}
	d.Clients.Secrets = sw
	if rep, err := Deploy(t.Context(), d, in); err != nil || rep.Result != "SUCCEEDED" {
		t.Fatalf("deploy: %v (%+v)", err, rep)
	}
	writes := sw.writes()

	res, err := s.revert(0)

	if err != nil || res.Status != model.OpSucceeded {
		t.Fatalf("revert: %v (%+v)", err, res)
	}
	requireRevertWarning(t, res, "secret "+chiSecretName+" was updated by the deploy")
	requireRevertWarning(t, res, "--move-to-version-id v1 --remove-from-version-id v2")
	requireRevertWarning(t, res, "deleted key(s) OLD_KEY from secret "+chiSecretName)
	requireRevertWarning(t, res, "--move-to-version-id v2 --remove-from-version-id v3")
	if sw.writes() != writes {
		t.Fatal("revert wrote to the secret")
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, sentinelValue) {
			t.Fatalf("a warning carries a value: %q", w)
		}
	}
}

func requireRevertWarning(t *testing.T, res recoverpkg.RevertResult, want string) {
	t.Helper()
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, want) }) {
		t.Fatalf("warnings = %q, want one with %q", res.Warnings, want)
	}
}

// No span, event or error message of the deploy carries a value, whether the sync worked or the store failed with an error
// that quotes what it was sent.
func TestSecretsSync_NoValueReachesTheSpans(t *testing.T) {
	for name, quoting := range map[string]bool{"sync works": false, "store error quotes the value": true} {
		t.Run(name, func(t *testing.T) {
			s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}), map[string]string{"API_KEY": sentinelValue}))
			if quoting {
				s.sw.refusePutFrom, s.sw.putErr = 1, "ValidationException: SecretString "+sentinelValue+" is not valid"
			}
			rec, ctx := telemetrytest.NewRecorder(t)

			rep, err := Deploy(ctx, s.deps(), s.input("x1"))

			if (rep.Result == "SUCCEEDED") == quoting {
				t.Fatalf("deploy: %v (%+v)", err, rep)
			}
			telemetrytest.AssertNoValue(t, rec, sentinelValue)
			s.requireNoValue(t, rep, rep.OperationID, fmt.Sprint(err))
		})
	}
}

// A sync AWS refuses (no permission on the secret) fails the deploy before any function changes: the operation ends FAILED
// with no traffic moved, the step is FAILED and names the secret step as the one to blame, and the keys stay as they were.
func TestSecretsSync_ARefusedWriteFailsTheDeployBeforeAnyAliasMoves(t *testing.T) {
	s := newChiSvc(t, chiSecrets(secretValues(map[string]string{"API_KEY": "old", "OLD_KEY": "gone"}), map[string]string{"API_KEY": sentinelValue}))
	s.sw.refusePutFrom = 1

	rep, _, _ := s.deployWithLog(t)

	if rep.Result != "FAILED" || rep.ExitCode != ExitFailed {
		t.Fatalf("report = %+v, want FAILED", rep)
	}
	rows := s.e.steps(t, rep.OperationID)
	i := kindIndex(rows, model.StepSyncSecrets)
	if i < 0 || rows[i].Status != model.StepFailed || rep.FailedStep != int64(i+1) {
		t.Fatalf("SYNC_SECRETS %v, failed step %d, ledger %v", rows[i].Status, rep.FailedStep, stepKinds(rows))
	}
	if v := s.e.aliasVersion(t, "a"); v != "1" {
		t.Fatalf("alias on %q: a function moved behind a failed sync", v)
	}
	if got := s.sw.keys(); !slices.Equal(got, []string{"API_KEY", "OLD_KEY"}) {
		t.Fatalf("keys = %v", got)
	}
}
