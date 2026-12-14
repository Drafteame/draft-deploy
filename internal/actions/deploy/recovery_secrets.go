package deploy

import (
	"context"
	"fmt"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	awsclient "github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/steps/secretsync"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// secretsStore is the Secrets Manager store of the recoverable deploy: the seam of tests, or the production client.
func (r *Recovery) secretsStore(cfg awssdk.Config) secrets.Store {
	if r.SecretsStore != nil {
		return r.SecretsStore(cfg)
	}
	return secrets.NewAWSSecretsManager(awsclient.SecretsManager(cfg))
}

// secretsPreflight reads, never writes: it decrypts the EJSON file of the service and compares it with the secret. It runs
// before any STATE or OP exists, so a file that cannot be decrypted, a secret that cannot be read or an empty file that
// would delete every key of the secret stops the deploy with nothing written. It returns nil for a service without a
// secrets block.
func secretsPreflight(ctx context.Context, store secrets.Store, ssmClient aws.SSMParameterGetter, svcCfg *config.ServiceConfig, serviceDir string) (*run.SecretsDesired, error) {
	if svcCfg.Secrets == nil {
		return nil, nil
	}
	file, name := svcCfg.SecretsFile(), svcCfg.SecretsName()
	desired, err := decryptSecrets(ctx, ssmClient, svcCfg, serviceDir)
	if err != nil {
		return nil, fmt.Errorf("checking secrets: %w", err)
	}
	changes, err := secrets.Check(ctx, store, name, desired)
	if err != nil {
		return nil, fmt.Errorf("checking secrets: %w", err)
	}
	if len(desired) == 0 && len(changes.Deleted) > 0 {
		return nil, fmt.Errorf("checking secrets: %s has no keys, but secret %s has %d; refusing to delete them all. If the service no longer needs secrets, remove the secrets block and delete the secret in AWS Secrets Manager", file, name, len(changes.Deleted))
	}
	switch {
	case changes.Created:
		log.Infof("Secret %s does not exist in Secrets Manager: the deploy creates it with %d key(s)", name, len(changes.Added))
	case changes.Empty():
		log.Infof("Secret %s is up to date with %s, nothing to change", name, file)
	default:
		log.Infof("Secret %s differs from %s: %d to add, %d to modify, %d to delete once the deploy completes", name, file, len(changes.Added), len(changes.Modified), len(changes.Deleted))
	}
	return &run.SecretsDesired{Name: name, File: file, Values: secretsync.Values(desired), Changes: changes}, nil
}

// PlanSecrets is the read-only preflight of the `plan` command: the same decryption, read and refusals as the recoverable
// deploy, with the same errors, and nothing written. It returns nil for a service without a secrets block. store nil is the
// production client.
func PlanSecrets(ctx context.Context, cfg awssdk.Config, store secrets.Store, svcCfg *config.ServiceConfig, serviceDir string) (*run.SecretsDesired, error) {
	if store == nil {
		store = secrets.NewAWSSecretsManager(awsclient.SecretsManager(cfg))
	}
	return secretsPreflight(ctx, store, awsclient.SSM(cfg), svcCfg, serviceDir)
}
