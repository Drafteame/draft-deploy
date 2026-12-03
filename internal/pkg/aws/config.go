// Package aws wraps the AWS SDK calls the deployer needs outside of Lambda itself.
package aws

import (
	"context"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"go.opentelemetry.io/contrib/instrumentation/github.com/aws/aws-sdk-go-v2/otelaws"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/pkg/otel"
	"github.com/Drafteame/draft-deploy/internal/pkg/spanstat"
)

// LoadConfig loads the SDK config once for the whole run. An empty profile
// falls back to AWS_PROFILE and the default credentials chain.
func LoadConfig(ctx context.Context, profile string) (awssdk.Config, error) {
	var opts []func(*config.LoadOptions) error

	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	}

	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return awssdk.Config{}, fmt.Errorf("loading AWS config: %w", err)
	}

	if cfg.Region == "" {
		return awssdk.Config{}, errors.New("AWS region not set: configure it in the profile or AWS_REGION")
	}

	// By default the calls are counted into the span that owns them (aws.calls,
	// aws.retries, aws.throttles) and make no span of their own. With
	// DRAFT_DEPLOY_OTEL_DETAIL=full each API call is also a client span
	// (Lambda.UpdateFunctionCode, Lambda.PublishVersion, ...), nested under
	// whatever span is in ctx.
	if otel.Enabled() {
		otel.AppendCountingMiddlewares(&cfg.APIOptions)
		if spanstat.Full() {
			otelaws.AppendMiddlewares(&cfg.APIOptions)
		}
	}

	return awsclient.Tune(cfg), nil
}
