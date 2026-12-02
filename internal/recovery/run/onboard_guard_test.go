package run

// ensureLive calls Lease.Guard (rule 5) immediately before each mutating call: an onboarding whose
// reservation was lost (expired, or taken over by another owner) before PublishVersion sends no Lambda
// mutation at all, and one lost before CreateAlias sends no CreateAlias. Nothing is written to STATE
// (no OP#op-0, no release), and the error says the lease is gone.

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
)

// loseLeaseLambda runs lose() right AFTER the named read/write answered, which is the last thing that
// happens before the guard of the next mutating call.
type loseLeaseLambda struct {
	awsapi.Lambda
	after string // "GetFunction" or "PublishVersion"
	lose  func()
}

func (l *loseLeaseLambda) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, o...)
	if l.after == "GetFunction" && err == nil {
		l.lose()
	}
	return out, err
}

func (l *loseLeaseLambda) PublishVersion(ctx context.Context, in *lambda.PublishVersionInput, o ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	out, err := l.Lambda.PublishVersion(ctx, in, o...)
	if l.after == "PublishVersion" && err == nil {
		l.lose()
	}
	return out, err
}

func TestOnboardingThatLostItsLeaseSendsNoMutation(t *testing.T) {
	for _, after := range []string{"GetFunction", "PublishVersion"} { // the call before PublishVersion / before CreateAlias
		for _, mode := range []string{"expired", "taken over"} {
			t.Run("lost before "+map[string]string{"GetFunction": "PublishVersion", "PublishVersion": "CreateAlias"}[after]+": "+mode, func(t *testing.T) {
				e := newOnbEnv(t, "fn-a")
				now := onbNow
				var err error
				if e.store, err = store.New(e.ddb, onbTable, store.WithClock(func() time.Time { return now })); err != nil {
					t.Fatal(err)
				}
				fired := false
				lose := func() {
					if _, gerr := e.store.GetState(t.Context(), onbPK); gerr != nil || fired {
						return // the stack checks also read functions, before the reservation exists
					}
					fired = true
					now = now.Add(store.LeaseDuration + time.Minute) // the reservation is expired
					if mode == "taken over" {
						if _, terr := e.store.TakeOver(t.Context(), onbPK, store.Owner{Name: "other/1/x", RunID: "999/1"}); terr != nil {
							t.Errorf("takeover: %v", terr)
						}
					}
				}
				setupWrites := e.lambdaWrites()
				d := e.deps()
				d.Lambda = &loseLeaseLambda{Lambda: e.lam, after: after, lose: lose}

				res, err := Onboard(t.Context(), d, e.input("exec-1"))

				if !fired {
					t.Fatal("the lease was never lost: the test proves nothing")
				}
				if err == nil || res.Onboarded {
					t.Fatalf("Onboard = %+v, %v: a lost lease must fail the onboarding", res, err)
				}
				if !errors.Is(err, store.ErrLeaseLost) && !errors.Is(err, store.ErrLeaseExpired) {
					t.Fatalf("err = %v, want a lost or expired lease", err)
				}
				if n := e.lam.CallCount("CreateAlias"); n != 0 {
					t.Fatalf("CreateAlias was sent %d times with the lease lost", n)
				}
				wantPublish := map[string]int{"GetFunction": 0, "PublishVersion": 1}[after]
				if n := e.lam.CallCount("PublishVersion"); n != wantPublish {
					t.Fatalf("PublishVersion calls = %d, want %d", n, wantPublish)
				}
				if after == "GetFunction" && e.lambdaWrites() != setupWrites {
					t.Fatalf("%d Lambda mutations sent with the lease lost, want 0", e.lambdaWrites()-setupWrites)
				}
				if _, gerr := e.store.GetOp(t.Context(), onbPK, store.OnboardOpID); !errors.Is(gerr, store.ErrNotFound) {
					t.Fatalf("OP#op-0 exists or cannot be read (%v): nothing may be written after the lease is lost", gerr)
				}
				st, _ := e.store.GetState(t.Context(), onbPK)
				if st.Generation != 0 || st.Availability == model.AvailabilityAvailable || st.BaselineRef != "" {
					t.Fatalf("STATE = %+v: the onboarding must not have been closed", st)
				}
			})
		}
	}
}

// onbFlakyGet fails the reads of the STATE (GetItem) once armed.
type onbFlakyGet struct {
	awsapi.DynamoDB
	armed atomic.Bool
}

func (f *onbFlakyGet) GetItem(ctx context.Context, in *dynamodb.GetItemInput, o ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	if f.armed.Load() {
		return nil, errors.New("dynamodb: the read timed out")
	}
	return f.DynamoDB.GetItem(ctx, in, o...)
}

// onbRequireReserved checks what a refused onboarding leaves: the reservation as it was (BUSY under its
// owner at epoch 1) and no OP#op-0, with no Lambda mutation sent.
func (e *onbEnv) onbRequireReserved(t *testing.T, st *store.Store, owner string) {
	t.Helper()
	got, err := st.GetState(t.Context(), onbPK)
	if err != nil {
		t.Fatal(err)
	}
	if got.Availability != model.AvailabilityBusy || got.ActiveOperationID != store.OnboardOpID || got.LeaseEpoch != 1 || !strings.HasSuffix(got.LeaseOwner, owner) || got.Generation != 0 || got.BaselineRef != "" {
		t.Fatalf("STATE = %+v, want the reservation of %s as it was (BUSY, op-0, epoch 1, generation 0, no baseline)", got, owner)
	}
	if _, gerr := st.GetOp(t.Context(), onbPK, store.OnboardOpID); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("OP#op-0 exists or cannot be read (%v)", gerr)
	}
}

// The reservation guard is strict: with LESS than store.StopWritingUnder (30s) left the onboarding sends no
// mutation and fails safe with ErrLeaseTooShort (the reservation stays for resume/takeover), and with exactly
// 30s left (or more) it goes through. The guard reads the clock at the call, so the clock is moved right
// after GetFunction answered, the last thing that happens before PublishVersion.
func TestOnboardingReservationGuardMinimumLeaseIsStrict(t *testing.T) {
	for _, tc := range []struct {
		name  string
		left  time.Duration // what is left of the reservation when the guard runs
		allow bool
	}{
		{"29.999s left is too short", store.StopWritingUnder - time.Millisecond, false},
		{"10s left is too short", 10 * time.Second, false},
		{"exactly 30s left passes", store.StopWritingUnder, true},
		{"30.001s left passes", store.StopWritingUnder + time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newOnbEnv(t, "fn-a")
			now := onbNow
			var err error
			if e.store, err = store.New(e.ddb, onbTable, store.WithClock(func() time.Time { return now })); err != nil {
				t.Fatal(err)
			}
			fired := false
			lose := func() {
				if _, gerr := e.store.GetState(t.Context(), onbPK); gerr != nil || fired {
					return // the stack checks also read functions, before the reservation exists
				}
				fired = true
				now = now.Add(store.LeaseDuration - tc.left)
			}
			d := e.deps()
			d.Lambda = &loseLeaseLambda{Lambda: e.lam, after: "GetFunction", lose: lose}

			res, err := Onboard(t.Context(), d, e.input("exec-1"))

			if !fired {
				t.Fatal("the clock never moved: the test proves nothing")
			}
			if tc.allow {
				if err != nil || !res.Onboarded {
					t.Fatalf("Onboard = %+v, %v: %s of the lease is the minimum to write and must pass", res, err, store.StopWritingUnder)
				}
				return
			}
			if !errors.Is(err, store.ErrLeaseTooShort) || res.Onboarded {
				t.Fatalf("Onboard = %+v, %v, want ErrLeaseTooShort", res, err)
			}
			if n := e.lam.CallCount("PublishVersion") + e.lam.CallCount("CreateAlias"); n != 0 {
				t.Fatalf("%d Lambda mutation(s) sent with less than %s left", n, store.StopWritingUnder)
			}
			e.onbRequireReserved(t, e.store, "exec-1")
		})
	}
}

// A STATE that cannot be read is not a lease that can be trusted: the guard refuses, nothing is sent to
// Lambda, and the reservation stays as it was for resume/takeover (no OP#op-0, no release).
func TestOnboardingThatCannotReadItsReservationSendsNoMutation(t *testing.T) {
	e := newOnbEnv(t, "fn-a")
	flaky := &onbFlakyGet{DynamoDB: e.ddb}
	reading, err := store.New(e.ddb, onbTable, store.WithClock(func() time.Time { return onbNow }))
	if err != nil {
		t.Fatal(err)
	}
	if e.store, err = store.New(flaky, onbTable, store.WithClock(func() time.Time { return onbNow })); err != nil {
		t.Fatal(err)
	}
	fired := false
	lose := func() {
		if _, gerr := reading.GetState(t.Context(), onbPK); gerr != nil || fired {
			return // before the reservation exists
		}
		fired = true
		flaky.armed.Store(true)
	}
	d := e.deps()
	d.Lambda = &loseLeaseLambda{Lambda: e.lam, after: "GetFunction", lose: lose}

	res, err := Onboard(t.Context(), d, e.input("exec-1"))

	if !fired {
		t.Fatal("the read never failed: the test proves nothing")
	}
	if err == nil || res.Onboarded || !errors.Is(err, store.ErrLeaseExpired) {
		t.Fatalf("Onboard = %+v, %v, want a refusal (the reservation could not be read)", res, err)
	}
	if n := e.lam.CallCount("PublishVersion") + e.lam.CallCount("CreateAlias"); n != 0 {
		t.Fatalf("%d Lambda mutation(s) sent with a reservation that could not be read", n)
	}
	e.onbRequireReserved(t, reading, "exec-1")
}

// The resumed onboarding has the same guard as any other write, Lease.Guard (rule 5): a clock that moves
// past the new lease right after GetFunction answered makes the resume fail with the lease expired and
// sends no PublishVersion. The renewer is held (its sleep never returns) so that nothing renews the lease
// behind the test's back.
func TestResumedOnboardingGuardRefusesAnExpiredLease(t *testing.T) {
	e := newEnv(t)
	e.serverlessFn("a", "code-a")
	h := e.uploadPkg(nil, pkgFn{key: "a", code: "code-a"})
	e.onboardingDiedAfter(t, 0)
	fired := false
	d := e.execDeps()
	d.Sleep = func(ctx context.Context, _ time.Duration) error { <-ctx.Done(); return ctx.Err() }
	d.Clients.Lambda = &afterGetFunction{Lambda: d.Clients.Lambda, then: func() {
		if st := e.state(t); !fired && st.LeaseEpoch == 2 { // after the takeover of the resume
			fired = true
			e.clk.Advance(store.LeaseDuration + time.Minute)
		}
	}}
	in, _ := e.resumeInput(t, h)
	published := e.lam.CallCount("PublishVersion")

	rep, err := Resume(t.Context(), d, in)

	if !fired {
		t.Fatal("the clock never moved after the takeover: the test proves nothing")
	}
	if !errors.Is(err, store.ErrLeaseExpired) {
		t.Fatalf("Resume = %+v, %v, want the lease expired", rep, err)
	}
	if n := e.lam.CallCount("PublishVersion") - published; n != 0 {
		t.Fatalf("PublishVersion was sent %d time(s) by a resume whose lease expired", n)
	}
	if _, gerr := e.store.GetOp(t.Context(), rPK, store.OnboardOpID); !errors.Is(gerr, store.ErrNotFound) {
		t.Fatalf("OP#op-0 exists or cannot be read (%v)", gerr)
	}
}

// afterGetFunction runs then right after every GetFunction answered.
type afterGetFunction struct {
	awsapi.Lambda
	then func()
}

func (l *afterGetFunction) GetFunction(ctx context.Context, in *lambda.GetFunctionInput, o ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	out, err := l.Lambda.GetFunction(ctx, in, o...)
	if err == nil {
		l.then()
	}
	return out, err
}
