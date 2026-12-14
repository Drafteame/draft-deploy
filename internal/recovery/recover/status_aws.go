package recover

import (
	"context"
	"fmt"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	pkgaws "github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

// StatusAWS is the production ClientFactory of the commands that only read or
// close state (status, cancel). It builds the SDK clients from the default
// credentials chain (or a profile) and resolves the account and region that
// form the partition key. It is the only place of R6 that creates AWS clients,
// and tests never call it: they inject fakes through the command's variable.
type StatusAWS struct {
	Profile string
	cfg     *awssdk.Config
}

func (f *StatusAWS) config(ctx context.Context) (awssdk.Config, error) {
	if f.cfg != nil {
		return *f.cfg, nil
	}
	cfg, err := pkgaws.LoadConfig(ctx, f.Profile)
	if err != nil {
		return awssdk.Config{}, err
	}
	f.cfg = &cfg
	return cfg, nil
}

// NewDynamoDB implements recovery.ClientFactory.
func (f *StatusAWS) NewDynamoDB(ctx context.Context) (awsapi.DynamoDB, error) {
	cfg, err := f.config(ctx)
	if err != nil {
		return nil, err
	}
	return awsclient.DynamoDB(cfg), nil
}

// NewS3 implements recovery.ClientFactory.
func (f *StatusAWS) NewS3(ctx context.Context) (awsapi.S3, error) {
	cfg, err := f.config(ctx)
	if err != nil {
		return nil, err
	}
	return awsclient.S3(cfg), nil
}

// NewCloudFormation builds the CloudFormation client (`exit`).
func (f *StatusAWS) NewCloudFormation(ctx context.Context) (awsapi.CloudFormation, error) {
	cfg, err := f.config(ctx)
	if err != nil {
		return nil, err
	}
	return awsclient.CloudFormation(cfg), nil
}

// Identity returns the account and region of the credentials.
func (f *StatusAWS) Identity(ctx context.Context) (account, region string, err error) {
	cfg, err := f.config(ctx)
	if err != nil {
		return "", "", err
	}
	account, err = pkgaws.GetAccountID(ctx, cfg)
	if err != nil {
		return "", "", fmt.Errorf("resolving account: %w", err)
	}
	return account, cfg.Region, nil
}
