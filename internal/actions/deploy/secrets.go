package deploy

import (
	"context"
	"errors"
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

// secretSync is a sync applied before the functions deploy. It keeps what it
// needs to delete the keys removed from the file once the deploy completes,
// or to report what stayed changed when it fails.
type secretSync struct {
	store   secrets.Store
	file    string
	name    string
	desired map[string]string
	changes secrets.Changes
}

// syncSecrets decrypts the service's EJSON file and adds and modifies its
// keys in the service's Secrets Manager secret, so the functions find them
// when they deploy. It returns nil when the service declares no secrets.
func syncSecrets(ctx context.Context, store secrets.Store, ssmClient aws.SSMParameterGetter, svcCfg *config.ServiceConfig, serviceDir string) (*secretSync, error) {
	if svcCfg.Secrets == nil {
		return nil, nil
	}
	s := &secretSync{store: store, file: svcCfg.SecretsFile(), name: svcCfg.SecretsName()}
	log.Infof("Syncing secrets %s to %s...", s.file, s.name)

	desired, err := decryptSecrets(ctx, ssmClient, svcCfg, serviceDir)
	if err != nil {
		return nil, err
	}
	s.desired = desired
	s.changes, err = secrets.Sync(ctx, store, s.name, desired)
	var empty *secrets.EmptyFileError
	if errors.As(err, &empty) {
		return nil, fmt.Errorf("%s has no keys, but secret %s has %d; refusing to delete them all. If the service no longer needs secrets, remove the secrets block and delete the secret in AWS Secrets Manager", s.file, s.name, empty.Keys)
	}
	if err != nil {
		return nil, err
	}

	switch {
	case s.changes.Created:
		log.Infof("Secret %s did not exist in Secrets Manager: created it with %d key(s)", s.name, len(s.changes.Added))
	case s.changes.Empty():
		log.Infof("Secret %s is up to date, nothing to change", s.name)
		return s, nil
	case len(s.changes.Added) > 0 || len(s.changes.Modified) > 0:
		log.Infof("Secret %s updated: %d added, %d modified", s.name, len(s.changes.Added), len(s.changes.Modified))
	default:
		log.Infof("Secret %s: nothing to add or modify", s.name)
	}
	logKeys("add", s.changes.Added)
	logKeys("mod", s.changes.Modified)
	if len(s.changes.Deleted) > 0 {
		log.Infof("Secret %s: %d key(s) removed from %s are deleted once the deploy completes", s.name, len(s.changes.Deleted), s.file)
		logKeys("del", s.changes.Deleted)
	}
	return s, nil
}

// checkSecrets compares the service's secret with its EJSON file without
// writing it, for a single function deploy: the other functions of the
// service may still read keys the file no longer has, and deploys of
// different functions of one service can run at the same time. It warns when
// the secret is out of date, so the whole service gets deployed to sync it.
func checkSecrets(ctx context.Context, store secrets.Store, ssmClient aws.SSMParameterGetter, svcCfg *config.ServiceConfig, serviceDir string) error {
	if svcCfg.Secrets == nil {
		return nil
	}
	file, name := svcCfg.SecretsFile(), svcCfg.SecretsName()
	log.Infof("Checking secrets %s against %s (--function does not sync secrets)...", file, name)

	desired, err := decryptSecrets(ctx, ssmClient, svcCfg, serviceDir)
	if err != nil {
		return err
	}
	changes, err := secrets.Check(ctx, store, name, desired)
	if err != nil {
		return err
	}
	switch {
	case changes.Empty():
		log.Infof("Secret %s is up to date with %s", name, file)
	case changes.Created:
		log.Warnf("Secret %s does not exist; --function does not sync secrets, deploy the whole service to create it", name)
	default:
		log.Warnf("Secret %s is out of date with %s (%d added, %d modified, %d deleted); --function does not sync secrets, deploy the whole service to apply them",
			name, file, len(changes.Added), len(changes.Modified), len(changes.Deleted))
	}
	return nil
}

// prune deletes the keys removed from the file. It runs once every function
// deployed, so no deployed version reads them anymore.
func (s *secretSync) prune(ctx context.Context) error {
	if s == nil || len(s.changes.Deleted) == 0 {
		return nil
	}
	deleted, err := secrets.Prune(ctx, s.store, s.name, s.desired)
	if err != nil {
		return fmt.Errorf("deleting the keys removed from %s: %w", s.file, err)
	}
	if len(deleted) > 0 {
		log.Infof("Secret %s: deleted %d key(s) removed from %s", s.name, len(deleted), s.file)
		logKeys("del", deleted)
	}
	return nil
}

// reportFailure logs what the sync left changed when the deploy fails after
// it. Nothing is rolled back: functions that did deploy may already read the
// new values.
func (s *secretSync) reportFailure() {
	if s == nil {
		return
	}
	switch {
	case s.changes.Created:
		log.Warnf("partial deploy: secret %s was created and remains", s.name)
	case s.changes.PreviousVersion != "" && s.changes.Version != "":
		log.Warnf("partial deploy: secret %s was updated and not rolled back. To restore its previous value: aws secretsmanager update-secret-version-stage --secret-id %s --version-stage AWSCURRENT --move-to-version-id %s --remove-from-version-id %s",
			s.name, s.name, s.changes.PreviousVersion, s.changes.Version)
	}
	if len(s.changes.Deleted) > 0 {
		log.Warnf("partial deploy: secret %s keeps %d key(s) removed from %s until a deploy completes: %s", s.name, len(s.changes.Deleted), s.file, strings.Join(s.changes.Deleted, ", "))
	}
}

func decryptSecrets(ctx context.Context, ssmClient aws.SSMParameterGetter, svcCfg *config.ServiceConfig, serviceDir string) (map[string]string, error) {
	key, err := ejsonKey(ctx, ssmClient, svcCfg.Secrets.PrivateKey)
	if err != nil {
		return nil, err
	}
	return secrets.Decrypt(filepath.Join(serviceDir, svcCfg.SecretsFile()), key)
}

func logKeys(kind string, keys []string) {
	for _, key := range keys {
		log.Infof("  [%s] %s", kind, key)
	}
}

// ejsonKey returns the EJSON private key from EJSON_KEY or, when it is not
// set, from the service's privateKey SSM reference.
func ejsonKey(ctx context.Context, client aws.SSMParameterGetter, privateKey string) (string, error) {
	if key := strings.TrimSpace(os.Getenv(ejsonKeyEnv)); key != "" {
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
	return strings.TrimSpace(ref["privateKey"]), nil
}
