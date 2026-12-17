package opsapi

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
)

// ErrUnauthenticated: the request carries no valid identity.
var ErrUnauthenticated = errors.New("unauthenticated")

// Principal is the person behind a request, as the identity provider asserts it.
type Principal struct {
	// Subject is the stable id of the person at the identity provider.
	Subject string
	// Email is the company email; it is what the audit records.
	Email string
	// Permissions are the WorkOS permissions of the person (token "permissions"
	// claim), from the catalog of services/admins in the api repo.
	Permissions []string
	// Simulated is true when the identity was NOT verified (SimulatedAuthenticator).
	Simulated bool
}

// Authenticator turns a request into a Principal, or ErrUnauthenticated.
//
// The target implementation trusts only claims already verified by the gateway
// (API Gateway HTTP API JWT authorizer against WorkOS AuthKit, the employee
// identity provider).
// The POC ships only SimulatedAuthenticator.
type Authenticator interface {
	Authenticate(r *http.Request) (Principal, error)
}

// Simulated identity headers. They are only read by SimulatedAuthenticator.
const (
	HeaderSimUser        = "X-Opsapi-Sim-User"
	HeaderSimPermissions = "X-Opsapi-Sim-Permissions"
)

var simEmail = regexp.MustCompile(`^[a-z0-9._+-]+@[a-z0-9.-]+$`)

// SimulatedAuthenticator is INSECURE and exists only for the POC: it believes
// whatever identity the caller writes in X-Opsapi-Sim-User (an email) and
// X-Opsapi-Sim-Permissions (comma separated). Every Principal it returns has
// Simulated set, the audit records it, and the POC server refuses to listen on
// anything but loopback while it is in use.
type SimulatedAuthenticator struct{}

// Authenticate reads the simulated identity headers.
func (SimulatedAuthenticator) Authenticate(r *http.Request) (Principal, error) {
	email := strings.ToLower(strings.TrimSpace(r.Header.Get(HeaderSimUser)))
	if !simEmail.MatchString(email) {
		return Principal{}, ErrUnauthenticated
	}
	var perms []string
	for g := range strings.SplitSeq(r.Header.Get(HeaderSimPermissions), ",") {
		if g = strings.TrimSpace(g); g != "" && !slices.Contains(perms, g) {
			perms = append(perms, g)
		}
	}
	return Principal{Subject: "sim:" + email, Email: email, Permissions: perms, Simulated: true}, nil
}
