package run

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// CH-01.1: the runner dies in the middle of a step (kill, OOM, machine gone). The
// step is left INTENT, the reservation expires by itself in 5 minutes and the
// service stays busy. Traffic does not change. The re-run of the failed job
// (same run, attempt 2) takes the turn once GitHub says attempt 1 ended, asks AWS
// what was applied and finishes the same operation.
func TestChaos_CH01_1_runner_dies_in_the_middle_of_a_step(t *testing.T) {
	want := cghControl(t)

	// The kill happens in the middle of the first function's step in the three places a
	// step can be cut: AWS has not seen the call, or AWS applied it and the process never saw the answer.
	for name, kill := range map[string]func(string, string){
		"before the first PublishVersion": cghKillAt("before", "PublishVersion", 1),
		"after the first PublishVersion":  cghKillAt("after", "PublishVersion", 1),
		"after the first UpdateAlias":     cghKillAt("after", "UpdateAlias", 1),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			h := cghScenario(e)
			oldVersion := map[string]string{"a": e.aliasVersion(t, "a"), "b": e.aliasVersion(t, "b")}
			s, killed := cghRunUntilKilled(t, e, e.cghDeps(kill), e.cghInput(h, 4821, 1, rSHA))
			if !killed {
				t.Fatal("the process was never killed")
			}
			opID := s.r.opID

			// The step is left INTENT (or the ledger stops before it) and the service is busy under the dead run.
			st := e.state(t)
			if st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID || st.LeaseRunID != "4821/1" {
				t.Fatalf("STATE = %+v, want BUSY under run 4821/1 with the operation open", st)
			}
			if op := e.op(t, opID); op.Status != model.OpRunning || op.ReleaseSHA != rSHA {
				t.Fatalf("OP = %+v, want RUNNING from commit %s", op, rSHA)
			}
			pending := 0
			for _, row := range e.steps(t, opID) {
				if row.Status == model.StepIntent {
					pending++
				}
			}
			// Traffic: no function was left half way: each alias serves a published version, never $LATEST. It is the OLD
			// one (1) except for the function whose alias move was applied before the cut: that one serves the NEW one (2).
			for k, v := range oldVersion {
				want := v
				if name == "after the first UpdateAlias" && k == "a" {
					want = "2"
				}
				if got := e.aliasVersion(t, k); got != want {
					t.Fatalf("function %s: alias on %q after the kill (it served %q before), want %q", k, got, v, want)
				}
			}

			// The service stays busy. The reservation was not released by anyone: another run is told so, naming the dead one,
			// while the reservation is alive and also after it expired (an expired reservation proves nothing about the process).
			mutBefore := e.lambdaMutationCounts()
			rowsBefore := e.ddb.Len()
			other := cghOwner(t, 4900, 1, "other")
			for _, phase := range []string{"while the reservation is alive", "after the reservation expired"} {
				if phase != "while the reservation is alive" {
					e.die(s) // the renewal stops and the clock moves past the 5 minutes
				}
				in := e.cghInput(h, 4900, 1, rSHA)
				in.Owner, in.RequestID = other, "other-"+phase
				rep, err := Deploy(t.Context(), e.execDeps(), in)
				busy := requireBusy(t, rep, err)
				if busy.RunID != "4821/1" || busy.OpID != opID {
					t.Fatalf("%s: busy names run %q operation %q, want 4821/1 and %s", phase, busy.RunID, busy.OpID, opID)
				}
			}
			if !maps.Equal(e.lambdaMutationCounts(), mutBefore) || e.ddb.Len() != rowsBefore {
				t.Fatalf("the busy answers touched AWS or wrote rows: %v -> %v, %d -> %d rows", mutBefore, e.lambdaMutationCounts(), rowsBefore, e.ddb.Len())
			}
			if st := e.state(t); st.LeaseExpiresAt >= e.clk.Now().UnixMilli() {
				t.Fatalf("the reservation did not expire by itself: expires at %d, now %d", st.LeaseExpiresAt, e.clk.Now().UnixMilli())
			}
			if pending != 1 {
				t.Fatalf("%d steps are INTENT after the kill, want exactly the one that was cut", pending)
			}

			// The re-run must run from the commit that created the operation (GITHUB_SHA), and nothing may be taken before
			// that is checked: another commit and a missing GITHUB_SHA are refused with nothing written and no GitHub question asked.
			stBefore, rows, muts := e.state(t), e.ddb.Len(), e.lambdaMutationCounts()
			otherSHA := "89abcdef0123456789abcdef0123456789abcdef"
			for sha, label := range map[string]string{otherSHA: "another commit", "": "no GITHUB_SHA"} {
				in, gh := e.cghResumeInput(h, 2, rSHA)
				in.CheckoutSHA = sha
				rep, err := Resume(t.Context(), e.execDeps(), in)
				if !errors.Is(err, recover.ErrResumeWrongRelease) {
					t.Fatalf("%s: Resume = %+v, %v; want ErrResumeWrongRelease", label, rep, err)
				}
				if got := e.state(t); got != stBefore || e.ddb.Len() != rows || !maps.Equal(e.lambdaMutationCounts(), muts) {
					t.Fatalf("%s: the refusal changed STATE (%+v -> %+v), rows (%d -> %d) or AWS", label, stBefore, got, rows, e.ddb.Len())
				}
				if len(gh.Cancels()) != 0 {
					t.Fatalf("%s: GitHub was asked to cancel %v", label, gh.Cancels())
				}
			}
			// A process of the very same run attempt cannot prove the dead one ended (it would be asking GitHub to cancel itself).
			own, _ := e.cghResumeInput(h, 1, rSHA)
			own.Owner = cghOwner(t, 4821, 1, "a-new-process-of-the-same-attempt")
			if rep, err := Resume(t.Context(), e.execDeps(), own); !errors.Is(err, recover.ErrTakeoverOwnRun) || rep.ExitCode != ExitBusy {
				t.Fatalf("same run attempt: Resume = %+v, %v; want ErrTakeoverOwnRun and exit code %d", rep, err, ExitBusy)
			}
			if got := e.state(t); got != stBefore || e.ddb.Len() != rows {
				t.Fatalf("the same-attempt refusal changed STATE or rows")
			}

			// Re-run failed jobs: the same run, attempt 2, from the same commit.
			in, gh := e.cghResumeInput(h, 2, rSHA)
			rep, err := Resume(t.Context(), e.execDeps(), in)
			if err != nil || rep.Result != "SUCCEEDED" || rep.ExitCode != ExitOK || rep.OperationID != opID {
				t.Fatalf("Resume = %+v, %v", rep, err)
			}
			if len(gh.Cancels()) != 0 {
				t.Fatalf("resume asked GitHub to cancel %v: attempt 1 had already ended", gh.Cancels())
			}
			e.cghOutcome(t).require(t, "after the kill and the resume", want)
			for _, row := range e.steps(t, opID) {
				if row.Status == model.StepIntent || row.Status == model.StepUnknown {
					t.Fatalf("step %s (%s) is still %s", row.SK, row.Kind, row.Status)
				}
			}
			if st := e.state(t); st.LeaseEpoch != 2 {
				t.Fatalf("lease epoch = %d, want 2 (one takeover)", st.LeaseEpoch)
			}
			var take int
			for _, row := range e.steps(t, opID) {
				if row.Kind == model.StepTakeover {
					take++
					if row.ConfirmedBy != "run 4821/1 completed" {
						t.Fatalf("TAKEOVER step confirmedBy = %q", row.ConfirmedBy)
					}
				}
			}
			if take != 1 {
				t.Fatalf("%d TAKEOVER steps, want 1", take)
			}
		})
	}
}

// CH-01.2: somebody cancels the job, or the job timeout expires. The step is left
// INTENT, the reservation expires by itself and the service stays unavailable;
// the re-run of the failed job finishes the operation.
func TestChaos_CH01_2_job_canceled_or_timed_out(t *testing.T) {
	want := cghControl(t)

	// The timeout (and the second signal of a cancel, after the grace period) kills the runner: the process is gone with
	// no chance to write anything, as in CH-01.1.
	t.Run("job timeout kills the runner", func(t *testing.T) {
		e := newEnv(t)
		h := cghScenario(e)
		s, killed := cghRunUntilKilled(t, e, e.cghDeps(cghKillAt("after", "PublishVersion", 1)), e.cghInput(h, 4821, 1, rSHA))
		if !killed {
			t.Fatal("the process was never killed")
		}
		opID := s.r.opID
		if st := e.state(t); st.Availability != model.AvailabilityBusy || st.ActiveOperationID != opID {
			t.Fatalf("STATE = %+v, want BUSY with the operation open", st)
		}
		e.die(s)
		in, _ := e.cghResumeInput(h, 2, rSHA)
		rep, err := Resume(t.Context(), e.execDeps(), in)
		if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		e.cghOutcome(t).require(t, "after the timeout and the resume", want)
	})

	// A cancel the process hears (the context is canceled while a call is in flight, so the answer is lost) is the
	// graceful half of the same row.
	t.Run("workflow cancel while a call is in flight", func(t *testing.T) {
		e := newEnv(t)
		h := cghScenario(e)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hook := func(phase, method string) {
			if phase == "after" && method == "PublishVersion" {
				cancel() // the call was applied; its answer is never seen
			}
		}
		s, err := Run(ctx, e.cghDeps(hook), e.cghInput(h, 4821, 1, rSHA))
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.Execute()
		s.Finish(err)
		var blocked *BlockedError
		if !errors.As(err, &blocked) || res == nil {
			t.Fatalf("Execute = %+v, %v; want the operation stopped", res, err)
		}
		opID := res.OpID
		// DIVERGES from Annex A CH-01.2: the annex says the run is left like a killed one (step INTENT, reservation
		// that expires by itself, service busy). A cancel the process hears does leave the step INTENT and keeps the
		// reservation to expire by itself, but the operation is BLOCKED (MANUAL_INTERVENTION) and so is the service
		// (not BUSY): the process wrote the block before it ended. The way out is the same re-run.
		if op := e.op(t, opID); op.Status != model.OpBlocked || op.BlockReason != model.BlockManualIntervention {
			t.Fatalf("OP = %+v, want BLOCKED with MANUAL_INTERVENTION", op)
		}
		st := e.state(t)
		if st.Availability != model.AvailabilityBlocked || st.LeaseRunID != "4821/1" || st.ActiveOperationID != opID {
			t.Fatalf("STATE = %+v, want BLOCKED under run 4821/1", st)
		}
		intent := 0
		for _, row := range e.steps(t, opID) {
			if row.Status == model.StepIntent {
				intent++
			}
		}
		if intent != 1 {
			t.Fatalf("%d INTENT steps, want the one that was in flight", intent)
		}

		// Another run cannot get in, and the re-run cannot take the turn before the reservation expired: a canceled run
		// that is still alive for a moment must not be taken over.
		rep, err := Deploy(t.Context(), e.execDeps(), func() Input {
			in := e.cghInput(h, 4900, 1, rSHA)
			in.RequestID = "other"
			return in
		}())
		if !errors.Is(err, ErrServiceBlocked) || rep.ExitCode != ExitBlocked {
			t.Fatalf("a deploy of another run: %+v, %v; want ErrServiceBlocked with exit code %d", rep, err, ExitBlocked)
		}
		in, _ := e.cghResumeInput(h, 2, rSHA)
		if rep, err := Resume(t.Context(), e.execDeps(), in); !errors.Is(err, recover.ErrLeaseNotExpired) || rep.ExitCode != ExitBusy {
			t.Fatalf("resume before the reservation expired: %+v, %v; want ErrLeaseNotExpired", rep, err)
		}
		if got := e.state(t); got.LeaseEpoch != 1 || got.LeaseRunID != "4821/1" {
			t.Fatalf("the early re-run took the turn: %+v", got)
		}

		e.clk.Advance(store.LeaseDuration + time.Minute)
		in, _ = e.cghResumeInput(h, 2, rSHA)
		rep, err = Resume(t.Context(), e.execDeps(), in)
		if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		e.cghOutcome(t).require(t, "after the cancel and the resume", want)
	})
}

// CH-01.3: two merges deploy the same service at the same time. Only one gets the
// reservation; the other fails before touching AWS saying who holds the service.
func TestChaos_CH01_3_two_merges_deploy_the_same_service(t *testing.T) {
	const shaA, shaB = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	setup := func(e *env) (a, b string) {
		e.serverlessFn("a", "code-a")
		e.seedService()
		// Both merges were prepared before either deployed: the same generation, and both packages are in the bucket.
		return e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-merge-a"}), e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-merge-b"})
	}
	// The control is the winner alone.
	ref := newEnv(t)
	refA, _ := setup(ref)
	if rep, err := Deploy(t.Context(), ref.execDeps(), ref.cghInput(refA, 4821, 1, shaA)); err != nil || rep.ExitCode != ExitOK {
		t.Fatalf("control deploy: %v (%+v)", err, rep)
	}
	want := ref.chaosOutcome(t)

	e := newEnv(t)
	hA, hB := setup(e)
	reps, errs := e.cghRace(cghMerge{4821, shaA, hA}, cghMerge{4822, shaB, hB})
	win, lose := splitWinner(t, reps, errs)
	// Two results are valid for the loser, by timing: it reached the reservation while the winner held it (busy, told who holds
	// the service), or after the winner closed (its package, prepared against generation 1, is a stale package at generation 2).
	// Either way it touched nothing: the outcome check below proves it.
	var staleLoser *planner.StalePackageError
	if errors.As(errs[lose], &staleLoser) {
		if staleLoser.Base != 1 || staleLoser.Current != 2 || reps[lose].ExitCode != ExitFailed {
			t.Fatalf("the loser = %+v, %v; want busy or the stale package (base 1, current 2)", reps[lose], errs[lose])
		}
	} else {
		busy := requireBusy(t, reps[lose], errs[lose])
		winRun := []string{"4821/1", "4822/1"}[win]
		if busy.RunID != winRun || busy.OpID != reps[win].OperationID {
			t.Fatalf("the loser is told the service is held by run %q operation %q, want run %s operation %s", busy.RunID, busy.OpID, winRun, reps[win].OperationID)
		}
	}
	e.chaosOutcome(t).require(t, "two merges at once", want) // the loser made no Lambda call, wrote no row and no object
	if st := e.state(t); st.LeaseEpoch != 1 || st.Generation != 2 || st.Availability != model.AvailabilityAvailable {
		t.Fatalf("STATE = %+v, want AVAILABLE at generation 2 and one reservation (epoch 1)", st)
	}
	if op := e.op(t, reps[win].OperationID); op.ReleaseSHA != []string{shaA, shaB}[win] {
		t.Fatalf("the winner's operation recorded commit %q", op.ReleaseSHA)
	}

	// Re-run of the second merge once the first is done. Its package was prepared against generation 1 and the service is at
	// generation 2: the plan is refused before AWS is touched and the way out is a package prepared again against the
	// current generation (or reauthorize).
	loseHash := []string{hA, hB}[lose]
	loseRun, loseSHA := []int64{4821, 4822}[lose], []string{shaA, shaB}[lose]
	before := e.chaosOutcome(t)
	rep, err := Deploy(t.Context(), e.execDeps(), e.cghInput(loseHash, loseRun, 2, loseSHA))
	var stale *planner.StalePackageError
	if !errors.As(err, &stale) || stale.Base != 1 || stale.Current != 2 || rep.ExitCode != ExitFailed {
		t.Fatalf("re-run of the loser = %+v, %v; want the stale package (base 1, current 2)", rep, err)
	}
	// DIVERGES from Annex A CH-01.3: the annex says the way out is a single click, "re-run the second one when the first
	// ends". The re-run of the loser is refused as a stale package: its package keeps generation 1 as its base (the manifest
	// is never overwritten, so running prepare again does not refresh it) and the first deploy moved the service to
	// generation 2. The way out is `reauthorize`, or a package prepared again from changed code (checked next).
	e.chaosOutcome(t).require(t, "the stale re-run", before)

	fresh := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-merge-b-rebased"}) // prepared against the current generation
	rep, err = Deploy(t.Context(), e.execDeps(), e.cghInput(fresh, loseRun, 2, loseSHA))
	if err != nil || rep.ExitCode != ExitOK || rep.ClosedGeneration != 3 {
		t.Fatalf("deploy of a package prepared against generation 2 = %+v, %v; want SUCCEEDED at generation 3", rep, err)
	}
}

// CH-01.4: the re-run of an old deploy when another deploy closed after it. The state
// changed since the plan was made: the re-run is refused without touching AWS and
// nobody has to do anything. Whoever really wants that package runs reauthorize.
func TestChaos_CH01_4_rerun_of_an_old_deploy_after_another_closed(t *testing.T) {
	const shaX, shaY = "1111111111111111111111111111111111111111", "2222222222222222222222222222222222222222"
	setup := func() (e *env, hx string) {
		e = newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		hx = e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-x"})
		// Deploy X closes generation 2 (its run, attempt 1) and deploy Y, prepared after it, closes generation 3.
		inX := e.cghInput(hx, 4821, 1, shaX)
		inX.RequestID = "req-x"
		if rep, err := Deploy(t.Context(), e.execDeps(), inX); err != nil || rep.ExitCode != ExitOK {
			t.Fatalf("deploy X: %+v, %v", rep, err)
		}
		hy := e.uploadPkg(i64(2), pkgFn{key: "a", code: "code-y"})
		if rep, err := Deploy(t.Context(), e.execDeps(), e.cghInput(hy, 4822, 1, shaY)); err != nil || rep.ExitCode != ExitOK || rep.ClosedGeneration != 3 {
			t.Fatalf("deploy Y: %+v, %v", rep, err)
		}
		return e, hx
	}

	t.Run("the re-run with a new request is refused as a stale package", func(t *testing.T) {
		e, hx := setup()
		before := e.chaosOutcome(t)
		in := e.cghInput(hx, 4821, 2, shaX)
		rep, err := Deploy(t.Context(), e.execDeps(), in)
		var stale *planner.StalePackageError
		if !errors.As(err, &stale) || stale.Base != 1 || stale.Current != 3 {
			t.Fatalf("Deploy = %+v, %v; want the stale package (base 1, current 3)", rep, err)
		}
		if rep.ExitCode != ExitFailed || rep.Result != "FAILED" {
			t.Fatalf("report = %+v, want FAILED with exit code %d", rep, ExitFailed)
		}
		e.chaosOutcome(t).require(t, "stale re-run", before) // no Lambda call, no row, no object, STATE as it was
		if got := e.aliasVersion(t, "a"); got != "3" {
			t.Fatalf("alias on %q, want Y's version 3 untouched", got)
		}
	})

	t.Run("the re-run of the same request finds the deploy already done", func(t *testing.T) {
		e, hx := setup()
		before := e.chaosOutcome(t)
		in := e.cghInput(hx, 4821, 2, shaX)
		in.RequestID = "req-x"
		rep, err := Deploy(t.Context(), e.execDeps(), in)
		req, rerr := e.store.GetRequest(t.Context(), rPK, store.RequestHash("req-x"))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if err != nil || rep.ExitCode != ExitOK || rep.Result != string(model.OpSucceeded) || rep.OperationID != req.OperationID {
			t.Fatalf("Deploy = %+v, %v; want the finished operation of the first attempt (%s)", rep, err, req.OperationID)
		}
		e.chaosOutcome(t).require(t, "re-run of a finished request", before)
	})

	t.Run("reauthorize deploys that package on purpose", func(t *testing.T) {
		e, hx := setup()
		in := e.cghInput(hx, 4821, 2, shaX)
		in.Reauthorize = &Reauthorization{Actor: "octocat", Reason: "the rollback of Y needs X's code"}
		rep, err := Deploy(t.Context(), e.execDeps(), in)
		if err != nil || rep.ExitCode != ExitOK || rep.ClosedGeneration != 4 {
			t.Fatalf("Deploy with reauthorize = %+v, %v; want SUCCEEDED at generation 4", rep, err)
		}
		op := e.op(t, rep.OperationID)
		if op.ReauthorizedBy != "octocat" || op.ReauthorizedFromGeneration != 1 || op.BaseGeneration != 3 {
			t.Fatalf("OP = %+v, want who reauthorized and from which generation recorded", op)
		}
	})
}

// CH-01.5: the GitHub API does not answer and nobody can confirm that the previous
// attempt ended. The turn is NOT taken: an expired reservation does not prove the
// previous process died. The service stays busy until GitHub answers.
func TestChaos_CH01_5_github_api_does_not_answer(t *testing.T) {
	type answer struct {
		name string
		gh   func(t *testing.T) awsapi.GitHub
	}
	rest := func(handler http.HandlerFunc) func(t *testing.T) awsapi.GitHub {
		return func(t *testing.T) awsapi.GitHub {
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)
			return &recover.GitHubREST{Token: "ghs_S3CR3T-token", BaseURL: srv.URL, Client: srv.Client()}
		}
	}
	answers := []answer{
		{"the fake cannot answer", func(*testing.T) awsapi.GitHub {
			gh := fakes.NewGitHub()
			gh.SetRun(cghRepo, 4821, 1, awsapi.RunCompleted)
			gh.SetError(errors.New("github: connection reset by peer"))
			return gh
		}},
		{"HTTP 503", rest(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) })},
		{"HTTP 429 rate limited", rest(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) })},
		{"HTTP 404 the attempt is not found", rest(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })},
		{"an answer that cannot be read", rest(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>unicorn</html>")) })},
		{"the connection is dropped", rest(func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		})},
	}
	for _, a := range answers {
		t.Run(a.name, func(t *testing.T) {
			e, h, opID := cghKilledDeploy(t)
			before, rows, muts := e.state(t), e.ddb.Len(), e.lambdaMutationCounts()

			in, _ := e.cghResumeInput(h, 2, rSHA)
			in.GitHub = a.gh(t)
			rep, err := Resume(t.Context(), e.execDeps(), in)
			if !errors.Is(err, recover.ErrCannotConfirm) {
				t.Fatalf("Resume = %+v, %v; want ErrCannotConfirm", rep, err)
			}
			if rep.Result != "BUSY" || rep.ExitCode != ExitBusy {
				t.Fatalf("report = %+v, want BUSY with exit code %d", rep, ExitBusy)
			}
			if strings.Contains(err.Error(), "S3CR3T") {
				t.Fatalf("the error shows the GitHub token: %v", err)
			}
			if got := e.state(t); got != before || e.ddb.Len() != rows || !maps.Equal(e.lambdaMutationCounts(), muts) {
				t.Fatalf("the refusal took the turn or wrote: STATE %+v -> %+v, rows %d -> %d, AWS %v -> %v", before, got, rows, e.ddb.Len(), muts, e.lambdaMutationCounts())
			}

			// The service is still busy for everybody else, with the reservation long expired.
			other := e.cghInput(h, 4900, 1, rSHA)
			other.RequestID = "other"
			orep, oerr := Deploy(t.Context(), e.execDeps(), other)
			if busy := requireBusy(t, orep, oerr); busy.OpID != opID {
				t.Fatalf("busy names operation %q, want %s", busy.OpID, opID)
			}

			// DIVERGES from Annex A CH-01.5: the annex says that, if it is urgent, an operator confirms by hand that the job ended
			// and runs takeover. There is no such path: takeover has no input that stands for the operator's confirmation, it
			// always asks GitHub (TakeoverInput has no override and the command has no flag for it), so with GitHub down no command
			// takes the turn. The only way out is to wait for GitHub (below).
		})
	}

	t.Run("GitHub comes back and the same re-run finishes the operation", func(t *testing.T) {
		want := cghControl(t)
		e, h, opID := cghKilledDeploy(t)
		in, gh := e.cghResumeInput(h, 2, rSHA)
		gh.SetError(errors.New("github: 502 bad gateway"))
		if _, err := Resume(t.Context(), e.execDeps(), in); !errors.Is(err, recover.ErrCannotConfirm) {
			t.Fatalf("while GitHub is down: %v", err)
		}
		gh.SetError(nil)
		rep, err := Resume(t.Context(), e.execDeps(), in)
		if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != opID {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		e.cghOutcome(t).require(t, "after GitHub came back", want)
	})

	t.Run("a run that GitHub still reports as running is not taken over either", func(t *testing.T) {
		e, h, _ := cghKilledDeploy(t)
		before, rows := e.state(t), e.ddb.Len()
		in, gh := e.cghResumeInput(h, 2, rSHA)
		gh.SetRun(cghRepo, 4821, 1, awsapi.RunInProgress)
		gh.SetCancelCompletes(false) // GitHub took the cancel request and the run does not end
		in.PollEvery, in.WaitMax = time.Second, 3*time.Second
		rep, err := Resume(t.Context(), e.execDeps(), in)
		if !errors.Is(err, recover.ErrRunStillActive) || rep.ExitCode != ExitBusy {
			t.Fatalf("Resume = %+v, %v; want ErrRunStillActive", rep, err)
		}
		if got := e.state(t); got != before || e.ddb.Len() != rows {
			t.Fatalf("the refusal took the turn or wrote")
		}
	})
}

// CH-01.6: the runner freezes (it does not die) and wakes up after another process
// took the turn. GitHub does not say a live job ended, so this only happens when the
// turn was taken by hand or GitHub reported wrongly: the test makes GitHub say it.
func TestChaos_CH01_6_frozen_runner_wakes_after_a_takeover(t *testing.T) {
	want := cghControl(t)

	freeze := func(t *testing.T, match func(phase, method string) bool) (e *env, h string, f *cghFrozen) {
		t.Helper()
		e = newEnv(t)
		h = cghScenario(e)
		f = &cghFrozen{started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
		d, lam := e.cghDepsLambda(f.hold(match))
		s, err := Run(t.Context(), d, e.cghInput(h, 4821, 1, rSHA))
		if err != nil {
			t.Fatal(err)
		}
		f.s, f.lam = s, lam
		go func() {
			defer close(f.done)
			f.res, f.err = s.Execute()
		}()
		cghRecv(t, f.started, "the runner to reach the call it freezes at")
		s.renewer.Stop() // frozen: it renews nothing
		e.clk.Advance(store.LeaseDuration + time.Minute)
		return e, h, f
	}

	// takeAndFinish: another process (run 4822) takes the turn, GitHub says the frozen run ended, and finishes the deploy.
	takeAndFinish := func(t *testing.T, e *env, h string, f *cghFrozen) {
		t.Helper()
		in, _ := e.cghResumeInput(h, 1, rSHA)
		in.Owner = cghOwner(t, 4822, 1, "the-new-process")
		rep, err := Resume(t.Context(), e.execDeps(), in)
		if err != nil || rep.Result != "SUCCEEDED" || rep.OperationID != f.s.r.opID {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		e.cghOutcome(t).require(t, "the takeover", want)
	}

	// snapshot of every row of the service: what the woken process must not change.
	rowsOf := func(t *testing.T, e *env, opID string) (model.State, model.Op, []model.Step) {
		t.Helper()
		return e.state(t), e.op(t, opID), e.steps(t, opID)
	}

	t.Run("an alias move that was going out is refused by its RevisionId", func(t *testing.T) {
		e, h, f := freeze(t, func(p, m string) bool { return p == "before" && m == "UpdateAlias" })
		opID := f.s.r.opID
		takeAndFinish(t, e, h, f)
		stateB, opB, stepsB := rowsOf(t, e, opID)
		aliasB := map[string]string{"a": e.aliasVersion(t, "a"), "b": e.aliasVersion(t, "b")}
		rowsB := e.ddb.Len()

		close(f.release)
		cghRecv(t, f.done, "the woken process to end")
		if f.err == nil {
			t.Fatalf("the woken process ended with no error: %+v", f.res)
		}
		// The call went out and Lambda refused it: the alias read before the freeze carries a RevisionId that is not current.
		for k, v := range aliasB {
			if got := e.aliasVersion(t, k); got != v {
				t.Fatalf("function %s: the woken process moved the alias %s -> %s", k, v, got)
			}
		}
		ans := f.lam.answers("UpdateAlias")
		if len(ans) != 1 || ans[0] == nil || !strings.Contains(ans[0].Error(), "PreconditionFailed") {
			t.Fatalf("Lambda answered the alias move of the woken process with %v, want one PreconditionFailed (stale RevisionId)", ans)
		}
		// Nothing of the new owner was overwritten and nothing was added. The rejection of its writes comes from the lost
		// flag and from the row revisions the new owner moved, not from the epoch fence as such: the fence itself is covered
		// by the store tests TestFencedWritesCarryTheEpochInTheCondition, TestStaleLeaseTransactMarksLost and
		// TestStaleEpochCannotWrite, and by the run tests TestExecuteLostLeaseMakesNoAWSCallAndWritesNoBlock and
		// TestPersistBaselinesIsFencedByTheLease.
		stateA, opA, stepsA := rowsOf(t, e, opID)
		if stateA != stateB || !reflect.DeepEqual(opA, opB) || !reflect.DeepEqual(stepsA, stepsB) || e.ddb.Len() != rowsB {
			t.Fatalf("the woken process changed rows:\nSTATE %+v -> %+v\nOP %+v -> %+v\nsteps %d -> %d, rows %d -> %d", stateB, stateA, opB, opA, len(stepsB), len(stepsA), rowsB, e.ddb.Len())
		}
		if stateA.LeaseEpoch != 2 || stateA.Availability != model.AvailabilityAvailable || stateA.Generation != 2 {
			t.Fatalf("STATE = %+v, want the new owner's close (epoch 2, generation 2, AVAILABLE)", stateA)
		}
	})

	// Lambda does not know our reservation: what stops a call that was already going out is the RevisionId it carries.
	for _, method := range []string{"UpdateFunctionCode", "PublishVersion"} {
		t.Run("a "+method+" that was going out", func(t *testing.T) {
			e, h, f := freeze(t, func(p, m string) bool { return p == "before" && m == method })
			opID := f.s.r.opID
			takeAndFinish(t, e, h, f)
			stateB, opB, stepsB := rowsOf(t, e, opID)
			aliasB := map[string]string{"a": e.aliasVersion(t, "a"), "b": e.aliasVersion(t, "b")}
			rowsB := e.ddb.Len()

			close(f.release)
			cghRecv(t, f.done, "the woken process to end")
			if f.err == nil {
				t.Fatalf("the woken process ended with no error: %+v", f.res)
			}
			ans := f.lam.answers(method)
			// DIVERGES from Annex A CH-01.6: the annex says only the alias move is protected by RevisionId and that code,
			// configuration and publishing are a gap (task X7). The code now sends the RevisionId it read on the code update,
			// on the configuration update (see its own subtest) and on the version publish as well, so Lambda refuses
			// those too when the function changed in between. It is NOT true of everything: a reserved concurrency, the
			// asynchronous invocation config, tags, create and delete carry no RevisionId (see the last subtest).
			if len(ans) != 1 || ans[0] == nil || !strings.Contains(ans[0].Error(), "PreconditionFailed") {
				t.Fatalf("Lambda answered the %s of the woken process with %v, want one PreconditionFailed (stale RevisionId)", method, ans)
			}
			for k, v := range aliasB {
				if got := e.aliasVersion(t, k); got != v {
					t.Fatalf("function %s: alias %s -> %s", k, v, got)
				}
			}
			stateA, opA, stepsA := rowsOf(t, e, opID)
			if stateA != stateB || !reflect.DeepEqual(opA, opB) || !reflect.DeepEqual(stepsA, stepsB) || e.ddb.Len() != rowsB {
				t.Fatalf("the woken process changed rows: STATE %+v -> %+v, steps %d -> %d, rows %d -> %d", stateB, stateA, len(stepsB), len(stepsA), rowsB, e.ddb.Len())
			}
		})
	}

	// UpdateFunctionConfiguration carries the RevisionId too (steps/lambda/revision.go, X7): a configuration update that was
	// going out is refused when the new owner already changed the function.
	t.Run("an UpdateFunctionConfiguration that was going out", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		cfg := baseConfig()
		cfg["memorySize"] = set(256)
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
		f := &cghFrozen{started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
		d, lam := e.cghDepsLambda(f.hold(func(p, m string) bool { return p == "before" && m == "UpdateFunctionConfiguration" }))
		s, err := Run(t.Context(), d, e.cghInput(h, 4821, 1, rSHA))
		if err != nil {
			t.Fatal(err)
		}
		f.s, f.lam = s, lam
		go func() {
			defer close(f.done)
			f.res, f.err = s.Execute()
		}()
		cghRecv(t, f.started, "the runner to reach UpdateFunctionConfiguration")
		s.renewer.Stop()
		e.clk.Advance(store.LeaseDuration + time.Minute)
		in, _ := e.cghResumeInput(h, 1, rSHA)
		in.Owner = cghOwner(t, 4822, 1, "the-new-process")
		if rep, err := Resume(t.Context(), e.execDeps(), in); err != nil || rep.Result != "SUCCEEDED" {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		stateB, opB, stepsB := rowsOf(t, e, s.r.opID)
		aliasB, rowsB := e.aliasVersion(t, "a"), e.ddb.Len()

		close(f.release)
		cghRecv(t, f.done, "the woken process to end")
		if f.err == nil {
			t.Fatalf("the woken process ended with no error: %+v", f.res)
		}
		ans := f.lam.answers("UpdateFunctionConfiguration")
		if len(ans) != 1 || ans[0] == nil || !strings.Contains(ans[0].Error(), "PreconditionFailed") {
			t.Fatalf("Lambda answered the UpdateFunctionConfiguration of the woken process with %v, want one PreconditionFailed (stale RevisionId)", ans)
		}
		if got := e.aliasVersion(t, "a"); got != aliasB {
			t.Fatalf("the woken process moved the alias %s -> %s", aliasB, got)
		}
		stateA, opA, stepsA := rowsOf(t, e, s.r.opID)
		if stateA != stateB || !reflect.DeepEqual(opA, opB) || !reflect.DeepEqual(stepsA, stepsB) || e.ddb.Len() != rowsB {
			t.Fatalf("the woken process changed rows: STATE %+v -> %+v, steps %d -> %d, rows %d -> %d", stateB, stateA, len(stepsB), len(stepsA), rowsB, e.ddb.Len())
		}
	})

	// The gap the annex names: a reserved concurrency has no RevisionId, so a call that was already going out sets it
	// after the new owner finished.
	t.Run("a PutFunctionConcurrency that was going out is NOT refused", func(t *testing.T) {
		e := newEnv(t)
		e.serverlessFn("a", "code-a")
		e.seedService()
		cfg := baseConfig()
		cfg["concurrency"] = set(5)
		h := e.uploadPkg(i64(1), pkgFn{key: "a", code: "code-a2", config: cfg})
		f := &cghFrozen{started: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{})}
		d, lam := e.cghDepsLambda(f.hold(func(p, m string) bool { return p == "before" && m == "PutFunctionConcurrency" }))
		s, err := Run(t.Context(), d, e.cghInput(h, 4821, 1, rSHA))
		if err != nil {
			t.Fatal(err)
		}
		f.s, f.lam = s, lam
		go func() {
			defer close(f.done)
			f.res, f.err = s.Execute()
		}()
		cghRecv(t, f.started, "the runner to reach PutFunctionConcurrency")
		s.renewer.Stop()
		e.clk.Advance(store.LeaseDuration + time.Minute)
		in, _ := e.cghResumeInput(h, 1, rSHA)
		in.Owner = cghOwner(t, 4822, 1, "the-new-process")
		if rep, err := Resume(t.Context(), e.execDeps(), in); err != nil || rep.Result != "SUCCEEDED" {
			t.Fatalf("Resume = %+v, %v", rep, err)
		}
		callsB := e.lam.CallCount("PutFunctionConcurrency")
		stateB, opB, stepsB := rowsOf(t, e, s.r.opID)

		close(f.release)
		cghRecv(t, f.done, "the woken process to end")
		if got := e.lam.CallCount("PutFunctionConcurrency"); got != callsB+1 {
			t.Fatalf("PutFunctionConcurrency calls %d -> %d, want the woken process's call to go out", callsB, got)
		}
		if ans := f.lam.answers("PutFunctionConcurrency"); len(ans) != 1 || ans[0] != nil {
			t.Fatalf("Lambda answered %v, want it applied: a reserved concurrency carries no RevisionId", ans)
		}
		// Even so its rows are not written: its lease is lost and the new owner moved the row revisions (see the first subtest for where the epoch fence itself is covered).
		stateA, opA, stepsA := rowsOf(t, e, s.r.opID)
		if stateA != stateB || !reflect.DeepEqual(opA, opB) || !reflect.DeepEqual(stepsA, stepsB) {
			t.Fatalf("the woken process changed rows")
		}
	})
}
