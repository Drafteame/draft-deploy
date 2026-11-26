package lambda

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
	"github.com/aws/smithy-go"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

func cfg() *lambdatypes.FunctionConfiguration {
	return &lambdatypes.FunctionConfiguration{
		CodeSha256: aws.String("sha"), Runtime: lambdatypes.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("role"), MemorySize: aws.Int32(128), Timeout: aws.Int32(10),
		Architectures: []lambdatypes.Architecture{lambdatypes.ArchitectureArm64},
	}
}

// Every supported field, alone, makes two configurations different.
func TestSameConfigurationSeesEveryField(t *testing.T) {
	t.Parallel()
	if !sameConfiguration(cfg(), cfg()) {
		t.Fatal("equal configurations must be the same")
	}
	for name, edit := range map[string]func(*lambdatypes.FunctionConfiguration){
		"code":    func(c *lambdatypes.FunctionConfiguration) { c.CodeSha256 = aws.String("other") },
		"runtime": func(c *lambdatypes.FunctionConfiguration) { c.Runtime = lambdatypes.RuntimeGo1x },
		"handler": func(c *lambdatypes.FunctionConfiguration) { c.Handler = aws.String("h") },
		"role":    func(c *lambdatypes.FunctionConfiguration) { c.Role = aws.String("r2") },
		"memory":  func(c *lambdatypes.FunctionConfiguration) { c.MemorySize = aws.Int32(256) },
		"timeout": func(c *lambdatypes.FunctionConfiguration) { c.Timeout = aws.Int32(11) },
		"arch": func(c *lambdatypes.FunctionConfiguration) {
			c.Architectures = []lambdatypes.Architecture{lambdatypes.ArchitectureX8664}
		},
		"env": func(c *lambdatypes.FunctionConfiguration) {
			c.Environment = &lambdatypes.EnvironmentResponse{Variables: map[string]string{"A": "1"}}
		},
		"layers": func(c *lambdatypes.FunctionConfiguration) { c.Layers = []lambdatypes.Layer{{Arn: aws.String("l")}} },
		"snapstart": func(c *lambdatypes.FunctionConfiguration) {
			c.SnapStart = &lambdatypes.SnapStartResponse{ApplyOn: lambdatypes.SnapStartApplyOnPublishedVersions}
		},
		"ephemeral": func(c *lambdatypes.FunctionConfiguration) {
			c.EphemeralStorage = &lambdatypes.EphemeralStorage{Size: aws.Int32(1024)}
		},
		"tracing": func(c *lambdatypes.FunctionConfiguration) {
			c.TracingConfig = &lambdatypes.TracingConfigResponse{Mode: lambdatypes.TracingModeActive}
		},
		"kms": func(c *lambdatypes.FunctionConfiguration) { c.KMSKeyArn = aws.String("k") },
		"dlq": func(c *lambdatypes.FunctionConfiguration) {
			c.DeadLetterConfig = &lambdatypes.DeadLetterConfig{TargetArn: aws.String("q")}
		},
		"filesystem": func(c *lambdatypes.FunctionConfiguration) {
			c.FileSystemConfigs = []lambdatypes.FileSystemConfig{{Arn: aws.String("a"), LocalMountPath: aws.String("/m")}}
		},
		"logging": func(c *lambdatypes.FunctionConfiguration) {
			c.LoggingConfig = &lambdatypes.LoggingConfig{LogFormat: lambdatypes.LogFormatJson}
		},
		"vpc subnets": func(c *lambdatypes.FunctionConfiguration) {
			c.VpcConfig = &lambdatypes.VpcConfigResponse{SubnetIds: []string{"s"}}
		},
		"vpc groups": func(c *lambdatypes.FunctionConfiguration) {
			c.VpcConfig = &lambdatypes.VpcConfigResponse{SecurityGroupIds: []string{"g"}}
		},
		"vpc ipv6": func(c *lambdatypes.FunctionConfiguration) {
			c.VpcConfig = &lambdatypes.VpcConfigResponse{Ipv6AllowedForDualStack: aws.Bool(true)}
		},
	} {
		other := cfg()
		edit(other)
		if sameConfiguration(cfg(), other) || sameConfiguration(other, cfg()) {
			t.Errorf("%s: a difference in this field was ignored", name)
		}
	}
}

func TestDefaultsAreNotDifferences(t *testing.T) {
	t.Parallel()
	c := cfg()
	c.SnapStart = &lambdatypes.SnapStartResponse{ApplyOn: lambdatypes.SnapStartApplyOnNone}
	c.EphemeralStorage = &lambdatypes.EphemeralStorage{Size: aws.Int32(512)}
	c.TracingConfig = &lambdatypes.TracingConfigResponse{Mode: lambdatypes.TracingModePassThrough}
	c.VpcConfig = &lambdatypes.VpcConfigResponse{}
	if !sameConfiguration(cfg(), c) {
		t.Fatal("what Lambda leaves out and what it reports as default is the same configuration")
	}
}

func TestSettingsDiffSnapStartDefaultsToNone(t *testing.T) {
	t.Parallel()
	o := observe(cfg())
	if d, err := o.diff(Settings{SnapStart: "None"}, true); err != nil || len(d) != 0 {
		t.Fatalf("None is the default: %v %v", d, err)
	}
	if d, _ := o.diff(Settings{SnapStart: "PublishedVersions"}, true); len(d) != 1 || d[0] != "snapStart" {
		t.Fatalf("diff = %v", d)
	}
	// PRESERVE does not compare; a full configuration does.
	if d, _ := o.diff(Settings{}, true); len(d) != 0 {
		t.Fatalf("PRESERVE compared something: %v", d)
	}
	if d, _ := o.diff(Settings{Runtime: "x"}, false); len(d) == 0 {
		t.Fatal("a full configuration compares every field")
	}
}

func TestPreserveRemoveAndSetOfCollections(t *testing.T) {
	t.Parallel()
	c := cfg()
	c.Layers = []lambdatypes.Layer{{Arn: aws.String("l")}}
	c.Environment = &lambdatypes.EnvironmentResponse{Variables: map[string]string{"A": "1"}}
	o := observe(c)
	if d, _ := o.diff(Settings{}, true); len(d) != 0 {
		t.Fatalf("nil is PRESERVE: %v", d)
	}
	if d, _ := o.diff(Settings{Layers: []string{}, Env: map[string]string{}}, true); len(d) != 2 {
		t.Fatalf("an explicit empty value is REMOVE and differs from what AWS has: %v", d)
	}
	if d, _ := o.diff(Settings{Layers: []string{"l"}, Env: map[string]string{"A": "1"}}, true); len(d) != 0 {
		t.Fatalf("diff = %v", d)
	}
}

func TestUnknownAfterCallIsAResultUnknownWithoutTheText(t *testing.T) {
	t.Parallel()
	err := unknownAfterCall("read", errors.New("quoted secret value"))
	if !errors.Is(err, engine.ErrResultUnknown) {
		t.Fatalf("err = %v", err)
	}
	if telemetry.ClassifyError(err) != telemetry.ClassLostResponse {
		t.Fatalf("class = %s", telemetry.ClassifyError(err))
	}
	if strings.Contains(err.Error(), "quoted secret value") {
		t.Fatalf("the text of the original error must not be shown: %v", err)
	}
}

func TestSafeErrorKeepsTheClassAndHidesTheText(t *testing.T) {
	t.Parallel()
	orig := &smithy.GenericAPIError{Code: "ThrottlingException", Message: "value=secret-123"}
	err := safe("PublishVersion", orig)
	if strings.Contains(err.Error(), "secret-123") || !strings.Contains(err.Error(), "ThrottlingException") {
		t.Fatalf("text = %q", err.Error())
	}
	if telemetry.ClassifyError(err) != telemetry.ClassThrottle {
		t.Fatalf("class = %s", telemetry.ClassifyError(err))
	}
	if got := errorCode(context.Canceled); got != "canceled" {
		t.Fatalf("code = %s", got)
	}
	if safe("x", nil) != nil {
		t.Fatal("nil stays nil")
	}
}

func TestVersionOf(t *testing.T) {
	t.Parallel()
	if v, err := VersionOf(versionResult("7")); err != nil || v != "7" {
		t.Fatalf("%q %v", v, err)
	}
	if versionResult("7") != `{"version":"7"}` || codeResult("abc") != `{"codeSha256":"abc"}` {
		t.Fatal("the results are canonical JSON with the keys of X2")
	}
	for _, bad := range []string{"", "7", `{"x":1}`} {
		if _, err := VersionOf(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestDesiredNeverHasEnvironmentValuesOrHashes(t *testing.T) {
	t.Parallel()
	d := canonical(Settings{Env: map[string]string{"B": "vb", "A": "va"}}.desired())
	if d != `{"envKeys":["A","B"]}` {
		t.Fatalf("desired = %s", d)
	}
}

func TestOverlayKeepsAnExplicitEmptyValue(t *testing.T) {
	t.Parallel()
	base := Settings{Layers: []string{"l"}, Env: map[string]string{"A": "1"}, MemoryMB: 128, FileSystems: []FileSystem{{ARN: "a"}}}
	got := overlay(base, Settings{Layers: []string{}, Env: map[string]string{}, FileSystems: []FileSystem{}})
	if got.Layers == nil || len(got.Layers) != 0 || got.Env == nil || len(got.Env) != 0 || got.FileSystems == nil || len(got.FileSystems) != 0 {
		t.Fatalf("REMOVE must win over the baseline: %+v", got)
	}
	if got := overlay(base, Settings{}); len(got.Layers) != 1 || got.Env["A"] != "1" || got.MemoryMB != 128 {
		t.Fatalf("PRESERVE must keep the baseline: %+v", got)
	}
}
