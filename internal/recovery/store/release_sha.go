package store

import (
	"fmt"
	"regexp"
)

var releaseSHARe = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidateReleaseSHA checks the commit recorded in model.Op.ReleaseSHA
// (contract-14): 40 lowercase hex characters (SHA-1 repository) or 64 (SHA-256
// repository). Anything else, including the empty string, is ErrInvalidInput.
// The op's SHA is written once, when the OP row is created, and never modified.
func ValidateReleaseSHA(sha string) error {
	if !releaseSHARe.MatchString(sha) {
		return fmt.Errorf("%w: the release SHA must be a commit SHA of 40 (or 64) lowercase hex characters", ErrInvalidInput)
	}
	return nil
}
