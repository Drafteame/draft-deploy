package config

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

func ResolveSSMRefs(ctx context.Context, region string, env map[string]string) (map[string]string, error) {
	var refs []string
	for _, v := range env {
		if strings.HasPrefix(v, "ssm:") {
			refs = append(refs, v)
		}
	}

	if len(refs) == 0 {
		return env, nil
	}

	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("loading AWS config: %w", err)
	}

	client := ssm.NewFromConfig(cfg)
	resolved := make(map[string]string, len(env))

	for k, v := range env {
		if !strings.HasPrefix(v, "ssm:") {
			resolved[k] = v
			continue
		}

		paramName := strings.TrimPrefix(v, "ssm:")

		out, err := client.GetParameter(ctx, &ssm.GetParameterInput{
			Name:           aws.String(paramName),
			WithDecryption: aws.Bool(true),
		})
		if err != nil {
			return nil, fmt.Errorf("resolving SSM parameter %s: %w", paramName, err)
		}

		resolved[k] = aws.ToString(out.Parameter.Value)
	}

	return resolved, nil
}
