package fakes

import (
	"regexp"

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
