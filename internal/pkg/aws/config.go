// Package aws wraps the AWS SDK calls the deployer needs outside of Lambda itself.
package aws

import (
	"context"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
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

	return awsclient.Tune(cfg), nil
}
