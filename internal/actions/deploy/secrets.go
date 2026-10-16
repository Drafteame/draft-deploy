package deploy

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/secrets"
)

// ejsonKeyEnv holds the EJSON private key in CI, as it did for the Serverless
// sync-secrets plugin.
const ejsonKeyEnv = "EJSON_KEY"

// syncSecrets decrypts the service's EJSON file and syncs it to its Secrets
// Manager secret, so the functions find their secrets when they deploy.
func syncSecrets(ctx context.Context, store secrets.Store, ssmClient aws.SSMParameterGetter, svcCfg *config.ServiceConfig, serviceDir string) error {
	if svcCfg.Secrets == nil {
		return nil
	}
	file := filepath.Join(serviceDir, svcCfg.SecretsFile())
	name := svcCfg.SecretsName()
	log.Infof("Syncing secrets %s to %s...", svcCfg.SecretsFile(), name)

	key, err := ejsonKey(ctx, ssmClient, svcCfg.Secrets.PrivateKey)
	if err != nil {
		return err
	}
	values, err := secrets.Decrypt(file, key)
	if err != nil {
		return err
	}
	changes, err := secrets.Sync(ctx, store, name, values)
	if err != nil {
		return err
	}

	switch {
	case changes.Created:
		log.Infof("Secret %s did not exist in Secrets Manager: created it with %d key(s)", name, len(changes.Added))
	case changes.Empty():
		log.Infof("Secret %s is up to date, nothing to change", name)
		return nil
	default:
		log.Infof("Secret %s updated: %d added, %d modified, %d deleted", name, len(changes.Added), len(changes.Modified), len(changes.Deleted))
	}
	for _, key := range changes.Added {
		log.Infof("  [add] %s", key)
	}
	for _, key := range changes.Modified {
		log.Infof("  [mod] %s", key)
	}
	for _, key := range changes.Deleted {
		log.Infof("  [del] %s", key)
	}
	return nil
}

// ejsonKey returns the EJSON private key from EJSON_KEY or, when it is not
// set, from the service's privateKey SSM reference.
func ejsonKey(ctx context.Context, client aws.SSMParameterGetter, privateKey string) (string, error) {
	if key := os.Getenv(ejsonKeyEnv); key != "" {
		return key, nil
	}
	if privateKey == "" {
		return "", fmt.Errorf("no EJSON private key: set %s or secrets.privateKey in service.pkl", ejsonKeyEnv)
	}
	if !strings.HasPrefix(privateKey, "ssm:") {
		return "", fmt.Errorf("secrets.privateKey must be an ssm:<parameter> reference")
	}
	ref := map[string]string{"privateKey": privateKey}
	if err := aws.ResolveSSMRefs(ctx, client, ref); err != nil {
		return "", fmt.Errorf("reading the EJSON private key: %w", err)
	}
	return ref["privateKey"], nil
}
