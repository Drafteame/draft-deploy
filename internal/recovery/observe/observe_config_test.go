package observe_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/observe"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const sentinel = "S3NTINEL-SECRET-VALUE"

// withConfig makes GetFunction report extra configuration the fake does not
// model. qualified applies to the versioned read (Published), latest to $LATEST.
func withConfig(l *fakes.Lambda, latest, qualified func(*types.FunctionConfiguration)) *hook {
	h := &hook{Lambda: l}
	h.getFunction = func(in *lambda.GetFunctionInput, out *lambda.GetFunctionOutput, err error) (*lambda.GetFunctionOutput, error) {
		if err != nil {
			return out, err
		}
		cfg := *out.Configuration // never mutate the fake's own state
		if in.Qualifier != nil {
			if qualified != nil {
				qualified(&cfg)
			}
		} else if latest != nil {
			latest(&cfg)
		}
		o := *out
		o.Configuration = &cfg
		return &o, nil
	}
	return h
}

func envOf(vars map[string]string) *types.EnvironmentResponse {
	return &types.EnvironmentResponse{Variables: vars}
}

func TestObserveEnvKeysSortedValuesOnlyInMemoryAndRevisionIDs(t *testing.T) {
	t.Parallel()
	l, v1 := liveFn(t, "fn")
	_ = v1
	h := withConfig(l,
		func(c *types.FunctionConfiguration) {
			c.Environment = envOf(map[string]string{"ZZ": sentinel, "AA": "a"})
			c.RevisionId = aws.String("latest-rev")
		},
		func(c *types.FunctionConfiguration) {
			c.Environment = envOf(map[string]string{"MM": sentinel, "BB": "b", "CC": "c"})
			c.RevisionId = aws.String("published-rev")
		})
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	if !reflect.DeepEqual(fs.Published.EnvKeys, []string{"BB", "CC", "MM"}) || fs.Published.RevisionID != "published-rev" {
		t.Errorf("published keys/revision: %v %q", fs.Published.EnvKeys, fs.Published.RevisionID)
	}
	if !reflect.DeepEqual(fs.Latest.EnvKeys, []string{"AA", "ZZ"}) || fs.Latest.RevisionID != "latest-rev" {
		t.Errorf("latest keys/revision: %v %q", fs.Latest.EnvKeys, fs.Latest.RevisionID)
	}
	if fs.Published.Env["MM"] != sentinel || fs.Latest.Env["ZZ"] != sentinel {
		t.Errorf("values must be in memory: %v %v", fs.Published.Env, fs.Latest.Env)
	}
	// Serialization never carries a value.
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), sentinel) {
		t.Errorf("JSON leaked an env value: %s", raw)
	}
	av, err := attributevalue.Marshal(fs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ReplaceAll(strings.TrimSpace(avString(av)), "\n", ""), sentinel) {
		t.Error("DynamoDB encoding leaked an env value")
	}
}

func avString(av any) string {
	b, _ := json.Marshal(av)
	return string(b)
}

func TestObserveRevisionIDsComeFromTheirOwnVersion(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	if fs.Published.RevisionID == "" || fs.Latest.RevisionID == "" || fs.Latest.RevisionID != fs.RevisionID {
		t.Errorf("revisions: published %q latest %q function %q", fs.Published.RevisionID, fs.Latest.RevisionID, fs.RevisionID)
	}
}

func TestObserveLatestDiffersFromPublished(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	if _, err := l.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String("fn"), MemorySize: aws.Int32(512)}); err != nil {
		t.Fatal(err)
	}
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	if fs.Latest.MemoryMB != 512 || fs.Published.MemoryMB != 128 {
		t.Errorf("latest %d published %d", fs.Latest.MemoryMB, fs.Published.MemoryMB)
	}
}

func TestObserveVersionCodeSHA256(t *testing.T) {
	t.Parallel()
	l, v1 := liveFn(t, "fn")
	if _, err := l.UpdateFunctionCode(t.Context(), &lambda.UpdateFunctionCodeInput{FunctionName: aws.String("fn"), ZipFile: []byte("v2")}); err != nil {
		t.Fatal(err)
	}
	v2 := publish(t, l, "fn")
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	m := s.Functions["fn"].VersionCodeSHA256
	if len(m) != 2 || m[v1] == "" || m[v2] == "" || m[v1] == m[v2] {
		t.Errorf("per-version code hashes: %v", m)
	}
	if m[v1] != s.Functions["fn"].PublishedCodeSHA256 {
		t.Error("alias version hash must match PublishedCodeSHA256")
	}
}

func TestObserveNormalizesWhatAWSOmits(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	s, err := observe.Observe(t.Context(), l, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]model.PublishedConfig{"published": s.Functions["fn"].Published, "latest": s.Functions["fn"].Latest} {
		if c.EphemeralStorageMB != 512 || c.Tracing != "PassThrough" || c.SnapStart != "None" {
			t.Errorf("%s defaults: ephemeral %d tracing %q snapstart %q", name, c.EphemeralStorageMB, c.Tracing, c.SnapStart)
		}
		if c.Logging == nil || c.Logging.LogFormat != "Text" || c.Logging.LogGroup != "" {
			t.Errorf("%s logging default: %+v", name, c.Logging)
		}
		if c.VPCSubnetIDs != nil || c.VPCSecurityGroupIDs != nil || c.KMSKeyArn != "" || c.DeadLetter != "" || c.FileSystemConfigs != nil {
			t.Errorf("%s must carry no VPC/KMS/DLQ/EFS: %+v", name, c)
		}
	}
}

func TestObserveFillsVersionLevelSettings(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	set := func(c *types.FunctionConfiguration) {
		c.EphemeralStorage = &types.EphemeralStorage{Size: aws.Int32(2048)}
		c.TracingConfig = &types.TracingConfigResponse{Mode: types.TracingModeActive}
		c.DeadLetterConfig = &types.DeadLetterConfig{TargetArn: aws.String("arn:aws:sqs:us-east-1:1:dlq")}
		c.KMSKeyArn = aws.String("arn:aws:kms:us-east-1:1:key/k")
		c.SnapStart = &types.SnapStartResponse{ApplyOn: types.SnapStartApplyOnPublishedVersions}
		c.VpcConfig = &types.VpcConfigResponse{SubnetIds: []string{"s-b", "s-a"}, SecurityGroupIds: []string{"g-2", "g-1"}, Ipv6AllowedForDualStack: aws.Bool(true)}
		c.FileSystemConfigs = []types.FileSystemConfig{
			{Arn: aws.String("arn:aws:efs:b"), LocalMountPath: aws.String("/mnt/b")},
			{Arn: aws.String("arn:aws:efs:a"), LocalMountPath: aws.String("/mnt/a")},
		}
		c.LoggingConfig = &types.LoggingConfig{LogFormat: types.LogFormatJson, LogGroup: aws.String("/g"), ApplicationLogLevel: types.ApplicationLogLevelInfo, SystemLogLevel: types.SystemLogLevelWarn}
	}
	h := withConfig(l, set, set)
	s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	fs := s.Functions["fn"]
	for name, c := range map[string]model.PublishedConfig{"published": fs.Published, "latest": fs.Latest} {
		if c.EphemeralStorageMB != 2048 || c.Tracing != "Active" || c.DeadLetter != "arn:aws:sqs:us-east-1:1:dlq" ||
			c.KMSKeyArn != "arn:aws:kms:us-east-1:1:key/k" || c.SnapStart != "PublishedVersions" || !c.VPCIPv6AllowedForDualStack {
			t.Errorf("%s settings: %+v", name, c)
		}
		if !reflect.DeepEqual(c.VPCSubnetIDs, []string{"s-a", "s-b"}) || !reflect.DeepEqual(c.VPCSecurityGroupIDs, []string{"g-1", "g-2"}) {
			t.Errorf("%s vpc: %v %v", name, c.VPCSubnetIDs, c.VPCSecurityGroupIDs)
		}
		if !reflect.DeepEqual(c.FileSystemConfigs, []model.FileSystemConfig{{ARN: "arn:aws:efs:a", LocalMountPath: "/mnt/a"}, {ARN: "arn:aws:efs:b", LocalMountPath: "/mnt/b"}}) {
			t.Errorf("%s efs must be sorted by ARN: %+v", name, c.FileSystemConfigs)
		}
		want := &model.LoggingConfig{LogFormat: "JSON", LogGroup: "/g", ApplicationLogLevel: "INFO", SystemLogLevel: "WARN"}
		if !reflect.DeepEqual(c.Logging, want) {
			t.Errorf("%s logging: %+v", name, c.Logging)
		}
	}
}

func TestObserveUnreadableEnvironmentIsNotSwallowed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		latest, qualified func(*types.FunctionConfiguration)
	}{
		"latest": {latest: func(c *types.FunctionConfiguration) {
			c.Environment = &types.EnvironmentResponse{Error: &types.EnvironmentError{ErrorCode: aws.String("AccessDeniedException"), Message: aws.String("kms")}}
		}},
		"published": {qualified: func(c *types.FunctionConfiguration) {
			c.Environment = &types.EnvironmentResponse{Error: &types.EnvironmentError{ErrorCode: aws.String("AccessDeniedException")}}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, _ := liveFn(t, "fn")
			s, err := observe.Observe(t.Context(), withConfig(l, tc.latest, tc.qualified), aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
			var oe *observe.Error
			if !errors.Is(err, observe.ErrEnvironmentUnreadable) || !errors.As(err, &oe) || oe.Function != "fn" {
				t.Fatalf("want typed ErrEnvironmentUnreadable, got %v", err)
			}
			if !strings.Contains(err.Error(), "AccessDeniedException") || s.Functions != nil {
				t.Errorf("error must carry the code and no snapshot: %v", err)
			}
		})
	}
}

func TestObservedFieldsMatchTheModel(t *testing.T) {
	t.Parallel()
	got := map[string]bool{}
	for _, f := range observe.ObservedFields() {
		got[f] = true
	}
	// Every persisted PublishedConfig field except revisionId must be listed,
	// and every listed field must exist: the list cannot drift from the model.
	want := map[string]bool{"codeSha256": true}
	rt := reflect.TypeFor[model.PublishedConfig]()
	for i := range rt.NumField() {
		tag := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if tag == "" || tag == "-" || tag == "revisionId" {
			continue
		}
		want[tag] = true
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ObservedFields = %v, want %v", got, want)
	}
	// Returned slice is a copy.
	observe.ObservedFields()[0] = "mutated"
	if observe.ObservedFields()[0] == "mutated" {
		t.Error("ObservedFields must return a copy")
	}
}

func TestObserveFileSystemsSameARNOrderIsDeterministic(t *testing.T) {
	t.Parallel()
	a := types.FileSystemConfig{Arn: aws.String("arn:aws:efs:x"), LocalMountPath: aws.String("/mnt/a")}
	b := types.FileSystemConfig{Arn: aws.String("arn:aws:efs:x"), LocalMountPath: aws.String("/mnt/b")}
	var snaps []model.Snapshot
	for _, in := range [][]types.FileSystemConfig{{a, b}, {b, a}} {
		l, _ := liveFn(t, "fn")
		h := withConfig(l, nil, func(c *types.FunctionConfiguration) { c.FileSystemConfigs = in })
		s, err := observe.Observe(t.Context(), h, aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
		if err != nil {
			t.Fatal(err)
		}
		snaps = append(snaps, s)
	}
	got := snaps[0].Functions["fn"].Published.FileSystemConfigs
	want := []model.FileSystemConfig{{ARN: "arn:aws:efs:x", LocalMountPath: "/mnt/a"}, {ARN: "arn:aws:efs:x", LocalMountPath: "/mnt/b"}}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(snaps[0].Functions["fn"].Published, snaps[1].Functions["fn"].Published) {
		t.Errorf("order depends on input: %+v vs %+v", got, snaps[1].Functions["fn"].Published.FileSystemConfigs)
	}
}

func TestObserveEmptyLogFormatDefaultsToText(t *testing.T) {
	t.Parallel()
	l, _ := liveFn(t, "fn")
	set := func(c *types.FunctionConfiguration) {
		c.LoggingConfig = &types.LoggingConfig{LogGroup: aws.String("/g"), SystemLogLevel: types.SystemLogLevelInfo}
	}
	s, err := observe.Observe(t.Context(), withConfig(l, set, set), aliasLive, []observe.Target{{Key: "fn", Name: "fn"}})
	if err != nil {
		t.Fatal(err)
	}
	want := &model.LoggingConfig{LogFormat: "Text", LogGroup: "/g", SystemLogLevel: "INFO"}
	fs := s.Functions["fn"]
	if !reflect.DeepEqual(fs.Published.Logging, want) || !reflect.DeepEqual(fs.Latest.Logging, want) {
		t.Errorf("logging: %+v / %+v, want %+v", fs.Published.Logging, fs.Latest.Logging, want)
	}
}

// newFake returns a fake whose updates settle at once: these tests seed their
// functions with an update followed by a publication and do not exercise the
// InProgress window (the fake leaves a function InProgress after an update, as AWS does).
func newFake() *fakes.Lambda {
	l := fakes.NewLambda(nil)
	l.SetUpdateSettleReads(0)
	return l
}
