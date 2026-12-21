package prepare_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	ddbtypes "github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/actions/prepare"
	"github.com/Drafteame/draft-deploy/internal/config"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore"
	"github.com/Drafteame/draft-deploy/internal/recovery/pkgstore/s3fake"
)

func intp(v int) *int { return &v }

func testService() *config.ServiceConfig {
	return &config.ServiceConfig{
		Name: "svc", Stage: "dev", Region: "us-east-1", Alias: "live",
		Runtime: "provided.al2023", Architecture: "arm64", Timeout: 10, MemorySize: 128,
		Role:        "arn:aws:iam::123456789012:role/r",
		Environment: map[string]string{"STAGE": "dev", "KEY": "ssm:/svc/key"},
		Functions: map[string]config.FunctionConfig{
			"worker": {Timeout: intp(30)},
			"api":    {},
		},
	}
}

// builder fakes the compiler. Each call returns a zip with the same content
// but a different mtime, entry order and file permissions, like two real
// builds on different machines.
func builder(content map[string]string) (prepare.BuildFunc, *atomic.Int64) {
	calls := new(atomic.Int64)
	return func(_ context.Context, _, _, _ string) ([]byte, error) {
		c := calls.Add(1)
		var buf bytes.Buffer
		w := zip.NewWriter(&buf)
		// Entry order and mtime differ per call; permissions too.
		names := []string{"bootstrap", "extra.txt"}
		if c%2 == 0 {
			names = []string{"extra.txt", "bootstrap"}
		}
		for _, n := range names {
			h := &zip.FileHeader{Name: n, Method: zip.Deflate, Modified: time.Unix(1_700_000_000+c*977, 0)}
			h.SetMode(os.FileMode(0o600 + c%2*0o100))
			fw, err := w.CreateHeader(h)
			if err != nil {
				return nil, err
			}
			if _, err := fw.Write([]byte(content["bootstrap"] + n)); err != nil {
				return nil, err
			}
		}
		if err := w.Close(); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}, calls
}

func run(t *testing.T, s3c *s3fake.S3, build prepare.BuildFunc) *prepare.Result {
	t.Helper()
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "bkt", Stage: "dev", ReleaseID: "r1"}, prepare.Deps{
		Service:  testService(),
		Account:  "123456789012",
		Region:   "us-east-1",
		S3:       s3c,
		Build:    build,
		SourceOf: func(_, key string) (string, error) { return "/src/" + key, nil },
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return res
}

func TestPrepareIsDeterministic(t *testing.T) {
	t.Parallel()
	build, _ := builder(map[string]string{"bootstrap": "binary-v1"})

	a := run(t, s3fake.New(), build)
	b := run(t, s3fake.New(), build)

	if a.Manifest.Hash == "" || a.Manifest.Hash != b.Manifest.Hash {
		t.Fatalf("hashes differ: %q vs %q", a.Manifest.Hash, b.Manifest.Hash)
	}
	for k, fa := range a.Manifest.Functions {
		if fb := b.Manifest.Functions[k]; fa.ZipSHA256 != fb.ZipSHA256 {
			t.Fatalf("%s zip sha differs: %s vs %s", k, fa.ZipSHA256, fb.ZipSHA256)
		}
	}
}

func TestPrepareHashChangesWithCode(t *testing.T) {
	t.Parallel()
	b1, _ := builder(map[string]string{"bootstrap": "binary-v1"})
	b2, _ := builder(map[string]string{"bootstrap": "binary-v2"})
	if run(t, s3fake.New(), b1).Manifest.Hash == run(t, s3fake.New(), b2).Manifest.Hash {
		t.Fatal("different code must give a different hash")
	}
}

func TestPrepareUploadsZipsAndManifestIdempotently(t *testing.T) {
	t.Parallel()
	build, _ := builder(map[string]string{"bootstrap": "binary-v1"})
	s3c := s3fake.New()

	first := run(t, s3c, build)
	n := s3c.Len()
	if n != 3 { // 2 zips + manifest
		t.Fatalf("objects = %d, want 3", n)
	}
	second := run(t, s3c, build)
	if s3c.Len() != n || first.ManifestKey != second.ManifestKey {
		t.Fatalf("second run must be a no-op: objects %d, keys %q %q", s3c.Len(), first.ManifestKey, second.ManifestKey)
	}
	want := "packages/svc/dev/" + first.Manifest.Hash + "/manifest.json"
	if first.ManifestKey != want {
		t.Fatalf("manifest key = %q, want %q", first.ManifestKey, want)
	}
}

func TestWithBuildFlagsAddsAndRestoresGOFLAGS(t *testing.T) {
	t.Setenv("GOFLAGS", "-mod=mod")
	var seen atomic.Value
	build, _ := builder(map[string]string{"bootstrap": "x"})
	capture := func(ctx context.Context, a, b, c string) ([]byte, error) {
		seen.Store(os.Getenv("GOFLAGS"))
		return build(ctx, a, b, c)
	}
	err := prepare.WithBuildFlags(func() error {
		_, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, prepare.Deps{
			Service: testService(), S3: s3fake.New(), Build: capture,
			SourceOf: func(_, k string) (string, error) { return k, nil },
		})
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := seen.Load().(string); got != "-mod=mod -trimpath -buildvcs=false" {
		t.Fatalf("GOFLAGS during build = %q", got)
	}
	if got := os.Getenv("GOFLAGS"); got != "-mod=mod" {
		t.Fatalf("GOFLAGS not restored: %q", got)
	}
}

func TestWithBuildFlagsUnsetsWhenNotSet(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	_ = os.Unsetenv("GOFLAGS")
	_ = prepare.WithBuildFlags(func() error {
		if got := os.Getenv("GOFLAGS"); got != prepare.BuildFlags {
			t.Errorf("GOFLAGS = %q", got)
		}
		return nil
	})
	if _, ok := os.LookupEnv("GOFLAGS"); ok {
		t.Fatal("GOFLAGS should be unset again")
	}
}

func deps(s3c *s3fake.S3, build prepare.BuildFunc) prepare.Deps {
	return prepare.Deps{
		Service: testService(), Account: "1", Region: "r", S3: s3c, Build: build,
		SourceOf: func(_, k string) (string, error) { return k, nil },
		Sleep:    func(context.Context, time.Duration) error { return nil },
	}
}

func TestPrepareBuildErrorUploadsNothing(t *testing.T) {
	t.Parallel()
	s3c := s3fake.New()
	boom := errors.New("boom")
	_, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, deps(s3c, func(context.Context, string, string, string) ([]byte, error) {
		return nil, boom
	}))
	if !errors.Is(err, boom) || s3c.Len() != 0 {
		t.Fatalf("err=%v objects=%d", err, s3c.Len())
	}
}

func TestPrepareS3ErrorIsReturned(t *testing.T) {
	t.Parallel()
	s3c := s3fake.New()
	s3c.FailPut = func(int, string) error { return &smithy.GenericAPIError{Code: "AccessDenied"} }
	build, _ := builder(map[string]string{"bootstrap": "x"})
	if _, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, deps(s3c, build)); err == nil {
		t.Fatal("expected error")
	}
	if s3c.Len() != 0 {
		t.Fatal("nothing should be stored")
	}
}

func TestPrepareCancelledContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := prepare.Run(ctx, prepare.Options{Bucket: "b"}, deps(s3fake.New(), func(ctx context.Context, _, _, _ string) ([]byte, error) {
		return nil, ctx.Err()
	}))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestPrepareManifestMissingWhenUploadStopsHalfway(t *testing.T) {
	t.Parallel()
	s3c := s3fake.New()
	s3c.FailPut = func(_ int, key string) error {
		if strings.HasSuffix(key, "manifest.json") {
			return &smithy.GenericAPIError{Code: "InternalError"}
		}
		return nil
	}
	build, _ := builder(map[string]string{"bootstrap": "x"})
	if _, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, deps(s3c, build)); err == nil {
		t.Fatal("expected error")
	}
	for _, k := range s3c.Keys() {
		if strings.HasSuffix(k, "manifest.json") {
			t.Fatalf("manifest must not exist: %s", k)
		}
	}
}

func TestPrepareRejectsBadFunctionKeyBeforeBuilding(t *testing.T) {
	t.Parallel()
	svc := testService()
	svc.Functions["bad/key"] = config.FunctionConfig{}
	s3c := s3fake.New()
	build, calls := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3c, build)
	d.Service = svc
	if _, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, d); !errors.Is(err, pkgstore.ErrBadFunctionKey) {
		t.Fatalf("err = %v", err)
	}
	if calls.Load() != 0 || s3c.Len() != 0 {
		t.Fatalf("builds=%d objects=%d", calls.Load(), s3c.Len())
	}
}

func TestPrepareManifestHasArchitectureAndSortedVPC(t *testing.T) {
	t.Parallel()
	svc := testService()
	svc.Architecture = "x86_64"
	svc.VPC = &config.VPCConfig{SubnetIDs: []string{"s2", "s1"}, SecurityGroupIDs: []string{"g2", "g1"}}
	build, _ := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3fake.New(), build)
	d.Service = svc
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, d)
	if err != nil {
		t.Fatal(err)
	}
	cfg := res.Manifest.Functions["api"].Config
	if got := fmt.Sprint(cfg["architectures"].Value); got != "[x86_64]" {
		t.Fatalf("architectures = %s", got)
	}
	if fmt.Sprint(cfg["vpcSubnetIds"].Value) != "[s1 s2]" || fmt.Sprint(cfg["vpcSecurityGroupIds"].Value) != "[g1 g2]" {
		t.Fatalf("vpc = %v %v", cfg["vpcSubnetIds"].Value, cfg["vpcSecurityGroupIds"].Value)
	}
	// Service without VPC: no vpc fields; unknown arch defaults to arm64 like deploy.
	d.Service = testService()
	d.Service.Architecture = ""
	res, err = prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, d)
	if err != nil {
		t.Fatal(err)
	}
	cfg = res.Manifest.Functions["api"].Config
	if _, ok := cfg["vpcSubnetIds"]; ok || fmt.Sprint(cfg["architectures"].Value) != "[arm64]" {
		t.Fatalf("cfg = %v", cfg)
	}
}

func TestPrepareEmptyVPCWritesBothKeysToDetach(t *testing.T) {
	t.Parallel()
	svc := testService()
	svc.VPC = &config.VPCConfig{}
	res := runWith(t, svc)
	cfg := res.Manifest.Functions["api"].Config
	subnets, okS := cfg["vpcSubnetIds"]
	groups, okG := cfg["vpcSecurityGroupIds"]
	if !okS || !okG {
		t.Fatalf("empty VPC must write both keys, got %v", cfg)
	}
	if fmt.Sprint(subnets.Value) != "[]" || fmt.Sprint(groups.Value) != "[]" {
		t.Fatalf("vpc = %v %v", subnets.Value, groups.Value)
	}
}

func runWith(t *testing.T, svc *config.ServiceConfig) *prepare.Result {
	t.Helper()
	build, _ := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3fake.New(), build)
	d.Service = svc
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, d)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestPrepareEmitsExplicitRemoveForUnsetConcurrency(t *testing.T) {
	t.Parallel()
	without := runWith(t, testService())
	cfg := without.Manifest.Functions["api"].Config
	for _, k := range []string{"concurrency", "provisionedConcurrency"} {
		if cfg[k].Action != model.FieldRemove {
			t.Errorf("%s = %+v, want REMOVE", k, cfg[k])
		}
	}
	// main never removes destinations, layers, VPC or empty environment: absent.
	for _, k := range []string{"destinations", "layers", "vpcSubnetIds", "vpcSecurityGroupIds"} {
		if _, ok := cfg[k]; ok {
			t.Errorf("%s must be absent (PRESERVE)", k)
		}
	}

	svc := testService()
	svc.Functions["api"] = config.FunctionConfig{Concurrency: intp(5), ProvisionedConcurrency: intp(2)}
	with := runWith(t, svc)
	wcfg := with.Manifest.Functions["api"].Config
	if wcfg["concurrency"].Action != model.FieldSet || wcfg["concurrency"].Value != 5 ||
		wcfg["provisionedConcurrency"].Action != model.FieldSet {
		t.Fatalf("cfg = %+v", wcfg)
	}
	if with.Manifest.Hash == without.Manifest.Hash {
		t.Fatal("concurrency must change the hash")
	}
	if again := runWith(t, testService()); again.Manifest.Hash != without.Manifest.Hash {
		t.Fatal("hash must be stable")
	}
}

func TestPrepareEmitsTagsAsDesiredSet(t *testing.T) {
	t.Parallel()
	a := testService()
	a.Tags = map[string]string{"team": "x", "env": "dev", "aws:cloudformation:stack": "s"}
	b := testService()
	b.Tags = map[string]string{"env": "dev", "team": "x"}
	ra, rb := runWith(t, a), runWith(t, b)
	got := ra.Manifest.Functions["api"].Config["tags"]
	if got.Action != model.FieldSet || fmt.Sprint(got.Value) != "map[env:dev team:x]" {
		t.Fatalf("tags = %+v", got)
	}
	if ra.Manifest.Hash != rb.Manifest.Hash {
		t.Fatal("tag order and aws:* must not change the hash")
	}
	none := runWith(t, testService()).Manifest.Functions["api"].Config["tags"]
	if none.Action != model.FieldSet || fmt.Sprint(none.Value) != "map[]" {
		t.Fatalf("no tags must be an empty SET, got %+v", none)
	}
}

type fakeDDB struct {
	gen   int64
	found bool
	err   error
	calls int
	in    *dynamodb.GetItemInput
}

func (f *fakeDDB) GetItem(_ context.Context, in *dynamodb.GetItemInput, _ ...func(*dynamodb.Options)) (*dynamodb.GetItemOutput, error) {
	f.calls++
	f.in = in
	if f.err != nil {
		return nil, f.err
	}
	if !f.found {
		return &dynamodb.GetItemOutput{}, nil
	}
	item, err := attributevalue.MarshalMap(model.State{Generation: f.gen})
	return &dynamodb.GetItemOutput{Item: item}, err
}

func runGen(t *testing.T, table string, ddb prepare.StateReader) (*prepare.Result, error) {
	t.Helper()
	build, _ := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3fake.New(), build)
	d.DynamoDB = ddb
	return prepare.Run(t.Context(), prepare.Options{Bucket: "b", StateTable: table}, d)
}

func TestPrepareStoresBaseGenerationWithTable(t *testing.T) {
	t.Parallel()
	ddb := &fakeDDB{gen: 12, found: true}
	res, err := runGen(t, "tbl", ddb)
	if err != nil {
		t.Fatal(err)
	}
	if g := res.Manifest.BaseGeneration; g == nil || *g != 12 {
		t.Fatalf("BaseGeneration = %v", g)
	}
	if ddb.calls != 1 {
		t.Fatalf("GetItem calls = %d", ddb.calls)
	}
	in := ddb.in
	if aws.ToString(in.TableName) != "tbl" || !aws.ToBool(in.ConsistentRead) {
		t.Fatalf("table=%q consistent=%v", aws.ToString(in.TableName), aws.ToBool(in.ConsistentRead))
	}
	pk, _ := in.Key["PK"].(*ddbtypes.AttributeValueMemberS)
	sk, _ := in.Key["SK"].(*ddbtypes.AttributeValueMemberS)
	if len(in.Key) != 2 || pk == nil || sk == nil ||
		pk.Value != model.PartitionKey("1", "r", "svc", "dev") || sk.Value != model.SKState {
		t.Fatalf("key = %v", in.Key)
	}
}

func TestPrepareMissingStateIsOnboardGeneration(t *testing.T) {
	t.Parallel()
	res, err := runGen(t, "tbl", &fakeDDB{})
	if err != nil {
		t.Fatal(err)
	}
	if g := res.Manifest.BaseGeneration; g == nil || *g != model.OnboardGeneration {
		t.Fatalf("BaseGeneration = %v, want OnboardGeneration", g)
	}
}

func TestPrepareWithoutTableLeavesBaseGenerationNil(t *testing.T) {
	t.Parallel()
	ddb := &fakeDDB{gen: 5, found: true}
	res, err := runGen(t, "", ddb)
	if err != nil {
		t.Fatal(err)
	}
	if res.Manifest.BaseGeneration != nil || ddb.calls != 0 {
		t.Fatalf("gen=%v calls=%d", res.Manifest.BaseGeneration, ddb.calls)
	}
}

func TestPrepareHashIgnoresBaseGeneration(t *testing.T) {
	t.Parallel()
	a, _ := runGen(t, "", nil)
	b, _ := runGen(t, "tbl", &fakeDDB{gen: 3, found: true})
	c, _ := runGen(t, "tbl", &fakeDDB{gen: 99, found: true})
	if a.Manifest.Hash != b.Manifest.Hash || b.Manifest.Hash != c.Manifest.Hash {
		t.Fatalf("hashes differ: %s %s %s", a.Manifest.Hash, b.Manifest.Hash, c.Manifest.Hash)
	}
}

func TestPrepareGetItemFailureIsAClearError(t *testing.T) {
	t.Parallel()
	s3c := s3fake.New()
	build, _ := builder(map[string]string{"bootstrap": "x"})
	d := deps(s3c, build)
	d.DynamoDB = &fakeDDB{err: errors.New("throttled")}
	_, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b", StateTable: "tbl"}, d)
	if err == nil || !strings.Contains(err.Error(), "reading state generation") || s3c.Len() != 0 {
		t.Fatalf("err=%v objects=%d", err, s3c.Len())
	}
}

func TestPrepareTableWithoutClientIsAnError(t *testing.T) {
	t.Parallel()
	if _, err := runGen(t, "tbl", nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestManifestBaseGenerationJSONRoundTrip(t *testing.T) {
	t.Parallel()
	nilGen, _ := json.MarshalIndent(model.Manifest{Version: 1}, "", "  ")
	if strings.Contains(string(nilGen), "baseGeneration") {
		t.Fatalf("nil must be omitted: %s", nilGen)
	}
	var back model.Manifest
	if err := json.Unmarshal(nilGen, &back); err != nil || back.BaseGeneration != nil {
		t.Fatalf("err=%v gen=%v", err, back.BaseGeneration)
	}
	zero := int64(0)
	withZero, _ := json.MarshalIndent(model.Manifest{Version: 1, BaseGeneration: &zero}, "", "  ")
	if !strings.Contains(string(withZero), `"baseGeneration": 0`) {
		t.Fatalf("0 must serialize: %s", withZero)
	}
	back = model.Manifest{}
	if err := json.Unmarshal(withZero, &back); err != nil || back.BaseGeneration == nil || *back.BaseGeneration != 0 {
		t.Fatalf("err=%v gen=%v", err, back.BaseGeneration)
	}
}

func TestRepeatedPrepareKeepsFirstBaseGeneration(t *testing.T) {
	t.Parallel()
	s3c := s3fake.New()
	build, _ := builder(map[string]string{"bootstrap": "x"})
	prep := func(gen int64) *prepare.Result {
		d := deps(s3c, build)
		d.DynamoDB = &fakeDDB{gen: gen, found: true}
		res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b", StateTable: "tbl"}, d)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	first, second := prep(4), prep(9)
	if *second.Manifest.BaseGeneration != 9 {
		t.Fatalf("result carries this run's generation, got %d", *second.Manifest.BaseGeneration)
	}
	raw, ok := s3c.Object(first.ManifestKey)
	if !ok {
		t.Fatal("manifest missing")
	}
	var stored model.Manifest
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.BaseGeneration == nil || *stored.BaseGeneration != 4 {
		t.Fatalf("stored generation = %v, want first writer's 4", stored.BaseGeneration)
	}
}

// --function: only that function is built and uploaded, the manifest says so (Scope) and the
// hash differs from the whole-service package; an unknown key gives the default deploy's error.
func TestPrepareWithFunctionBuildsOnlyThatFunction(t *testing.T) {
	t.Parallel()
	build, calls := builder(map[string]string{"bootstrap": "x"})
	s3c := s3fake.New()
	d := deps(s3c, build)
	res, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b", Function: "worker"}, d)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || len(res.Manifest.Functions) != 1 || res.Manifest.Scope != "worker" || res.Manifest.Functions["worker"].ZipKey == "" {
		t.Fatalf("builds=%d functions=%d scope=%q", calls.Load(), len(res.Manifest.Functions), res.Manifest.Scope)
	}
	full, err := prepare.Run(t.Context(), prepare.Options{Bucket: "b"}, deps(s3fake.New(), build))
	if err != nil {
		t.Fatal(err)
	}
	if full.Manifest.Scope != "" || full.Manifest.Hash == res.Manifest.Hash {
		t.Fatalf("whole-service package: scope %q, hash equal %v", full.Manifest.Scope, full.Manifest.Hash == res.Manifest.Hash)
	}
	_, err = prepare.Run(t.Context(), prepare.Options{Bucket: "b", Function: "nope"}, d)
	if err == nil || !strings.Contains(err.Error(), `function "nope" not found in service config (available: [api worker])`) {
		t.Fatalf("err = %v", err)
	}
}
