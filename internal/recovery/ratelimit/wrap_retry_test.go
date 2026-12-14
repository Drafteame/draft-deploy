package ratelimit

import (
	"context"
	"net"
	"reflect"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// scripted answers PublishVersion, GetAlias and UpdateAlias from queues; any other method panics.
type scripted struct {
	Full
	errs  map[string][]error
	calls map[string]int
}

func newScripted() *scripted { return &scripted{errs: map[string][]error{}, calls: map[string]int{}} }

func (s *scripted) next(op string) error {
	s.calls[op]++
	if q := s.errs[op]; len(q) > 0 {
		s.errs[op] = q[1:]
		return q[0]
	}
	return nil
}

func (s *scripted) PublishVersion(context.Context, *lambda.PublishVersionInput, ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return &lambda.PublishVersionOutput{}, s.next("PublishVersion")
}

func (s *scripted) UpdateAlias(context.Context, *lambda.UpdateAliasInput, ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return &lambda.UpdateAliasOutput{}, s.next("UpdateAlias")
}

func (s *scripted) CreateFunction(context.Context, *lambda.CreateFunctionInput, ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return &lambda.CreateFunctionOutput{}, s.next("CreateFunction")
}

func (s *scripted) UpdateFunctionConfiguration(context.Context, *lambda.UpdateFunctionConfigurationInput, ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return &lambda.UpdateFunctionConfigurationOutput{}, s.next("UpdateFunctionConfiguration")
}

func (s *scripted) GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return &lambda.GetAliasOutput{AliasArn: aws.String("ok")}, s.next("GetAlias")
}

type timeoutErr struct{}

func (timeoutErr) Error() string   { return "i/o timeout" }
func (timeoutErr) Timeout() bool   { return true }
func (timeoutErr) Temporary() bool { return true }

var _ net.Error = timeoutErr{}

// Wrap sends a throttled read again through the gate (the steps client reads with the same budget
// as the reader), with no write retry unless asked for.
func TestWrapRetriesThrottledReads(t *testing.T) {
	l, clk := newLimiter(t, nil)
	in := newScripted()
	in.errs["GetAlias"] = []error{throttleAfter("2"), throttle(), throttle()}
	c := Wrap(l, in, WithReadPolicy(ReadPolicy{Clock: clk}))
	out, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{})
	if err != nil || aws.ToString(out.AliasArn) != "ok" || in.calls["GetAlias"] != 4 {
		t.Fatalf("out %v err %v calls %d, want success on the 4th attempt", out, err, in.calls["GetAlias"])
	}
	if l.Stats().Control.Calls != 4 {
		t.Fatalf("limiter saw %d calls, want 4 (each retry is paced)", l.Stats().Control.Calls)
	}
}

// A write is retried only for a throttle, and only when the caller has no engine above it.
func TestWriteRetryIsOnlyForThrottlesAndOptIn(t *testing.T) {
	l, clk := newLimiter(t, nil)

	in := newScripted()
	in.errs["UpdateAlias"] = []error{throttle()}
	if _, err := Wrap(l, in).UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); !IsThrottle(err) || in.calls["UpdateAlias"] != 1 {
		t.Fatalf("default Wrap must not retry a write: err %v calls %d", err, in.calls["UpdateAlias"])
	}

	in = newScripted()
	in.errs["UpdateAlias"] = []error{throttle(), throttleAfter("1")}
	c := Wrap(l, in, WithWriteRetry(ReadPolicy{Clock: clk}))
	if _, err := c.UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); err != nil || in.calls["UpdateAlias"] != 3 {
		t.Fatalf("a throttled write is sent again with WithWriteRetry: err %v calls %d", err, in.calls["UpdateAlias"])
	}

	// A timeout (the call may have applied) is never sent again: PublishVersion would duplicate a version.
	in = newScripted()
	in.errs["PublishVersion"] = []error{timeoutErr{}}
	c = Wrap(l, in, WithWriteRetry(ReadPolicy{Clock: clk}))
	if _, err := c.PublishVersion(t.Context(), &lambda.PublishVersionInput{}); err == nil || in.calls["PublishVersion"] != 1 {
		t.Fatalf("a timeout on PublishVersion must not produce a second PublishVersion: err %v calls %d", err, in.calls["PublishVersion"])
	}
}

// Every method of the production interface goes through the limiter: a method added to Full and not
// decorated either does not compile (Client must satisfy Full) or is caught here, because the call
// would reach the inner client without the limiter counting it.
func TestEveryMethodOfFullGoesThroughTheLimiter(t *testing.T) {
	typ := reflect.TypeOf((*Full)(nil)).Elem()
	for i := range typ.NumMethod() {
		m := typ.Method(i)
		t.Run(m.Name, func(t *testing.T) {
			l, _ := newLimiter(t, nil)
			c := Wrap(l, &scripted{Full: nil, errs: map[string][]error{}, calls: map[string]int{}})
			total := func() int64 {
				st := l.Stats()
				return int64(st.Control.Calls + st.GetFunction.Calls + st.GetPolicy.Calls)
			}
			before := total()
			func() {
				defer func() { _ = recover() }() // the inner stub has no such method: reaching it panics
				args := []reflect.Value{reflect.ValueOf(t.Context()), reflect.New(m.Type.In(1).Elem())}
				_ = reflect.ValueOf(c).MethodByName(m.Name).Call(args)
			}()
			if ClassOf(m.Name) == ClassUnlimited {
				return // data plane: not paced; the decorator itself is checked below
			}
			if total() != before+1 {
				t.Fatalf("%s did not go through the Limiter", m.Name)
			}
		})
	}
	if _, ok := Wrap(nil, nil).LambdaInvoker.(*invoker); !ok {
		t.Fatal("Invoke is not decorated")
	}
}

// A read that is throttled for good gives up within the waiting cap (the limiter's own pacing aside).
func TestAPersistentReadThrottleEndsWithinTheWaitCap(t *testing.T) {
	l, clk := newLimiter(t, nil)
	in := newScripted()
	for range 50 {
		in.errs["GetAlias"] = append(in.errs["GetAlias"], throttleAfter("30"))
	}
	c := Wrap(l, in, WithReadPolicy(ReadPolicy{Clock: clk, Attempts: 50}))
	before := clk.slept
	_, err := c.GetAlias(t.Context(), &lambda.GetAliasInput{})
	if !IsThrottle(err) {
		t.Fatalf("err = %v, want the throttle that outlived the budget", err)
	}
	if got := clk.slept - before; got > DefaultWaitCap+time.Minute { // + the limiter's own Retry-After holds
		t.Fatalf("slept %s, the cap is %s", got, DefaultWaitCap)
	}
	if in.calls["GetAlias"] >= 50 {
		t.Fatalf("%d attempts: the budget did not stop the retries", in.calls["GetAlias"])
	}
}

func roleError(msg string) error {
	return &types.InvalidParameterValueException{Message: aws.String(msg)}
}

const roleNotAssumable = "The role defined for the function cannot be assumed by Lambda."

// IAM propagation: the repeat has its own bounded policy (6 attempts, about 30 s at most) and is not tied to
// WithWriteRetry, so the engine's client gets it too.
func TestRolePropagationRetryIsBoundedAndNarrow(t *testing.T) {
	l, clk := newLimiter(t, nil)
	rolePolicy := RolePropagationPolicy
	rolePolicy.Clock = clk
	withClock := WithRolePropagationRetry(rolePolicy)
	in := newScripted()
	in.errs["CreateFunction"] = []error{roleError(roleNotAssumable), roleError(roleNotAssumable)}
	c := Wrap(l, in, withClock)
	if _, err := c.CreateFunction(t.Context(), &lambda.CreateFunctionInput{}); err != nil || in.calls["CreateFunction"] != 3 {
		t.Fatalf("err %v calls %d, want success on the 3rd attempt with no WithWriteRetry", err, in.calls["CreateFunction"])
	}

	in = newScripted()
	for range 10 {
		in.errs["UpdateFunctionConfiguration"] = append(in.errs["UpdateFunctionConfiguration"], roleError(roleNotAssumable))
	}
	clk.slept = 0
	c = Wrap(l, in, withClock)
	_, err := c.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{})
	if !IsRolePropagation(err) || in.calls["UpdateFunctionConfiguration"] != 6 {
		t.Fatalf("err %v calls %d, want the role error after 6 attempts", err, in.calls["UpdateFunctionConfiguration"])
	}
	if clk.slept > 30*time.Second || clk.slept < 5*time.Second {
		t.Fatalf("waited %v in all, want between 5 s and 30 s", clk.slept)
	}

	in = newScripted()
	in.errs["CreateFunction"] = []error{roleError("Handler is too long.")}
	if _, err := Wrap(l, in, withClock).CreateFunction(t.Context(), &lambda.CreateFunctionInput{}); err == nil || in.calls["CreateFunction"] != 1 {
		t.Fatalf("another invalid parameter must not be retried: err %v calls %d", err, in.calls["CreateFunction"])
	}

	// The same message on another operation is not a propagation problem of a function.
	in = newScripted()
	in.errs["UpdateAlias"] = []error{roleError(roleNotAssumable)}
	if _, err := Wrap(l, in, withClock).UpdateAlias(t.Context(), &lambda.UpdateAliasInput{}); err == nil || in.calls["UpdateAlias"] != 1 {
		t.Fatalf("UpdateAlias must not be retried for the role: err %v calls %d", err, in.calls["UpdateAlias"])
	}
}
