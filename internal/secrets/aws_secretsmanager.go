package secrets

import (
	"context"
	"errors"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

// secretsManagerAPI is the subset of the Secrets Manager client the store
// calls.
type secretsManagerAPI interface {
	GetSecretValue(ctx context.Context, params *secretsmanager.GetSecretValueInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error)
	CreateSecret(ctx context.Context, params *secretsmanager.CreateSecretInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.CreateSecretOutput, error)
	PutSecretValue(ctx context.Context, params *secretsmanager.PutSecretValueInput, optFns ...func(*secretsmanager.Options)) (*secretsmanager.PutSecretValueOutput, error)
}

// AWSSecretsManager is the production Store.
type AWSSecretsManager struct{ client secretsManagerAPI }

// NewAWSSecretsManager returns a Store backed by the Secrets Manager client
// built by awsclient.SecretsManager.
func NewAWSSecretsManager(client *secretsmanager.Client) *AWSSecretsManager {
	return &AWSSecretsManager{client: client}
}

// Get reads the secret's AWSCURRENT value. It returns ErrNotFound both when
// the secret does not exist and when it exists without a value; Sync handles
// the second case when Create reports that the secret exists.
func (s *AWSSecretsManager) Get(ctx context.Context, name string) (Secret, error) {
	out, err := s.client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: awssdk.String(name)})
	if err != nil {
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

// Create creates the secret with values, returning ErrExists when a secret
// with that name already exists.
func (s *AWSSecretsManager) Create(ctx context.Context, name string, values map[string]any) error {
	value, err := encode(values)
	if err != nil {
		return err
	}
	_, err = s.client.CreateSecret(ctx, &secretsmanager.CreateSecretInput{Name: awssdk.String(name), SecretString: awssdk.String(value)})
	var exists *types.ResourceExistsException
	if errors.As(err, &exists) {
		return ErrExists
	}
	return err
}

// Put writes values as the secret's new AWSCURRENT version and returns it.
func (s *AWSSecretsManager) Put(ctx context.Context, name string, values map[string]any) (string, error) {
	value, err := encode(values)
	if err != nil {
		return "", err
	}
	out, err := s.client.PutSecretValue(ctx, &secretsmanager.PutSecretValueInput{SecretId: awssdk.String(name), SecretString: awssdk.String(value)})
	if err != nil {
		return "", err
	}
	return awssdk.ToString(out.VersionId), nil
}
