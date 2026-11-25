package fakes

import (
	"context"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// InvokeResult is what a handler returns for one synchronous invocation.
// StatusCode defaults to 200 and Payload to "null".
type InvokeResult struct {
	Payload       []byte
	FunctionError string // for example "Unhandled": the function ran and failed
	StatusCode    int32
}

// InvokeHandler plays the function code. version is the version that was
// executed ("$LATEST" or a number). An error is an invocation error (the call
// itself fails, for example a timeout), not a function error.
type InvokeHandler func(version string, payload []byte) (InvokeResult, error)

// Invocation records one call to Invoke.
type Invocation struct {
	Qualifier string // as requested; empty when none
	Version   string // as resolved
	Type      types.InvocationType
	Payload   []byte
}

type handlerKey struct{ fn, qualifier string }

// SetInvokeHandler sets the handler for a function. The qualifier is what the
// caller passes to Invoke (an alias or version) or "" for the function default.
// Lookup order on Invoke: the requested qualifier, then the resolved version,
// then the default; with no handler the response is 200 with payload "null".
func (l *Lambda) SetInvokeHandler(fnName, qualifier string, h InvokeHandler) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.handlers[handlerKey{baseName(fnName), qualifier}] = h
}

// SetRoller sets the source of the roll in [0,1) that Invoke uses to pick a
// version when the qualifier is an alias with weights (see RouteInvocation).
// The default always returns 0.999, which selects the primary version.
func (l *Lambda) SetRoller(r func() float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.roller = r
}

// Invocations returns the recorded invocations of a function, oldest first.
func (l *Lambda) Invocations(fnName string) []Invocation {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Invocation(nil), l.invocations[baseName(fnName)]...)
}

func (f *function) route(q string, roll float64) string {
	a := f.aliases[q]
	keys := make([]string, 0, len(a.weights))
	for v := range a.weights {
		keys = append(keys, v)
	}
	sort.Strings(keys)
	acc := 0.0
	for _, v := range keys {
		acc += a.weights[v]
		if roll < acc {
			return v
		}
	}
	return a.version
}

// Invoke implements awsapi.LambdaInvoker. An alias qualifier is resolved with
// the alias weights and the roller. DryRun returns 204 and Event returns 202
// without running the handler (both are still recorded). RejectNext and
// LoseResponse work on "Invoke"; a lost response means the handler did run.
func (l *Lambda) Invoke(_ context.Context, in *lambda.InvokeInput, _ ...func(*lambda.Options)) (*lambda.InvokeOutput, error) {
	l.mu.Lock()
	if err := l.begin("Invoke"); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	name := baseName(aws.ToString(in.FunctionName))
	f, err := l.fn(name)
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	q := aws.ToString(in.Qualifier)
	resolved := q
	if _, isAlias := f.aliases[q]; isAlias {
		resolved = f.route(q, l.roller())
	}
	cfg, err := f.resolve(resolved)
	if err != nil {
		l.mu.Unlock()
		return nil, err
	}
	ver := aws.ToString(cfg.Version)
	l.invocations[name] = append(l.invocations[name], Invocation{Qualifier: q, Version: ver, Type: in.InvocationType, Payload: in.Payload})
	h := l.handlers[handlerKey{name, q}]
	if h == nil {
		h = l.handlers[handlerKey{name, ver}]
	}
	if h == nil {
		h = l.handlers[handlerKey{name, ""}]
	}
	l.mu.Unlock()

	out := &lambda.InvokeOutput{StatusCode: 200, Payload: []byte("null"), ExecutedVersion: aws.String(ver)}
	switch in.InvocationType {
	case types.InvocationTypeDryRun:
		out.StatusCode, out.Payload = 204, nil
	case types.InvocationTypeEvent:
		out.StatusCode, out.Payload = 202, nil
	default:
		if h != nil {
			// The handler runs without the lock so it may call the fake.
			res, herr := h(ver, in.Payload)
			if herr != nil {
				return nil, herr
			}
			if res.StatusCode != 0 {
				out.StatusCode = res.StatusCode
			}
			if res.Payload != nil {
				out.Payload = res.Payload
			}
			if res.FunctionError != "" {
				out.FunctionError = aws.String(res.FunctionError)
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return finish(l, "Invoke", out, nil)
}
