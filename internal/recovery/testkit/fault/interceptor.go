//go:build faultinject

package fault

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// Kind is the failure an Injector produces.
type Kind string

// Failure kinds.
const (
	// Throttle fails before reaching the service with ThrottlingException.
	// The call is NOT applied (a safe-to-retry error).
	Throttle Kind = "throttle"
	// Timeout fails before reaching the service with a timeout error. The call is
	// NOT applied, but the caller cannot know that (an ambiguous error).
	Timeout Kind = "timeout"
	// ServerError fails before reaching the service with an HTTP 500. NOT applied.
	ServerError Kind = "5xx"
	// LostResponse applies the call and then returns a timeout error, discarding
	// the real answer.
	LostResponse Kind = "lost_response"
)

// ErrLostResponse is wrapped by the error of a LostResponse failure.
var ErrLostResponse = errors.New("response lost after the call was applied")

// Rule fails calls Call to Call+Times-1 (Times 0 means 1), counted from 1. With
// Op set (a method name such as "UpdateAlias") only calls to that method are
// counted; with Op empty every call through the Injector is.
type Rule struct {
	Op    string
	Call  int
	Times int
	Kind  Kind
}

// Injector decides which calls fail. One Injector can wrap several clients, so a
// rule without Op counts calls across all of them. Safe for concurrent use.
type Injector struct {
	mu     sync.Mutex
	rules  []Rule
	perOp  map[string]int
	total  int
	called []string
}

// NewInjector returns an Injector with the given rules.
func NewInjector(rules ...Rule) *Injector {
	return &Injector{rules: rules, perOp: map[string]int{}}
}

// Add appends a rule.
func (i *Injector) Add(r Rule) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.rules = append(i.rules, r)
}

// Calls returns the method names of every call seen so far, in order.
func (i *Injector) Calls() []string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return append([]string(nil), i.called...)
}

func (i *Injector) decide(op string) (Kind, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.total++
	i.perOp[op]++
	i.called = append(i.called, op)
	for _, r := range i.rules {
		n := i.total
		if r.Op != "" {
			if r.Op != op {
				continue
			}
			n = i.perOp[op]
		}
		times := max(r.Times, 1)
		if n >= r.Call && n < r.Call+times {
			return r.Kind, true
		}
	}
	return "", false
}

// call runs one client call under the injector.
func call[T any](inj *Injector, op string, fn func() (*T, error)) (*T, error) {
	kind, fail := inj.decide(op)
	if !fail {
		return fn()
	}
	switch kind {
	case Throttle:
		return nil, apiError(op, "ThrottlingException", "Rate exceeded", 400, smithy.FaultClient)
	case Timeout:
		return nil, &timeoutError{op: op}
	case ServerError:
		return nil, apiError(op, "InternalServerError", "injected server error", http.StatusInternalServerError, smithy.FaultServer)
	case LostResponse:
		if _, err := fn(); err != nil {
			return nil, err // the call itself failed: nothing was applied, report the real error
		}
		return nil, &timeoutError{op: op, lost: true}
	default:
		panic(fmt.Sprintf("fault: unknown kind %q", kind))
	}
}

func apiError(op, code, msg string, status int, f smithy.ErrorFault) error {
	return &awshttp.ResponseError{
		ResponseError: &smithyhttp.ResponseError{
			Response: &smithyhttp.Response{Response: &http.Response{StatusCode: status, Status: http.StatusText(status)}},
			Err:      &smithy.OperationError{ServiceID: "injected", OperationName: op, Err: &smithy.GenericAPIError{Code: code, Message: msg, Fault: f}},
		},
	}
}

// timeoutError satisfies net.Error with Timeout() true and unwraps to
// os.ErrDeadlineExceeded, like a client-side timeout.
type timeoutError struct {
	op   string
	lost bool
}

func (e *timeoutError) Error() string {
	if e.lost {
		return fmt.Sprintf("%s: injected timeout (response lost)", e.op)
	}
	return fmt.Sprintf("%s: injected timeout", e.op)
}

func (e *timeoutError) Timeout() bool   { return true }
func (e *timeoutError) Temporary() bool { return true }

func (e *timeoutError) Unwrap() []error {
	if e.lost {
		return []error{os.ErrDeadlineExceeded, ErrLostResponse}
	}
	return []error{os.ErrDeadlineExceeded}
}

