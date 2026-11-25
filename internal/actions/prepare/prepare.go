// Package prepare builds every function of a service and uploads the result
// to S3 as a content-addressed package (ZIPs plus manifest.json). It never
// touches Lambda and never uses DynamoDB.
package prepare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
)

// Options holds the prepare command inputs. Exactly one of ServiceDir or
// ServiceName must be set.
type Options struct {
	ServiceDir  string
	ServiceName string
	Stage       string
	Profile     string
	// Bucket is the package bucket (--package-bucket / DRAFT_DEPLOY_PACKAGE_BUCKET).
	Bucket string
	// ReleaseID is the optional CI release that originated the package. It is
	// recorded in the manifest but does not change the package hash.
	ReleaseID string
}

// BuildFunc compiles one function and returns its ZIP bytes.
type BuildFunc func(ctx context.Context, sourceDir, buildTags, goarch string) ([]byte, error)

// Deps are the collaborators of Run, injectable so tests need no AWS or compiler.
type Deps struct {
	Service    *config.ServiceConfig
	ServiceDir string
	Account    string
	Region     string
	S3         awsapi.S3
	Build      BuildFunc
	// SourceOf returns the source dir of a function key.
	SourceOf func(serviceDir, funcKey string) (string, error)
}

// Result is what prepare produced.
type Result struct {
	Manifest    model.Manifest
	ManifestKey string
	ManifestURI string
}

// Exec resolves the service and AWS identity, then prepares the package.
// The S3 client comes from the same AWS config as the account lookup.
func Exec(ctx context.Context, opts Options) (*Result, error) {
	if opts.Bucket == "" {
		return nil, errors.New("package bucket is required (--package-bucket or DRAFT_DEPLOY_PACKAGE_BUCKET)")
	}
	serviceDir, err := deploy.ResolveService(opts.ServiceDir, opts.ServiceName)
	if err != nil {
		return nil, err
	}
	cfg, err := aws.LoadConfig(ctx, opts.Profile)
	if err != nil {
		return nil, err
	}
	account, err := aws.GetAccountID(ctx, cfg)
	if err != nil {
		return nil, err
	}
	svc, err := deploy.LoadServiceConfig(ctx, serviceDir, opts.Stage, account, cfg.Region)
	if err != nil {
		return nil, err
	}
	log.Info("Building app config...")
	if err := build.AppConfig(ctx, serviceDir, opts.Stage, account); err != nil {
		return nil, fmt.Errorf("building app config: %w", err)
	}
	return Run(ctx, opts, Deps{
		Service: svc, ServiceDir: serviceDir, Account: account, Region: cfg.Region,
		S3: s3.NewFromConfig(cfg), Build: defaultBuild, SourceOf: config.FindSourceDir,
	})
}

func defaultBuild(ctx context.Context, sourceDir, buildTags, goarch string) ([]byte, error) {
	zipPath, err := build.New(sourceDir, buildTags, goarch).BuildAndPackage(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()
	return os.ReadFile(zipPath)
}

// Run builds all functions, normalizes their ZIPs, computes the package hash
// and uploads the package. Running it twice on the same code is idempotent.
func Run(ctx context.Context, opts Options, d Deps) (*Result, error) {
	svc := d.Service
	if opts.Bucket == "" {
		return nil, errors.New("package bucket is required")
	}
	keys := slices.Sorted(maps.Keys(svc.Functions))
	if len(keys) == 0 {
		return nil, errors.New("service has no functions")
	}

	zips := make(map[string][]byte, len(keys))
	m := model.Manifest{
		Version:   model.ManifestVersion,
		Service:   svc.Name,
		Stage:     svc.Stage,
		Account:   d.Account,
		Region:    d.Region,
		ReleaseID: opts.ReleaseID,
		Functions: make(map[string]model.ManifestFunction, len(keys)),
	}

	type built struct {
		zip []byte
		fn  model.ManifestFunction
	}
	out := make([]built, len(keys))
	errs := make([]error, len(keys))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, key := range keys {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = func() error {
				resolved, err := svc.ResolveFunction(key)
				if err != nil {
					return err
				}
				src, err := d.SourceOf(d.ServiceDir, key)
				if err != nil {
					return err
				}
				log.Infof("[%s] compiling (%s)...", key, resolved.Architecture)
				raw, err := d.Build(ctx, src, resolved.BuildTags, deployer.GoArch(resolved.Architecture))
				if err != nil {
					return fmt.Errorf("build %s: %w", key, err)
				}
				norm, err := pkgstore.Normalize(raw)
				if err != nil {
					return fmt.Errorf("normalizing zip of %s: %w", key, err)
				}
				out[i] = built{zip: norm, fn: model.ManifestFunction{
					Name:      resolved.AWSName,
					ZipSHA256: pkgstore.SHA256Hex(norm),
					Config:    manifestConfig(resolved),
				}}
				return nil
			}()
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	for i, key := range keys {
		zips[key] = out[i].zip
		m.Functions[key] = out[i].fn
	}

	hash, err := pkgstore.ComputeHash(m)
	if err != nil {
		return nil, err
	}
	m.Hash = hash
	for _, key := range keys {
		fn := m.Functions[key]
		fn.ZipKey = pkgstore.ZipKey(m.Service, m.Stage, hash, key)
		m.Functions[key] = fn
	}

	store := pkgstore.New(d.S3, opts.Bucket)
	mkey, err := store.Upload(ctx, m, zips)
	if err != nil {
		return nil, err
	}
	return &Result{Manifest: m, ManifestKey: mkey, ManifestURI: store.URI(mkey)}, nil
}

// manifestConfig lists the desired configuration of a function, every field
// with action SET. Environment values that are SSM references ("ssm:/path")
// are kept unresolved: the manifest never holds secrets.
func manifestConfig(r config.ResolvedFunction) map[string]model.ManifestField {
	set := func(v any) model.ManifestField { return model.ManifestField{Action: model.FieldSet, Value: v} }
	cfg := map[string]model.ManifestField{
		"alias":            set(r.Alias),
		"architecture":     set(r.Architecture),
		"runtime":          set(r.Runtime),
		"role":             set(r.Role),
		"timeout":          set(r.Timeout),
		"memorySize":       set(r.MemorySize),
		"logRetentionDays": set(r.LogRetentionDays),
		"environment":      set(r.Environment),
	}
	if len(r.Layers) > 0 {
		cfg["layers"] = set(r.Layers)
	}
	if r.VPC != nil {
		cfg["vpc"] = set(r.VPC)
	}
	if r.Concurrency != nil {
		cfg["concurrency"] = set(*r.Concurrency)
	}
	if r.ProvisionedConcurrency != nil {
		cfg["provisionedConcurrency"] = set(*r.ProvisionedConcurrency)
	}
	if r.Destinations != nil {
		cfg["destinations"] = set(r.Destinations)
	}
	if len(r.Events) > 0 {
		cfg["events"] = set(r.Events)
	}
	return cfg
}
