package engine_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry/telemetrytest"
)

const alias = "live"

// A Lambda-style CodeSha256 (base64 of the digest) and the manifest's hex of the same bytes.
const (
	realLambdaSHA = "VlPoljA0bGPELQKC365lLIWxvZzA5gAUqiKnDpFPqxs="
	realHexSHA    = "5653e89630346c63c42d0282dfae652c85b1bd9cc0e60014aa22a70e914fab1b"
	otherHexSHA   = "0000000000000000000000000000000000000000000000000000000000000000"
)

var target = observe.Target{Key: "handler", Name: fnName}

// The verifier only needs the read-only surface: this does not compile if it
// asks for more.
var _ = engine.NewVerifier(awsapi.LambdaReader(nil), alias)

func noSleep(context.Context, time.Duration) error { return nil }

func (e *env) verifier() *engine.Verifier {
	return engine.NewVerifier(e.lam, alias, engine.WithSettle(0, noSleep))
}

// scripted returns the given photos in order (the last one repeats) and counts
// the reads.
type scripted struct {
	snaps []model.FunctionSnapshot
	reads int
}

func (s *scripted) observe(context.Context, string, []observe.Target) (model.Snapshot, error) {
	i := min(s.reads, len(s.snaps)-1)
	s.reads++
	return model.Snapshot{Functions: map[string]model.FunctionSnapshot{target.Key: s.snaps[i]}}, nil
}

func (s *scripted) verifier() *engine.Verifier {
	return engine.NewVerifier(nil, alias, engine.WithObserver(s.observe), engine.WithSettle(0, noSleep))
}

func active(mod func(*model.FunctionSnapshot)) model.FunctionSnapshot {
	fs := model.FunctionSnapshot{Name: fnName, Exists: true, RevisionID: "r1", State: "Active", LastUpdateStatus: "Successful", CodeSHA256: "sha-old"}
	if mod != nil {
		mod(&fs)
	}
	return fs
}

func codeOf(t *testing.T, e *env) string {
	t.Helper()
	out, err := e.lam.GetFunction(t.Context(), &lambda.GetFunctionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		t.Fatal(err)
	}
	return aws.ToString(out.Configuration.CodeSha256)
}

func updateCode(e *env, zip string) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) {
		_, err := e.lam.UpdateFunctionCode(ctx, &lambda.UpdateFunctionCodeInput{FunctionName: aws.String(fnName), ZipFile: []byte(zip)})
		return "", err
	}
}

// codeSHAAfter learns the hash the fake assigns to a zip, on a throwaway env.
func codeSHAAfter(t *testing.T, zip string) string {
	t.Helper()
	e := newEnv(t, nil)
	if _, err := updateCode(e, zip)(t.Context()); err != nil {
		t.Fatal(err)
	}
	return codeOf(t, e)
}

// The core of X2: a step left UNKNOWN by a lost response becomes CONFIRMED when
// AWS already has what was asked.
func TestUnknownStepBecomesConfirmedWhenAWSHasTheChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	want := codeSHAAfter(t, "v2")
	e.lam.LoseResponse("UpdateFunctionCode", 1)
	res, err := e.engine().Run(t.Context(), engine.Spec{
		Kind: model.StepUpdateCode, Function: fnName, Desired: `{"codeSha256":"` + want + `"}`,
		Call: updateCode(e, "v2"), Verify: e.verifier().UpdateCode(target, want),
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != model.StepConfirmed || !res.AlreadyApplied {
		t.Fatalf("result = %+v", res)
	}
	if got := e.step(1); got.Status != model.StepConfirmed || got.Result != `{"codeSha256":"`+want+`"}` {
		t.Fatalf("step = %+v", got)
	}
}

// ... and is closed FAILED (so the caller retries as a new step) when AWS does
// not have it.
func TestUnknownStepIsRetriedWhenAWSDoesNotHaveTheChange(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	want := codeSHAAfter(t, "v2")
	spec := engine.Spec{
		Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
		Call:   func(context.Context) (string, error) { return "", context.DeadlineExceeded }, // lost, never applied
		Verify: e.verifier().UpdateCode(target, want),
	}
	en := e.engine()
	res, err := en.Run(t.Context(), spec)
	var sf *engine.StepFailedError
	if !errors.As(err, &sf) || !errors.Is(err, engine.ErrNotApplied) || res.Status != model.StepFailed {
		t.Fatalf("err = %v res = %+v", err, res)
	}
	// The retry is a new step and, this time, it lands.
	spec.AfterFailed, spec.Call = true, updateCode(e, "v2")
	if res, err = en.Run(t.Context(), spec); err != nil || res.Status != model.StepConfirmed || res.Seq != 2 {
		t.Fatalf("retry: %+v %v", res, err)
	}
}

// RISK from the X1 review: a timeout while the call is still in flight at AWS.
// An immediate read can say "not applied" although the update is running. With
// LastUpdateStatus=InProgress (or State=Pending) the verifier must say "cannot
// tell": the step stays as it was and is never closed FAILED.
func TestVerifyIsIndeterminateWhileAnUpdateIsInProgress(t *testing.T) {
	t.Parallel()
	cases := map[string]model.FunctionSnapshot{
		"update in progress": active(func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "InProgress" }),
		"function pending":   active(func(f *model.FunctionSnapshot) { f.State = "Pending" }),
		"update in progress and the value already visible": active(func(f *model.FunctionSnapshot) {
			f.LastUpdateStatus, f.CodeSHA256 = "InProgress", "sha-new"
		}),
	}
	for name, snap := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, nil)
			s := &scripted{snaps: []model.FunctionSnapshot{snap}}
			en := e.engine()
			_, err := en.Run(t.Context(), engine.Spec{
				Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
				Call:   func(context.Context) (string, error) { return "", context.DeadlineExceeded },
				Verify: s.verifier().UpdateCode(target, "sha-new"),
			})
			var ue *engine.UnknownError
			if !errors.As(err, &ue) || !errors.Is(err, engine.ErrIndeterminate) {
				t.Fatalf("err = %v, want UnknownError wrapping ErrIndeterminate", err)
			}
			var pe *engine.PendingUpdateError
			if !errors.As(err, &pe) || pe.Function != fnName {
				t.Fatalf("err = %v, want PendingUpdateError", err)
			}
			if got := e.step(1).Status; got != model.StepUnknown {
				t.Fatalf("step = %s, want UNKNOWN (never FAILED on a pending update)", got)
			}
			// Once AWS finishes, the same step resolves.
			s.snaps = []model.FunctionSnapshot{active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = "sha-new" })}
			res, err := en.Resolve(t.Context(), engine.ResolveSpec{Function: fnName, Verify: s.verifier().UpdateCode(target, "sha-new")})
			if err != nil || res.Status != model.StepConfirmed {
				t.Fatalf("resolve: %+v %v", res, err)
			}
		})
	}
}

// A step cut after the intent and resumed while AWS is still applying it stays
// INTENT.
func TestResolveLeavesIntentWhileAnUpdateIsInProgress(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	s := &scripted{snaps: []model.FunctionSnapshot{active(func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "InProgress" })}}
	en := e.engine()
	_, err := en.Run(t.Context(), engine.Spec{
		Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
		Call: func(context.Context) (string, error) { return "", context.Canceled },
	})
	if err == nil {
		t.Fatal("want an error")
	}
	e.lease.guardErr = nil
	en2 := e.engine()
	if _, err := en2.Resolve(t.Context(), engine.ResolveSpec{Function: fnName, Verify: s.verifier().UpdateCode(target, "sha-new")}); !errors.Is(err, engine.ErrIndeterminate) {
		t.Fatalf("err = %v", err)
	}
	if got := e.step(1).Status; got != model.StepIntent && got != model.StepUnknown {
		t.Fatalf("step = %s, want it left as it was", got)
	}
}

// "Not applied" needs a stable photo: if the function changes between the two
// reads, an update started in the meantime.
func TestNotAppliedNeedsAStablePhoto(t *testing.T) {
	t.Parallel()
	stable := active(nil)
	moved := active(func(f *model.FunctionSnapshot) { f.RevisionID = "r2"; f.LastUpdateStatus = "InProgress" })
	movedDone := active(func(f *model.FunctionSnapshot) { f.RevisionID = "r2" })
	for name, tc := range map[string]struct {
		snaps   []model.FunctionSnapshot
		applied bool
		err     error
	}{
		"function deleted between the reads":  {snaps: []model.FunctionSnapshot{stable, {Name: fnName}}, err: engine.ErrIndeterminate},
		"alias revision moved between reads":  {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.AliasRevID = "a2" })}, err: engine.ErrIndeterminate},
		"a version appeared between reads":    {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.Versions = []string{"9"} })}, err: engine.ErrIndeterminate},
		"tags changed between reads":          {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.Tags = map[string]string{"x": "y"} })}, err: engine.ErrIndeterminate},
		"async changed between reads":         {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.AsyncInvoke = map[string]string{"k": "v"} })}, err: engine.ErrIndeterminate},
		"provisioned changed between reads":   {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { n := int32(2); f.ProvisionedConcurrency = &n })}, err: engine.ErrIndeterminate},
		"provisioned status changed":          {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.ProvisionedStatus = "READY" })}, err: engine.ErrIndeterminate},
		"reserved changed between reads":      {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { n := int32(2); f.ReservedConcurrency = &n })}, err: engine.ErrIndeterminate},
		"alias routing changed between reads": {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.AliasRouting = map[string]float64{"5": 1} })}, err: engine.ErrIndeterminate},
		"published config changed":            {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.Published.MemoryMB = 512 })}, err: engine.ErrIndeterminate},
		"published code changed":              {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.PublishedCodeSHA256 = "p2" })}, err: engine.ErrIndeterminate},
		"stable and different":                {snaps: []model.FunctionSnapshot{stable, stable}},
		"update started between the reads":    {snaps: []model.FunctionSnapshot{stable, moved}, err: engine.ErrIndeterminate},
		"revision moved between the reads":    {snaps: []model.FunctionSnapshot{stable, movedDone}, err: engine.ErrIndeterminate},
		"applied between the reads is fine":   {snaps: []model.FunctionSnapshot{stable, active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = "sha-new"; f.RevisionID = "r2" })}, applied: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{snaps: tc.snaps}
			applied, _, err := s.verifier().UpdateCode(target, "sha-new")(t.Context())
			if !errors.Is(err, tc.err) || applied != tc.applied {
				t.Fatalf("applied = %v err = %v", applied, err)
			}
		})
	}
}

func TestVerifiersAgainstASnapshot(t *testing.T) {
	t.Parallel()
	i32 := func(n int32) *int32 { return &n }
	type check func(*engine.Verifier) engine.VerifyFunc
	for _, tc := range []struct {
		name    string
		snap    model.FunctionSnapshot
		verify  check
		applied bool
		result  string
		err     error
	}{
		{"create: exists", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "") }, true, "", nil},
		{"create: absent", model.FunctionSnapshot{Name: fnName}, func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "") }, false, "", nil},
		{"create: failed state needs a person", active(func(f *model.FunctionSnapshot) { f.State = "Failed" }), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "") }, false, "", engine.ErrIndeterminate},
		{"delete: gone", model.FunctionSnapshot{Name: fnName}, func(v *engine.Verifier) engine.VerifyFunc { return v.DeleteFunction(target) }, true, "", nil},
		{"delete: still there", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.DeleteFunction(target) }, false, "", nil},
		{"code: same hash", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.UpdateCode(target, "sha-old") }, true, `{"codeSha256":"sha-old"}`, nil},
		{"code: other hash", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.UpdateCode(target, "sha-new") }, false, "", nil},
		{"code: function gone", model.FunctionSnapshot{Name: fnName}, func(v *engine.Verifier) engine.VerifyFunc { return v.UpdateCode(target, "sha-new") }, false, "", nil},
		{"publish: new version appeared", active(func(f *model.FunctionSnapshot) { f.Versions = []string{"1", "2", "10"} }), func(v *engine.Verifier) engine.VerifyFunc { return v.PublishVersion(target, []string{"1", "2"}) }, true, `{"version":"10"}`, nil},
		{"publish: two new versions, one may be foreign", active(func(f *model.FunctionSnapshot) { f.Versions = []string{"1", "2", "3"} }), func(v *engine.Verifier) engine.VerifyFunc { return v.PublishVersion(target, []string{"1"}) }, false, "", engine.ErrIndeterminate},
		{"create: same code", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "sha-old") }, true, "", nil},
		{"create: preexisting function with other code", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "sha-mine") }, false, "", engine.ErrIndeterminate},
		{"create: recorded hex, Lambda reports base64 of the same bytes", active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = realLambdaSHA }), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, realHexSHA) }, true, "", nil},
		{"create: recorded base64 equal to Lambda's", active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = realLambdaSHA }), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, realLambdaSHA) }, true, "", nil},
		{"create: recorded hex of other bytes", active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = realLambdaSHA }), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, otherHexSHA) }, false, "", engine.ErrIndeterminate},
		{"create: recorded hash malformed", active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = realLambdaSHA }), func(v *engine.Verifier) engine.VerifyFunc { return v.CreateFunction(target, "zz-not-a-sha") }, false, "", engine.ErrIndeterminate},
		{"provisioned: other amount", active(func(f *model.FunctionSnapshot) { f.ProvisionedConcurrency, f.ProvisionedStatus = i32(2), "READY" }), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, i32(3)) }, false, "", nil},
		{"provisioned: set when removing", active(func(f *model.FunctionSnapshot) { f.ProvisionedConcurrency, f.ProvisionedStatus = i32(2), "READY" }), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, nil) }, false, "", nil},
		{"async: empty want, observed not empty", active(func(f *model.FunctionSnapshot) { f.AsyncInvoke = map[string]string{observe.AsyncMaxRetryAttempts: "1"} }), func(v *engine.Verifier) engine.VerifyFunc { return v.AsyncInvoke(target, nil) }, false, "", nil},
		{"async: extra observed key (equality, not subset)", active(func(f *model.FunctionSnapshot) {
			f.AsyncInvoke = map[string]string{observe.AsyncMaxRetryAttempts: "1", observe.AsyncOnFailure: "arn"}
		}), func(v *engine.Verifier) engine.VerifyFunc {
			return v.AsyncInvoke(target, map[string]string{observe.AsyncMaxRetryAttempts: "1"})
		}, false, "", nil},
		{"reserved: function gone", model.FunctionSnapshot{Name: fnName, ReservedConcurrency: i32(5)}, func(v *engine.Verifier) engine.VerifyFunc { return v.ReservedConcurrency(target, i32(5)) }, false, "", nil},
		{"tags: function gone", model.FunctionSnapshot{Name: fnName, Tags: map[string]string{"a": "1"}}, func(v *engine.Verifier) engine.VerifyFunc { return v.Tags(target, map[string]string{"a": "1"}, nil) }, false, "", nil},
		{"publish: no new version", active(func(f *model.FunctionSnapshot) { f.Versions = []string{"1", "2"} }), func(v *engine.Verifier) engine.VerifyFunc { return v.PublishVersion(target, []string{"1", "2"}) }, false, "", nil},
		{"alias: routing matches", active(func(f *model.FunctionSnapshot) {
			f.AliasName, f.AliasRouting = alias, map[string]float64{"42": 0.9, "43": 0.1}
			f.AliasRevID = "a9"
		}), func(v *engine.Verifier) engine.VerifyFunc {
			return v.UpdateAlias(target, map[string]float64{"43": 0.1, "42": 0.9})
		}, true, `{"aliasRevisionId":"a9"}`, nil},
		{"alias: other version", active(func(f *model.FunctionSnapshot) { f.AliasName, f.AliasRouting = alias, map[string]float64{"41": 1} }), func(v *engine.Verifier) engine.VerifyFunc { return v.UpdateAlias(target, map[string]float64{"42": 1}) }, false, "", nil},
		{"alias: missing", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.UpdateAlias(target, map[string]float64{"42": 1}) }, false, "", nil},
		{"reserved: set", active(func(f *model.FunctionSnapshot) { f.ReservedConcurrency = i32(5) }), func(v *engine.Verifier) engine.VerifyFunc { return v.ReservedConcurrency(target, i32(5)) }, true, "", nil},
		{"reserved: other value", active(func(f *model.FunctionSnapshot) { f.ReservedConcurrency = i32(4) }), func(v *engine.Verifier) engine.VerifyFunc { return v.ReservedConcurrency(target, i32(5)) }, false, "", nil},
		{"reserved: removed", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.ReservedConcurrency(target, nil) }, true, "", nil},
		{"reserved: still set when removing", active(func(f *model.FunctionSnapshot) { f.ReservedConcurrency = i32(4) }), func(v *engine.Verifier) engine.VerifyFunc { return v.ReservedConcurrency(target, nil) }, false, "", nil},
		{"provisioned: ready", active(func(f *model.FunctionSnapshot) { f.ProvisionedConcurrency, f.ProvisionedStatus = i32(3), "READY" }), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, i32(3)) }, true, "", nil},
		{"provisioned: still in progress", active(func(f *model.FunctionSnapshot) { f.ProvisionedConcurrency, f.ProvisionedStatus = i32(3), "IN_PROGRESS" }), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, i32(3)) }, false, "", engine.ErrIndeterminate},
		{"provisioned: failed", active(func(f *model.FunctionSnapshot) { f.ProvisionedConcurrency, f.ProvisionedStatus = i32(3), "FAILED" }), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, i32(3)) }, false, "", engine.ErrIndeterminate},
		{"provisioned: removed", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.ProvisionedConcurrency(target, nil) }, true, "", nil},
		{"async: equal", active(func(f *model.FunctionSnapshot) { f.AsyncInvoke = map[string]string{observe.AsyncMaxRetryAttempts: "1"} }), func(v *engine.Verifier) engine.VerifyFunc {
			return v.AsyncInvoke(target, map[string]string{observe.AsyncMaxRetryAttempts: "1"})
		}, true, "", nil},
		{"async: different", active(func(f *model.FunctionSnapshot) { f.AsyncInvoke = map[string]string{observe.AsyncMaxRetryAttempts: "2"} }), func(v *engine.Verifier) engine.VerifyFunc {
			return v.AsyncInvoke(target, map[string]string{observe.AsyncMaxRetryAttempts: "1"})
		}, false, "", nil},
		{"async: removed", active(nil), func(v *engine.Verifier) engine.VerifyFunc { return v.AsyncInvoke(target, nil) }, true, "", nil},
		{"tags: set and removed", active(func(f *model.FunctionSnapshot) { f.Tags = map[string]string{"a": "1", "keep": "x"} }), func(v *engine.Verifier) engine.VerifyFunc {
			return v.Tags(target, map[string]string{"a": "1"}, []string{"gone"})
		}, true, "", nil},
		{"tags: not removed yet", active(func(f *model.FunctionSnapshot) { f.Tags = map[string]string{"a": "1", "gone": "x"} }), func(v *engine.Verifier) engine.VerifyFunc {
			return v.Tags(target, map[string]string{"a": "1"}, []string{"gone"})
		}, false, "", nil},
		{"tags: wrong value", active(func(f *model.FunctionSnapshot) { f.Tags = map[string]string{"a": "2"} }), func(v *engine.Verifier) engine.VerifyFunc { return v.Tags(target, map[string]string{"a": "1"}, nil) }, false, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := &scripted{snaps: []model.FunctionSnapshot{tc.snap}}
			applied, result, err := tc.verify(s.verifier())(t.Context())
			if !errors.Is(err, tc.err) || (tc.err == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if applied != tc.applied || result != tc.result {
				t.Fatalf("applied = %v result = %q, want %v %q", applied, result, tc.applied, tc.result)
			}
		})
	}
}

// Against the B1 fake and the real observe package.
func TestVerifiersAgainstTheFakeLambda(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	ctx := t.Context()
	v := e.verifier()
	if _, err := e.lam.PutFunctionConcurrency(ctx, &lambda.PutFunctionConcurrencyInput{FunctionName: aws.String(fnName), ReservedConcurrentExecutions: aws.Int32(7)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.TagResource(ctx, &lambda.TagResourceInput{Resource: aws.String("arn:aws:lambda:us-east-1:123456789012:function:" + fnName), Tags: map[string]string{"team": "platform"}}); err != nil {
		t.Fatal(err)
	}
	pub, err := e.lam.PublishVersion(ctx, &lambda.PublishVersionInput{FunctionName: aws.String(fnName)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.lam.CreateAlias(ctx, &lambda.CreateAliasInput{FunctionName: aws.String(fnName), Name: aws.String(alias), FunctionVersion: pub.Version}); err != nil {
		t.Fatal(err)
	}
	ok := func(name string, f engine.VerifyFunc, want bool) {
		t.Helper()
		if applied, _, err := f(ctx); err != nil || applied != want {
			t.Fatalf("%s: applied = %v err = %v, want %v", name, applied, err, want)
		}
	}
	ok("create", v.CreateFunction(target, ""), true)
	ok("code", v.UpdateCode(target, codeOf(t, e)), true)
	ok("code (other)", v.UpdateCode(target, "nope"), false)
	ok("reserved", v.ReservedConcurrency(target, aws.Int32(7)), true)
	ok("tags", v.Tags(target, map[string]string{"team": "platform"}, nil), true)
	ok("alias", v.UpdateAlias(target, map[string]float64{aws.ToString(pub.Version): 1}), true)
	ok("publish (new version since 'before')", v.PublishVersion(target, nil), true)
	ok("publish (nothing new)", v.PublishVersion(target, []string{aws.ToString(pub.Version)}), false)
	ok("delete (still there)", v.DeleteFunction(target), false)
	if _, err := e.lam.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(fnName)}); err != nil {
		t.Fatal(err)
	}
	ok("delete", v.DeleteFunction(target), true)
	ok("create (gone)", v.CreateFunction(target, ""), false)
}

// Verify only reads: a full pass makes no write call.
func TestVerifyNeverWrites(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	writes := []string{"CreateFunction", "DeleteFunction", "UpdateFunctionCode", "UpdateFunctionConfiguration", "PublishVersion",
		"CreateAlias", "UpdateAlias", "PutFunctionConcurrency", "DeleteFunctionConcurrency", "PutProvisionedConcurrencyConfig",
		"DeleteProvisionedConcurrencyConfig", "PutFunctionEventInvokeConfig", "DeleteFunctionEventInvokeConfig", "TagResource", "UntagResource"}
	before := map[string]int{}
	for _, m := range writes {
		before[m] = e.lam.CallCount(m)
	}
	v := e.verifier()
	for _, f := range []engine.VerifyFunc{
		v.CreateFunction(target, ""), v.DeleteFunction(target), v.UpdateCode(target, "x"), v.PublishVersion(target, nil),
		v.ReservedConcurrency(target, nil), v.ProvisionedConcurrency(target, nil), v.AsyncInvoke(target, nil), v.Tags(target, nil, nil),
		v.UpdateAlias(target, map[string]float64{"1": 1}),
	} {
		if _, _, err := f(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range writes {
		if e.lam.CallCount(m) != before[m] {
			t.Fatalf("verify called %s", m)
		}
	}
}

// Rule 5 is the engine's: Guard comes right before the read of AWS, and the
// verifier's read is the only AWS access between the two DynamoDB writes.
func TestGuardRunsBeforeTheVerifyRead(t *testing.T) {
	t.Parallel()
	e := newEnv(t, nil)
	want := codeSHAAfter(t, "v2")
	e.lam.LoseResponse("UpdateFunctionCode", 1)
	read := func(context.Context, string, []observe.Target) (model.Snapshot, error) {
		e.log.add("read")
		return model.Snapshot{Functions: map[string]model.FunctionSnapshot{target.Key: active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = want })}}, nil
	}
	v := engine.NewVerifier(nil, alias, engine.WithObserver(read), engine.WithSettle(0, noSleep))
	_, err := e.engine().Run(t.Context(), engine.Spec{
		Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
		Call:   func(ctx context.Context) (string, error) { e.log.add("aws"); return updateCode(e, "v2")(ctx) },
		Verify: v.UpdateCode(target, want),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, w := e.log.get(), []string{"ddb", "guard", "aws", "ddb", "guard", "read", "ddb"}; !slices.Equal(got, w) {
		t.Fatalf("order = %v, want %v", got, w)
	}
}

// Telemetry belongs to the engine (recovery.step.verify); the verifier adds no
// span of its own, leaks no value, and the indeterminate answer reads as a lost
// response on the verify span.
func TestVerifyTelemetry(t *testing.T) {
	t.Parallel()
	t.Run("applied", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		rec, ctx := telemetrytest.NewRecorder(t)
		s := &scripted{snaps: []model.FunctionSnapshot{active(func(f *model.FunctionSnapshot) {
			f.CodeSHA256, f.Tags = "sha-new", map[string]string{"k": secret}
		})}}
		_, err := e.engine().Run(ctx, engine.Spec{
			Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
			Call:   func(context.Context) (string, error) { return "", context.DeadlineExceeded },
			Verify: s.verifier().UpdateCode(target, "sha-new"),
		})
		if err != nil {
			t.Fatal(err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.status", "CONFIRMED")
		step.RequireAttr(t, "step.already_applied", true)
		v := child(t, rec, step, telemetry.SpanStepVerify)
		v.RequireNoAttr(t, "error.class")
		if got := len(v.EventsNamed(telemetry.EventVerifyAlreadyDone)); got != 1 {
			t.Fatalf("already_applied events = %d", got)
		}
		if got := len(rec.Children(v)); got != 0 {
			t.Fatalf("the verifier opened %d spans of its own", got)
		}
		telemetrytest.AssertNoValue(t, rec, secret)
	})
	t.Run("indeterminate", func(t *testing.T) {
		t.Parallel()
		e := newEnv(t, nil)
		rec, ctx := telemetrytest.NewRecorder(t)
		s := &scripted{snaps: []model.FunctionSnapshot{active(func(f *model.FunctionSnapshot) {
			f.LastUpdateStatus, f.Tags = "InProgress", map[string]string{"k": secret}
		})}}
		_, err := e.engine().Run(ctx, engine.Spec{
			Kind: model.StepUpdateCode, Function: fnName, Desired: "{}",
			Call:   func(context.Context) (string, error) { return "", context.DeadlineExceeded },
			Verify: s.verifier().UpdateCode(target, "sha-new"),
		})
		if !errors.Is(err, engine.ErrIndeterminate) {
			t.Fatalf("err = %v", err)
		}
		step := rec.One(t, telemetry.SpanStep)
		step.RequireAttr(t, "step.status", "UNKNOWN")
		step.RequireError(t, telemetry.ClassLostResponse)
		child(t, rec, step, telemetry.SpanStepVerify).RequireError(t, telemetry.ClassLostResponse)
		if got := telemetry.ClassifyError(engine.ErrIndeterminate); got != telemetry.ClassLostResponse {
			t.Fatalf("class = %q", got)
		}
		telemetrytest.AssertNoValue(t, rec, secret)
	})
}

// I1: the second photo is taken after a settle wait; a change that lands during
// the wait is "applied".
func TestSettleWaitsBetweenPhotosAndSeesALateLanding(t *testing.T) {
	t.Parallel()
	s := &scripted{snaps: []model.FunctionSnapshot{active(nil), active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = "sha-new" })}}
	var waits []time.Duration
	v := engine.NewVerifier(nil, alias, engine.WithObserver(s.observe),
		engine.WithSettle(3*time.Second, func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }))
	applied, _, err := v.UpdateCode(target, "sha-new")(t.Context())
	if err != nil || !applied {
		t.Fatalf("applied = %v err = %v, want applied (it landed during the wait)", applied, err)
	}
	if len(waits) != 1 || waits[0] != 3*time.Second || s.reads != 2 {
		t.Fatalf("waits = %v reads = %d", waits, s.reads)
	}
}

func TestSettleOrderAndOnlyAfterANotAppliedPhoto(t *testing.T) {
	t.Parallel()
	var log []string
	s := &scripted{snaps: []model.FunctionSnapshot{active(nil)}}
	obs := func(ctx context.Context, a string, ts []observe.Target) (model.Snapshot, error) {
		log = append(log, "read")
		return s.observe(ctx, a, ts)
	}
	v := engine.NewVerifier(nil, alias, engine.WithObserver(obs),
		engine.WithSettle(time.Second, func(context.Context, time.Duration) error { log = append(log, "wait"); return nil }),
		engine.WithGuard(func() error { log = append(log, "guard"); return nil }))
	if applied, _, err := v.UpdateCode(target, "sha-new")(t.Context()); err != nil || applied {
		t.Fatalf("applied = %v err = %v", applied, err)
	}
	if want := []string{"read", "wait", "guard", "read"}; !slices.Equal(log, want) {
		t.Fatalf("order = %v, want %v", log, want)
	}
	// Applied on the first photo, or pending: no wait, no guard, one read.
	for name, snap := range map[string]model.FunctionSnapshot{
		"applied": active(func(f *model.FunctionSnapshot) { f.CodeSHA256 = "sha-new" }),
		"pending": active(func(f *model.FunctionSnapshot) { f.LastUpdateStatus = "InProgress" }),
	} {
		log = nil
		s = &scripted{snaps: []model.FunctionSnapshot{snap}}
		_, _, _ = v.UpdateCode(target, "sha-new")(t.Context())
		if !slices.Equal(log, []string{"read"}) {
			t.Fatalf("%s: log = %v, want a single read", name, log)
		}
	}
}

// I2: a guard that refuses before the second photo is indeterminate and no
// extra read is made.
func TestGuardRefusalBeforeTheSecondPhotoIsIndeterminate(t *testing.T) {
	t.Parallel()
	s := &scripted{snaps: []model.FunctionSnapshot{active(nil)}}
	refused := errors.New("lease too short")
	v := engine.NewVerifier(nil, alias, engine.WithObserver(s.observe), engine.WithSettle(0, noSleep),
		engine.WithGuard(func() error { return refused }))
	applied, _, err := v.UpdateCode(target, "sha-new")(t.Context())
	if applied || !errors.Is(err, engine.ErrIndeterminate) || !errors.Is(err, refused) {
		t.Fatalf("applied = %v err = %v", applied, err)
	}
	if s.reads != 1 {
		t.Fatalf("reads = %d, want 1 (no read after the guard refused)", s.reads)
	}
}

// Cancellation during the settle: indeterminate wrapping the context error, no
// second photo, and no blocking for the whole settle. Uses the default sleep and
// the default settle (2 s): a 50 ms context must end it long before.
func TestCancelDuringSettleIsIndeterminateAndTakesNoSecondPhoto(t *testing.T) {
	t.Parallel()
	if engine.DefaultSettle != 2*time.Second {
		t.Fatalf("DefaultSettle = %v, want 2s", engine.DefaultSettle)
	}
	s := &scripted{snaps: []model.FunctionSnapshot{active(nil)}}
	v := engine.NewVerifier(nil, alias, engine.WithObserver(s.observe)) // default settle and sleep
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	applied, _, err := v.UpdateCode(target, "sha-new")(ctx)
	if applied || !errors.Is(err, engine.ErrIndeterminate) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("applied = %v err = %v", applied, err)
	}
	if s.reads != 1 || time.Since(start) > time.Second {
		t.Fatalf("reads = %d after %v", s.reads, time.Since(start))
	}
}

// A nil sleep in WithSettle keeps the real one: it really waits.
func TestNilSleepKeepsTheRealWait(t *testing.T) {
	t.Parallel()
	s := &scripted{snaps: []model.FunctionSnapshot{active(nil)}}
	v := engine.NewVerifier(nil, alias, engine.WithObserver(s.observe), engine.WithSettle(30*time.Millisecond, nil))
	start := time.Now()
	if _, _, err := v.UpdateCode(target, "sha-new")(t.Context()); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 30*time.Millisecond {
		t.Fatalf("waited %v, want at least 30ms", time.Since(start))
	}
}
