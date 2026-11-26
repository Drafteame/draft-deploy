// Package recovery holds the opt-in switch of the recoverable deploy mode.
//
// The mode only runs when both a state table and a package bucket are
// configured. Without them `deploy` behaves exactly as it did before the
// recovery work: no DynamoDB or S3 client is ever created.
package recovery

import (
	"context"
	"errors"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
)

// Environment variables that activate the recoverable mode.
const (
	EnvStateTable    = "DRAFT_DEPLOY_STATE_TABLE"
	EnvPackageBucket = "DRAFT_DEPLOY_PACKAGE_BUCKET"
	// EnvRequestID carries the stable id of a deploy request: the same value on
	// a CI re-run makes the re-run resume the same operation (S3).
	EnvRequestID = "DRAFT_DEPLOY_REQUEST_ID"
)

// ErrNotImplemented is returned by the recovery command stubs until their
// owning task fills them in.
var ErrNotImplemented = errors.New("not implemented")

// ErrIncompleteConfig is returned when only one of the two required settings
// is present. Half-configured is never treated as "off": it fails loudly.
var ErrIncompleteConfig = errors.New("recoverable mode needs both a state table and a package bucket")

// Config selects the recoverable mode.
type Config struct {
	StateTable    string
	PackageBucket string
	RequestID     string
}

// Flags is bound to the root persistent flags --state-table and --package-bucket.
var Flags Config

// Enabled reports whether the recoverable mode is configured.
func (c Config) Enabled() bool {
	return c.StateTable != "" && c.PackageBucket != ""
}

// Resolve merges flag values with the environment; a non-empty flag wins.
func Resolve(flags Config, getenv func(string) string) (Config, error) {
	cfg := Config{
		StateTable:    strings.TrimSpace(flags.StateTable),
		PackageBucket: strings.TrimSpace(flags.PackageBucket),
	}
	if cfg.StateTable == "" {
		cfg.StateTable = strings.TrimSpace(getenv(EnvStateTable))
	}
	if cfg.PackageBucket == "" {
		cfg.PackageBucket = strings.TrimSpace(getenv(EnvPackageBucket))
	}
	if (cfg.StateTable == "") != (cfg.PackageBucket == "") {
		return Config{}, fmt.Errorf("%w (state table %q, package bucket %q)", ErrIncompleteConfig, cfg.StateTable, cfg.PackageBucket)
	}
	return cfg, nil
}

// ResolveBucket returns the package bucket from the flag or the environment
// (the flag wins), without requiring a state table. It is for commands that
// only need the bucket, such as `prepare`; unlike Resolve it never fails on a
// half-configured pair and does not decide whether the recoverable mode is on.
func ResolveBucket(flags Config, getenv func(string) string) string {
	if b := strings.TrimSpace(flags.PackageBucket); b != "" {
		return b
	}
	return strings.TrimSpace(getenv(EnvPackageBucket))
}

// ResolveRequestID returns the request id from the flag or the environment (the
// flag wins). Empty means "no id": the caller derives one or refuses, as S3
// defines. Like ResolveBucket it never fails.
func ResolveRequestID(flags Config, getenv func(string) string) string {
	if id := strings.TrimSpace(flags.RequestID); id != "" {
		return id
	}
	return strings.TrimSpace(getenv(EnvRequestID))
}

// ClientFactory builds the AWS clients of the recoverable mode. It is only
// ever called when the mode is enabled.
type ClientFactory interface {
	NewDynamoDB(ctx context.Context) (awsapi.DynamoDB, error)
	NewS3(ctx context.Context) (awsapi.S3, error)
}

// IdentityResolver returns the account and region of the credentials, which
// form the partition key of a service (model.PartitionKey). It is separate from
// ClientFactory so existing factories and fakes keep satisfying ClientFactory.
type IdentityResolver interface {
	Identity(ctx context.Context) (account, region string, err error)
}

// IdentityClientFactory is a ClientFactory that also resolves the identity. The
// commands that act on one service (status, cancel) ask for it; a factory that
// cannot resolve the identity (one that never calls STS) is only a ClientFactory.
type IdentityClientFactory interface {
	ClientFactory
	IdentityResolver
}

// Clients are the AWS clients that exist only in recoverable mode.
type Clients struct {
	DynamoDB awsapi.DynamoDB
	S3       awsapi.S3
}

// Activate returns (nil, nil) without touching the factory when the mode is
// disabled. This is the only way production code obtains DynamoDB or S3
// clients, so a plain deploy can never instantiate them.
func Activate(ctx context.Context, cfg Config, f ClientFactory) (*Clients, error) {
	if !cfg.Enabled() {
		return nil, nil
	}
	ddb, err := f.NewDynamoDB(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating DynamoDB client: %w", err)
	}
	s3c, err := f.NewS3(ctx)
	if err != nil {
		return nil, fmt.Errorf("creating S3 client: %w", err)
	}
	return &Clients{DynamoDB: ddb, S3: s3c}, nil
}

// NewClientFactory returns the production ClientFactory. Every client of the
// recoverable mode is built from the one aws.Config of the run (the one
// internal/pkg/aws.LoadConfig returns), never from a second configuration: that
// config carries the shared HTTP client, retryer, region, credentials and, when
// tracing is on, the otelaws middleware, so recovery calls show up as spans of
// the deploy trace. A new AWS client of the recoverable mode must come from here
// or from the same aws.Config.
func NewClientFactory(cfg awssdk.Config) ClientFactory { return configFactory{cfg: cfg} }

type configFactory struct{ cfg awssdk.Config }

func (f configFactory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) {
	return dynamodb.NewFromConfig(f.cfg), nil
}

func (f configFactory) NewS3(context.Context) (awsapi.S3, error) {
	return s3.NewFromConfig(f.cfg), nil
}
