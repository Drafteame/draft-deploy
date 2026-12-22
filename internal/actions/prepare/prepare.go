// Package prepare builds every function of a service and uploads the result
// to S3 as a content-addressed package (ZIPs plus manifest.json). It never
// touches Lambda. DynamoDB is used only for one read-only GetItem of the STATE
// row, and only when a state table is configured (BaseGeneration, see L4).
package prepare

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/actions/deploy"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/deployer"
	"github.com/Drafteame/draft-deploy/internal/pkg/aws"
	"github.com/Drafteame/draft-deploy/internal/pkg/build"
	"github.com/Drafteame/draft-deploy/internal/pkg/heartbeat"
	"github.com/Drafteame/draft-deploy/internal/pkg/log"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/outcome"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/run"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"

	"github.com/Drafteame/draft-deploy/internal/pkg/awsclient"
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
	// StateTable, when set, makes prepare read STATE.generation (read-only
	// GetItem) into Manifest.BaseGeneration. Empty: field stays nil.
	StateTable string
	// ReleaseID is the optional CI release that originated the package. It is
	// recorded in the manifest but does not change the package hash.
	ReleaseID string
	// WaitBusy (--wait-busy), when positive, makes prepare wait while another run holds the service, up to that long, BEFORE it
	// reads STATE.generation: a package prepared while a deploy is open would start one generation behind and be stale.
	WaitBusy time.Duration
	// Function limits the package to one function key (--function): only it is
	// read, built and uploaded, and the manifest says so (Manifest.Scope). Empty:
	// the whole service.
	Function string
	// BuildWorkers is how many functions are compiled at once. Zero is DRAFT_DEPLOY_BUILD_WORKERS, or the number of
	// CPUs when that is not set either.
	BuildWorkers int
}

// BuildFunc compiles one function and returns its ZIP bytes.
type BuildFunc func(ctx context.Context, sourceDir, buildTags, goarch string) ([]byte, error)

// StateReader is the single DynamoDB call prepare may make. awsapi.DynamoDB
// satisfies it.
type StateReader interface {
	GetItem(ctx context.Context, in *dynamodb.GetItemInput, opts ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error)
}

// Deps are the collaborators of Run, injectable so tests need no AWS or compiler.
type Deps struct {
	Service    *config.ServiceConfig
	ServiceDir string
	Account    string
	Region     string
	S3         awsapi.S3
	// DynamoDB is only used when Options.StateTable is set. Its type has
	// GetItem only, so "read-only" is guaranteed by the compiler.
	DynamoDB StateReader
	Build    BuildFunc
	// SourceOf returns the source dir of a function key.
	SourceOf func(serviceDir, funcKey string) (string, error)
	// Sleep replaces the real wait between S3 write retries (tests only).
	Sleep func(ctx context.Context, d time.Duration) error
}

// BuildFlags are added to GOFLAGS for every compile so the binary does not
// embed machine-dependent paths or VCS state: the same source and the same Go
// toolchain then give the same binary from any checkout location.
const BuildFlags = "-trimpath -buildvcs=false"

// WithBuildFlags runs fn with BuildFlags appended to the GOFLAGS of the process
// environment and restores the previous value afterwards. internal/pkg/build
// runs `go build` with the inherited environment and cannot be changed by this
// task, so the environment is the only hook. It is process-global: do not run
// two prepare executions in one process concurrently.
func WithBuildFlags(fn func() error) error {
	old, had := os.LookupEnv("GOFLAGS")
	flags := BuildFlags
	if had && strings.TrimSpace(old) != "" {
		flags = old + " " + BuildFlags
	}
	if err := os.Setenv("GOFLAGS", flags); err != nil {
		return fmt.Errorf("setting GOFLAGS: %w", err)
	}
	defer func() {
		if had {
			_ = os.Setenv("GOFLAGS", old)
		} else {
			_ = os.Unsetenv("GOFLAGS")
		}
	}()
	return fn()
}

// Result is what prepare produced. Manifest is the manifest built by this run.
// ReleaseID is not part of the hash, so if the package already existed the
// manifest stored in S3 keeps the ReleaseID and BaseGeneration of the first
// prepare: a repeated prepare never refreshes the manifest's baseGeneration. Result.Manifest
// does carry the generation this run read, and the deploy command uses that one (see
// deployaction.PreparedPackage); a separate later deploy of the stored package sees the older
// base and is rejected as stale until --reauthorize or a code change (new hash).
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
	var ddb StateReader
	if opts.StateTable != "" {
		ddb = awsclient.DynamoDB(cfg)
	}
	var res *Result
	err = WithBuildFlags(func() error {
		var runErr error
		res, runErr = Run(ctx, opts, Deps{
			Service: svc, ServiceDir: serviceDir, Account: account, Region: cfg.Region,
			S3: awsclient.S3(cfg), DynamoDB: ddb, Build: defaultBuild, SourceOf: svc.SourceDirOf,
		})
		return runErr
	})
	return res, err
}

// BuildWorkersEnv sets the number of functions compiled at once when Options.BuildWorkers is zero.
const BuildWorkersEnv = "DRAFT_DEPLOY_BUILD_WORKERS"

// buildWorkers is the size of the compile pool: the option, the environment or one per CPU, never more than the
// functions to build. A go build already uses several cores (the linker is the serial part), which is why a pool
// larger than the CPUs does not help.
func buildWorkers(opts Options, functions int) int {
	n := opts.BuildWorkers
	if n < 1 {
		n, _ = strconv.Atoi(os.Getenv(BuildWorkersEnv))
	}
	if n < 1 {
		n = runtime.NumCPU()
	}
	return max(min(n, functions), 1)
}

func defaultBuild(ctx context.Context, sourceDir, buildTags, goarch string) ([]byte, error) {
	zipPath, err := build.New(sourceDir, buildTags, goarch).BuildAndPackage(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(zipPath)) }()
	return os.ReadFile(zipPath)
}

// Run builds all functions (or only opts.Function), normalizes their ZIPs, computes the package hash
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
	if opts.Function != "" {
		// The same selection (and error) as the default deploy.
		if svc.IsSkipped(opts.Function) {
			return nil, svc.SkippedError(opts.Function)
		}
		if _, ok := svc.Functions[opts.Function]; !ok {
			return nil, fmt.Errorf("function %q not found in service config (available: %v)", opts.Function, keys)
		}
		keys = []string{opts.Function}
	}

	for _, key := range keys {
		if err := pkgstore.CheckFunctionKey(key); err != nil {
			return nil, err
		}
	}

	var baseGen *int64
	if opts.StateTable != "" {
		if d.DynamoDB == nil {
			return nil, errors.New("state table set but no DynamoDB client")
		}
		pk := model.PartitionKey(d.Account, d.Region, svc.Name, svc.Stage)
		if opts.WaitBusy > 0 {
			rd := stateGetter{c: d.DynamoDB, table: opts.StateTable}
			if _, err := run.WaitIdle(ctx, rd, pk, run.WaitOptions{Cap: opts.WaitBusy, Notify: waitNotice(svc.Name, svc.Stage)}); err != nil {
				return nil, err
			}
		}
		g, err := readGeneration(ctx, d.DynamoDB, opts.StateTable, pk)
		if err != nil {
			return nil, err
		}
		baseGen = &g
	}

	zips := make(map[string][]byte, len(keys))
	m := model.Manifest{
		Version:   model.ManifestVersion,
		Service:   svc.Name,
		Stage:     svc.Stage,
		Account:   d.Account,
		Region:    d.Region,
		ReleaseID: opts.ReleaseID,
		Scope:     opts.Function,
		Skipped:   skippedFor(svc, opts.Function),
		// Not part of the hash (see pkgstore.ComputeHash).
		BaseGeneration: baseGen,
		Functions:      make(map[string]model.ManifestFunction, len(keys)),
	}

	type built struct {
		zip []byte
		fn  model.ManifestFunction
	}
	out := make([]built, len(keys))
	errs := make([]error, len(keys))
	var compiled atomic.Int64
	listener, uploadStatus := pkgstore.LogProgress(func(l string) { log.Info(l) })
	heartbeat.SetStatus(func() string {
		if up := uploadStatus(); up != "" {
			return "package: " + up
		}
		return fmt.Sprintf("package: compiled %d/%d functions", compiled.Load(), len(keys))
	})
	var wg sync.WaitGroup
	sem := make(chan struct{}, buildWorkers(opts, len(keys)))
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
				compiled.Add(1)
				out[i] = built{zip: norm, fn: model.ManifestFunction{
					Name:      resolved.AWSName,
					ZipSHA256: pkgstore.SHA256Hex(norm),
					Config:    manifestConfig(resolved, svc.Tags),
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

	store := pkgstore.New(d.S3, opts.Bucket).WithProgress(listener)
	if d.Sleep != nil {
		store = store.WithSleep(d.Sleep)
	}
	mkey, err := store.Upload(ctx, m, zips)
	if err != nil {
		return nil, err
	}
	return &Result{Manifest: m, ManifestKey: mkey, ManifestURI: store.URI(mkey)}, nil
}

// manifestConfig lists the desired configuration of a function. It mirrors
// what `main` (internal/deployer) applies, field by field, so a change that
// main applies is never ignored in recoverable mode. Absent key means PRESERVE;
// REMOVE is emitted only where main itself removes the thing.
//
//	field                   | main when unset/removed              | prepare emits
//	------------------------+--------------------------------------+------------------------
//	concurrency             | DeleteFunctionConcurrency (update)   | REMOVE explicit
//	provisionedConcurrency  | deletes it (prepareAliasResources)   | REMOVE explicit
//	destinations            | not touched (only synced if set)     | absent (PRESERVE)
//	layers                  | only sent if len>0, never cleared    | absent (PRESERVE)
//	vpc subnets / sgs       | only sent if set, never cleared      | absent (PRESERVE)
//	environment             | only sent if len>0, never cleared    | absent (PRESERVE)
//	tags                    | syncTags: adds and removes (not aws:)| SET, even empty map
//	timeout, memorySize,    | always sent from resolved config     | SET
//	role, runtime, arch,    |                                      |
//	alias                   |                                      |
//	logRetentionDays        | applied to the log group by deploy   | SET; run applies it to the
//	                        |                                      | log group after the deploy
//	                        |                                      | (best effort, warning on error)
//
// Tags are exactly the service tags (draft-deploy adds none of its own) minus
// reserved aws:* keys. Environment values that are SSM references ("ssm:/path")
// are kept unresolved: the manifest never holds secrets.
func manifestConfig(r config.ResolvedFunction, tags map[string]string) map[string]model.ManifestField {
	set := func(v any) model.ManifestField { return model.ManifestField{Action: model.FieldSet, Value: v} }
	remove := model.ManifestField{Action: model.FieldRemove}
	desiredTags := make(map[string]string, len(tags))
	for k, v := range tags {
		if !strings.HasPrefix(k, "aws:") {
			desiredTags[k] = v
		}
	}
	cfg := map[string]model.ManifestField{
		"alias":                  set(r.Alias),
		"architecture":           set(r.Architecture),
		"architectures":          set([]string{normalizedArch(r.Architecture)}),
		"runtime":                set(r.Runtime),
		"role":                   set(r.Role),
		"timeout":                set(r.Timeout),
		"memorySize":             set(r.MemorySize),
		"logRetentionDays":       set(r.LogRetentionDays),
		"tags":                   set(desiredTags),
		"concurrency":            remove,
		"provisionedConcurrency": remove,
	}
	if len(r.Environment) > 0 {
		cfg["environment"] = set(r.Environment)
	}
	if len(r.Layers) > 0 {
		cfg["layers"] = set(r.Layers)
	}
	if r.VPC != nil {
		// Both keys even when empty: an empty VPC detaches the function, and the recovery planner reads a missing key as "unchanged".
		subnets, groups := sortedCopy(r.VPC.SubnetIDs), sortedCopy(r.VPC.SecurityGroupIDs)
		if subnets == nil {
			subnets = []string{}
		}
		if groups == nil {
			groups = []string{}
		}
		cfg["vpcSubnetIds"] = set(subnets)
		cfg["vpcSecurityGroupIds"] = set(groups)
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

// normalizedArch maps the service architecture like deploy does: x86_64 stays,
// anything else (including empty) is arm64.
func normalizedArch(a string) string {
	if a == "x86_64" {
		return "x86_64"
	}
	return "arm64"
}

func sortedCopy(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return out
}

// stateGetter reads the STATE row with the one call prepare may make (a strongly consistent GetItem): what --wait-busy polls.
type stateGetter struct {
	c     StateReader
	table string
}

func (g stateGetter) GetState(ctx context.Context, pk string) (model.State, error) {
	out, err := g.c.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: awssdk.String(g.table),
		Key: map[string]ddbtypes.AttributeValue{
			"PK": &ddbtypes.AttributeValueMemberS{Value: pk},
			"SK": &ddbtypes.AttributeValueMemberS{Value: model.SKState},
		},
		ConsistentRead: awssdk.Bool(true),
	})
	if err != nil {
		return model.State{}, fmt.Errorf("reading state from table %q: %w", g.table, err)
	}
	if len(out.Item) == 0 {
		return model.State{}, store.ErrNotFound
	}
	var st model.State
	if err := attributevalue.UnmarshalMap(out.Item, &st); err != nil {
		return model.State{}, fmt.Errorf("decoding state row: %w", err)
	}
	return st, nil
}

// waitNotice logs what a wait tells the developer, as a GitHub notice annotation too.
func waitNotice(service, stage string) func(outcome.Facts) {
	return func(f outcome.Facts) {
		f.Service, f.Stage = service, stage
		title, why, action := outcome.Of(outcome.BusyWaiting, f)
		log.Infof("%s %s %s", title, why, action)
		fmt.Printf("::notice title=%s::%s\n", outcome.EscapeProperty(title), outcome.EscapeData(why+" "+action))
	}
}

// readGeneration reads STATE.generation with one consistent, read-only
// GetItem. A missing STATE row (service never deployed in recoverable mode)
// returns model.OnboardGeneration, the generation the onboarding will leave, so
// the first deploy after the onboarding is not stale.
func readGeneration(ctx context.Context, c StateReader, table, pk string) (int64, error) {
	out, err := c.GetItem(ctx, &dynamodb.GetItemInput{
		TableName: awssdk.String(table),
		Key: map[string]ddbtypes.AttributeValue{
			"PK": &ddbtypes.AttributeValueMemberS{Value: pk},
			"SK": &ddbtypes.AttributeValueMemberS{Value: model.SKState},
		},
		ConsistentRead: awssdk.Bool(true),
	})
	if err != nil {
		return 0, fmt.Errorf("reading state generation from table %q: %w", table, err)
	}
	if len(out.Item) == 0 {
		return model.OnboardGeneration, nil
	}
	var st model.State
	if err := attributevalue.UnmarshalMap(out.Item, &st); err != nil {
		return 0, fmt.Errorf("decoding state row: %w", err)
	}
	if st.Exited {
		// Left draft-deploy (DEV-964): the re-onboarding leaves the next generation.
		return st.ExitedGeneration + 1, nil
	}
	return st.Generation, nil
}

// skippedFor is what the manifest records as disabled for the stage: nothing
// for a --function package, which holds one function and sees no other.
func skippedFor(svc *config.ServiceConfig, scope string) []string {
	if scope != "" {
		return nil
	}
	return slices.Clone(svc.Skipped)
}
