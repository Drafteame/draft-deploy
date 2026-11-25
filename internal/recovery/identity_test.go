package recovery_test

import (
	"context"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// An IdentityClientFactory is a ClientFactory (compile-time).
var _ recovery.ClientFactory = recovery.IdentityClientFactory(nil)

type plainFactory struct{}

func (plainFactory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) { return nil, nil }
func (plainFactory) NewS3(context.Context) (awsapi.S3, error)             { return nil, nil }

type identFactory struct{ plainFactory }

func (identFactory) Identity(context.Context) (string, string, error) { return "111", "us-east-1", nil }

// A factory without Identity still is a ClientFactory (nothing breaks); one with
// it is an IdentityClientFactory.
func TestIdentityIsAnOptionalExtensionOfClientFactory(t *testing.T) {
	var _ recovery.ClientFactory = plainFactory{}
	var f recovery.ClientFactory = identFactory{}
	if _, ok := f.(recovery.IdentityClientFactory); !ok {
		t.Fatal("identFactory must be an IdentityClientFactory")
	}
	var p recovery.ClientFactory = plainFactory{}
	if _, ok := p.(recovery.IdentityResolver); ok {
		t.Fatal("plainFactory must not claim an identity")
	}
	acct, region, err := f.(recovery.IdentityResolver).Identity(context.Background())
	if err != nil || acct != "111" || region != "us-east-1" {
		t.Fatalf("identity = %q %q %v", acct, region, err)
	}
}
