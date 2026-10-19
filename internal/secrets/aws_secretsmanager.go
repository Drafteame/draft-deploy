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

func (s *AWSSecretsManager) Get(ctx context.Context, name string) (Secret, error) {
	out, err := s.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: awssdk.String(name)})
	if err != nil {
		// A secret that exists without a value also reads as not found;
		// Sync handles it when Create reports that it exists.
		var notFound *types.ResourceNotFoundException
		if errors.As(err, &notFound) {
			return Secret{}, ErrNotFound
		}
		return Secret{}, err
	}
	values, err := DecodeObject([]byte(awssdk.ToString(out.SecretString)))
	if err != nil {
		return Secret{}, fmt.Errorf("the secret is not a JSON object, so it cannot be merged; update or delete it manually")
	}
	return Secret{Values: values, Version: awssdk.ToString(out.VersionId)}, nil
}

func (s *AWSSecretsManager) Create(ctx context.Context, name string, values map[string]any) error {
	value, err := json.Marshal(values)
	if err != nil {
		return err
	}
	_, err = s.client.CreateSecret(ctx, &secretsmanager.CreateSecretInput{Name: awssdk.String(name), SecretString: awssdk.String(string(value))})
	var exists *types.ResourceExistsException
	if errors.As(err, &exists) {
		return ErrExists
	}
	return err
}

func (s *AWSSecretsManager) Put(ctx context.Context, name string, values map[string]any) (string, error) {
	value, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	out, err := s.client.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{SecretId: awssdk.String(name), SecretString: awssdk.String(string(value))})
	if err != nil {
		return "", err
	}
	return awssdk.ToString(out.VersionId), nil
}
