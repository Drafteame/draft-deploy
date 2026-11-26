package run

// ensureLive calls Lease.Guard (rule 5) immediately before each mutating call: an onboarding whose
// reservation was lost (expired, or taken over by another owner) before PublishVersion sends no Lambda
// mutation at all, and one lost before CreateAlias sends no CreateAlias. Nothing is written to STATE
// (no OP#op-0, no release), and the error says the lease is gone.

import (
	"context"
	"errors"
	"testing"
	"time"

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
