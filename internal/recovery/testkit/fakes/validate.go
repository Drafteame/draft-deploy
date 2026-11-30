package fakes

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"
)

// validationError is the error Lambda returns, with HTTP 400, when a request
// parameter fails the API's input validation. The Lambda SDK has no typed
// exception for it: the real client surfaces a smithy.GenericAPIError with the
// code "ValidationException".
func validationError(msg string) error {
	return &smithy.GenericAPIError{Code: "ValidationException", Message: msg, Fault: smithy.FaultClient}
}

// envKeyRE is the pattern AWS enforces on the keys of an environment (seen in
// the T0 parity run, us-east-2): a letter followed by at least one letter,
// digit or underscore, so a one-character key such as "A" is rejected.
var envKeyRE = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]+$`)

// checkEnvironment mirrors the validation of environment.variables keys.
func checkEnvironment(vars map[string]string) error {
	for k := range vars {
		if !envKeyRE.MatchString(k) {
			return validationError("1 validation error detected: Value at 'environment.variables' failed to satisfy constraint: Map keys must satisfy constraint: [Member must satisfy regular expression pattern: [a-zA-Z]([a-zA-Z0-9_])+]")
		}
	}
	return nil
}

// Input validation of the Lambda API. Every case returns a ValidationException
// (HTTP 400 on AWS, see validationError) before anything is looked up or changed.
//
// What the T0 run (run 19bf12f0) CONFIRMED: the HTTP status 400 for a
// MemorySize, a Timeout, a Runtime, a function name, a role and a negative
// reserved concurrency out of range and an alias routing weight over 1; the
// exact message and pattern for the environment keys and for the function name
// pattern of GetFunction; the ValidationException code for those two. The code
// ValidationException and the messages of the others come from the API
// documentation and are NOT confirmed by the log.

const (
	minMemory, maxMemory   = 128, 10240
	minTimeout, maxTimeout = 1, 900
)

var (
	// createNameRE is the plain function name CreateFunction accepts.
	createNameRE = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)
	// lookupNameRE is the pattern the T0 log shows for GetFunction: an ARN is
	// checked by the caller; a name may carry the "function:" prefix and a
	// qualifier.
	lookupNameRE = regexp.MustCompile(`^(function:)?[a-zA-Z0-9-_.]+(:(\$LATEST(\.PUBLISHED)?|[a-zA-Z0-9-_]+))?$`)
	// roleRE is deliberately looser than the pattern of the API documentation
	// (which asks for a 12-digit account): the T0 log only confirms that "not-an-arn"
	// is a 400, and the fixtures of other tests use short account ids. It accepts
	// any IAM role ARN shape.
	roleRE   = regexp.MustCompile(`^arn:(aws[a-zA-Z-]*)?:iam::\d+:role/?[a-zA-Z_0-9+=,.@\-_/]+$`)
	runtimes = func() map[string]bool {
		m := map[string]bool{}
		for _, r := range types.Runtime("").Values() {
			m[string(r)] = true
		}
		return m
	}()
)

func rangeError(field string, v int64, op string, bound int) error {
	return validationError(fmt.Sprintf("1 validation error detected: Value '%d' at '%s' failed to satisfy constraint: Member must have value %s than or equal to %d", v, field, op, bound))
}

func patternError(v, field, pattern string) error {
	return validationError(fmt.Sprintf("1 validation error detected: Value '%s' at '%s' failed to satisfy constraint: Member must satisfy regular expression pattern: %s", v, field, pattern))
}

func checkMemory(p *int32) error {
	if p == nil {
		return nil
	}
	switch v := int64(*p); {
	case v < minMemory:
		return rangeError("memorySize", v, "greater", minMemory)
	case v > maxMemory:
		return rangeError("memorySize", v, "less", maxMemory)
	}
	return nil
}

func checkTimeout(p *int32) error {
	if p == nil {
		return nil
	}
	switch v := int64(*p); {
	case v < minTimeout:
		return rangeError("timeout", v, "greater", minTimeout)
	case v > maxTimeout:
		return rangeError("timeout", v, "less", maxTimeout)
	}
	return nil
}

func checkRuntime(r types.Runtime) error {
	if r != "" && !runtimes[string(r)] {
		return validationError(fmt.Sprintf("1 validation error detected: Value '%s' at 'runtime' failed to satisfy constraint: Member must satisfy enum value set", r))
	}
	return nil
}

func checkRole(p *string) error {
	if p != nil && *p != "" && !roleRE.MatchString(*p) {
		return patternError(*p, "role", `arn:(aws[a-zA-Z-]*)?:iam::\d{12}:role/?[a-zA-Z_0-9+=,.@\-_/]+`)
	}
	return nil
}

func checkCreateName(name string) error {
	if !createNameRE.MatchString(name) {
		return patternError(name, "functionName", `(arn:(aws[a-zA-Z-]*)?:lambda:)?([a-z]{2}(-gov)?-[a-z]+-\d{1}:)?(\d{12}:)?(function:)?([a-zA-Z0-9-_]+)(:(\$LATEST|[a-zA-Z0-9-_]+))?`)
	}
	return nil
}

// checkLookupName validates the function name of every call that addresses an
// existing function (T0 log: GetFunction on "...-bad name!" was a 400
// ValidationException). ARNs are accepted as they are.
func checkLookupName(name string) error {
	if strings.HasPrefix(name, "arn:") || lookupNameRE.MatchString(name) {
		return nil
	}
	return patternError(name, "functionName", `(arn:(aws[a-zA-Z-]*)?:lambda:)?((eusc-)?[a-z]{2}((-gov)|(-iso([a-z]?)))?-[a-z]+-\d{1}:)?(\d{12}:)?(function:)?([a-zA-Z0-9-_\.]+)(:(\$LATEST(\.PUBLISHED)?|[a-zA-Z0-9-_]+))?`)
}

func checkReserved(p *int32) error {
	if p != nil && *p < 0 {
		return rangeError("reservedConcurrentExecutions", int64(*p), "greater", 0)
	}
	return nil
}

func checkProvisioned(p *int32) error {
	if p != nil && *p < 1 {
		return rangeError("provisionedConcurrentExecutions", int64(*p), "greater", 1)
	}
	return nil
}

// checkWeights validates alias routing weights, which must be between 0 and 1.
func checkWeights(w map[string]float64) error {
	for v, x := range w {
		if x < 0 || x > 1 {
			return validationError(fmt.Sprintf("1 validation error detected: Value '%v' at 'routingConfig.additionalVersionWeights' failed to satisfy constraint: Map value must satisfy constraint: [Member must have value less than or equal to 1, Member must have value greater than or equal to 0] (version %s)", x, v))
		}
	}
	return nil
}
