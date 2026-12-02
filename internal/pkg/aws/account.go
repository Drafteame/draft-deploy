package aws

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
)

// GetAccountID returns the account ID of the caller's credentials.
func GetAccountID(ctx context.Context, cfg awssdk.Config) (string, error) {
	out, err := awsclient.STS(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", fmt.Errorf("getting AWS account ID: %w", err)
	}

	return awssdk.ToString(out.Account), nil
}
