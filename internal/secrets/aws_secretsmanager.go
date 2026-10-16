package secrets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// AWSSecretsManager is the production Store.
type AWSSecretsManager struct{ client *secretsmanager.Client }

func NewAWSSecretsManager(cfg awssdk.Config) *AWSSecretsManager {
	return &AWSSecretsManager{client: secretsmanager.NewFromConfig(cfg)}
}

func (s *AWSSecretsManager) Get(ctx context.Context, name string) (map[string]any, error) {
	out, err := s.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: awssdk.String(name)})
	if err != nil {
		// A secret that exists without a value also reads as not found;
		// Create handles it.
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(awssdk.ToString(out.SecretString)), &values); err != nil || values == nil {
		return nil, fmt.Errorf("the secret is not a JSON object, so it cannot be merged; update or delete it manually")
	}
	return values, nil
}

func (s *AWSSecretsManager) Create(ctx context.Context, name string, values map[string]any) error {
	value, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = s.client.CreateSecret(ctx, &secretsmanager.CreateSecretInput{Name: awssdk.String(name), SecretString: awssdk.String(string(value))})
	var exists *types.ResourceExistsException
	if errors.As(err, &exists) {
		return s.Put(ctx, name, values)
	}
	return err
}

func (s *AWSSecretsManager) Put(ctx context.Context, name string, values map[string]any) error {
	value, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = s.client.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{SecretId: awssdk.String(name), SecretString: awssdk.String(string(value))})
	return err
}
