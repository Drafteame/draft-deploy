package aws

import (
	"context"
	"fmt"
	"strings"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

const ssmPrefix = "ssm:"

// ResolveSSMRefs replaces every "ssm:<name>" value in env with the decrypted
// parameter value. Values without the prefix are returned unchanged.
func ResolveSSMRefs(ctx context.Context, cfg awssdk.Config, env map[string]string) (map[string]string, error) {
	hasRefs := false
	for _, v := range env {
		if strings.HasPrefix(v, ssmPrefix) {
			hasRefs = true
			break
		}
	}

	if !hasRefs {
		return env, nil
	}

	client := ssm.NewFromConfig(cfg)
	resolved := make(map[string]string, len(env))

	for k, v := range env {
		if !strings.HasPrefix(v, ssmPrefix) {
			resolved[k] = v
			continue
		}

		paramName := strings.TrimPrefix(v, ssmPrefix)

		out, err := client.GetParameter(ctx, &ssm.GetParameterInput{
			Name:           awssdk.String(paramName),
			WithDecryption: awssdk.Bool(true),
		})
		if err != nil {
			return nil, fmt.Errorf("resolving SSM parameter %s: %w", paramName, err)
		}

		resolved[k] = awssdk.ToString(out.Parameter.Value)
	}

	return resolved, nil
}
