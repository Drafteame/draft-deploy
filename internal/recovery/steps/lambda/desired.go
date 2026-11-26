package lambda

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// VPC is the placement of a function. A non-nil VPC with empty lists takes the
// function out of its VPC.
type VPC struct {
	SubnetIDs        []string
	SecurityGroupIDs []string
	IPv6DualStack    bool
}

// FileSystem is an EFS access point mounted in the function.
type FileSystem struct {
	ARN       string
	MountPath string
}

// Logging is the advanced logging configuration. In a comparison, the log
// group and the levels are compared only when they are set (Lambda fills
// defaults that depend on the function).
type Logging struct {
	Format           string // "Text" or "JSON"
	ApplicationLevel string
	SystemLevel      string
	LogGroup         string
}

// Settings are the configuration fields of a function that travel inside a
// published version (SPEC: "los que viajan dentro de la versión").
//
// In a step (UpdateSettings, Publish.Want) a zero value means PRESERVE: the field
// is not touched and not compared. SET is a non-zero value. REMOVE is an explicit
// empty value: a non-nil empty Layers, Env, FileSystems or VPC, or a pointer to an
// empty string (KMSKeyARN, DeadLetterARN).
//
// Env REPLACES the whole map: a partial Env deletes every other variable. It
// holds the RESOLVED values (SSM already read by the caller): they are secrets,
// so they are sent to Lambda and compared in memory, but the ledger gets only the
// keys, and neither telemetry nor errors carry a value.
//
// As a Baseline (Publish.Baseline) it is the FULL configuration observed in AWS:
// every field is compared, a zero field means the AWS default (no layers, no VPC,
// ephemeral storage 512, tracing PassThrough, SnapStart None...). Runtime,
// Handler, Role, Architecture, MemoryMB, TimeoutSec and EphemeralMB are required.
type Settings struct {
	Runtime string
	Handler string
	Role    string
	// Architecture ("arm64" or "x86_64") is compared, never sent here: it is
	// applied with the code (Code.Architecture).
	Architecture  string
	MemoryMB      int32
	TimeoutSec    int32
	EphemeralMB   int32
	SnapStart     string // "None" or "PublishedVersions"
	Tracing       string // "Active" or "PassThrough"
	KMSKeyARN     *string
	DeadLetterARN *string
	Layers        []string
	Env           map[string]string
	VPC           *VPC
	FileSystems   []FileSystem
	Logging       *Logging
}

func (s Settings) empty() bool {
	return s.Runtime == "" && s.Handler == "" && s.Role == "" && s.Architecture == "" && s.MemoryMB == 0 && s.TimeoutSec == 0 &&
		s.EphemeralMB == 0 && s.SnapStart == "" && s.Tracing == "" && s.KMSKeyARN == nil && s.DeadLetterARN == nil &&
		s.Layers == nil && s.Env == nil && s.VPC == nil && s.FileSystems == nil && s.Logging == nil
}

// validBaseline: the full configuration must at least say what every function has.
func (s Settings) validBaseline() bool {
	return s.Runtime != "" && s.Handler != "" && s.Role != "" && s.Architecture != "" && s.MemoryMB > 0 && s.TimeoutSec > 0 && s.EphemeralMB > 0
}

// overlay is base with every field that want sets (SET or REMOVE) replaced.
func overlay(base, want Settings) Settings {
	out := base
	str := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	str(&out.Runtime, want.Runtime)
	str(&out.Handler, want.Handler)
	str(&out.Role, want.Role)
	str(&out.Architecture, want.Architecture)
	str(&out.SnapStart, want.SnapStart)
	str(&out.Tracing, want.Tracing)
	if want.MemoryMB != 0 {
		out.MemoryMB = want.MemoryMB
	}
	if want.TimeoutSec != 0 {
		out.TimeoutSec = want.TimeoutSec
	}
	if want.EphemeralMB != 0 {
		out.EphemeralMB = want.EphemeralMB
	}
	if want.KMSKeyARN != nil {
		out.KMSKeyARN = want.KMSKeyARN
	}
	if want.DeadLetterARN != nil {
		out.DeadLetterARN = want.DeadLetterARN
	}
	if want.Layers != nil {
		out.Layers = want.Layers
	}
	if want.Env != nil {
		out.Env = want.Env
	}
	if want.VPC != nil {
		out.VPC = want.VPC
	}
	if want.FileSystems != nil {
		out.FileSystems = want.FileSystems
	}
	if want.Logging != nil {
		out.Logging = want.Logging
	}
	return out
}

// desired is the canonical form stored in STEP.desired (CONTRACTS, Conventions:
// canonical JSON, keys sorted). The environment goes in as its sorted KEYS only:
// no value and no hash of a value (a digest of low-entropy secrets would be a
// brute-force oracle, and nothing reads it: the real check compares against AWS
// in memory).
func (s Settings) desired() map[string]any {
	m := map[string]any{}
	set := func(k, v string) {
		if v != "" {
			m[k] = v
		}
	}
	set("runtime", s.Runtime)
	set("handler", s.Handler)
	set("role", s.Role)
	set("architecture", s.Architecture)
	set("snapStart", s.SnapStart)
	set("tracing", s.Tracing)
	num := func(k string, v int32) {
		if v != 0 {
			m[k] = v
		}
	}
	num("memoryMb", s.MemoryMB)
	num("timeoutSec", s.TimeoutSec)
	num("ephemeralMb", s.EphemeralMB)
	if s.KMSKeyARN != nil {
		m["kmsKeyArn"] = *s.KMSKeyARN
	}
	if s.DeadLetterARN != nil {
		m["deadLetterArn"] = *s.DeadLetterARN
	}
	if s.Layers != nil {
		m["layers"] = append([]string{}, s.Layers...)
	}
	if s.Env != nil {
		m["envKeys"] = slices.Sorted(maps.Keys(s.Env))
	}
	if s.VPC != nil {
		m["vpc"] = map[string]any{"subnets": sortedCopy(s.VPC.SubnetIDs), "securityGroups": sortedCopy(s.VPC.SecurityGroupIDs), "ipv6": s.VPC.IPv6DualStack}
	}
	if s.FileSystems != nil {
		fs := make([]any, 0, len(s.FileSystems))
		for _, f := range s.FileSystems {
			fs = append(fs, map[string]any{"arn": f.ARN, "mountPath": f.MountPath})
		}
		m["fileSystems"] = fs
	}
	if s.Logging != nil {
		m["logging"] = map[string]any{"format": s.Logging.Format, "applicationLevel": s.Logging.ApplicationLevel, "systemLevel": s.Logging.SystemLevel, "logGroup": s.Logging.LogGroup}
	}
	return m
}

func sortedCopy(in []string) []string {
	out := append([]string{}, in...)
	slices.Sort(out)
	return out
}

// canonical renders v as canonical JSON: sorted keys, no insignificant
// whitespace, no HTML escaping. v must be built from maps, slices and scalars.
func canonical(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return fmt.Sprintf("%q", "unencodable: "+err.Error())
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

// CodeSHA256FromHex converts the hex sha256 of a ZIP (model.ManifestFunction.ZipSHA256)
// to the form Lambda reports in CodeSha256: base64 of the raw digest.
func CodeSHA256FromHex(hexSum string) (string, error) {
	raw, err := hex.DecodeString(hexSum)
	if err != nil || len(raw) != sha256.Size {
		return "", fmt.Errorf("%w: %q is not a hex sha256", ErrInvalidParams, hexSum)
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// observed is what AWS reports for a function configuration: the Settings in
// their full form, the code hash, and whether the environment could be read.
type observed struct {
	Settings
	code   string
	envErr string // error code when Lambda could not decrypt the environment
}

func observe(c *lambdatypes.FunctionConfiguration) observed {
	o := observed{code: aws.ToString(c.CodeSha256)}
	s := &o.Settings
	s.Runtime, s.Handler, s.Role = string(c.Runtime), aws.ToString(c.Handler), aws.ToString(c.Role)
	s.MemoryMB, s.TimeoutSec = aws.ToInt32(c.MemorySize), aws.ToInt32(c.Timeout)
	if len(c.Architectures) > 0 {
		s.Architecture = string(c.Architectures[0])
	}
	s.EphemeralMB = 512
	if c.EphemeralStorage != nil && c.EphemeralStorage.Size != nil {
		s.EphemeralMB = *c.EphemeralStorage.Size
	}
	s.SnapStart = "None"
	if c.SnapStart != nil && c.SnapStart.ApplyOn != "" {
		s.SnapStart = string(c.SnapStart.ApplyOn)
	}
	s.Tracing = "PassThrough"
	if c.TracingConfig != nil && c.TracingConfig.Mode != "" {
		s.Tracing = string(c.TracingConfig.Mode)
	}
	s.KMSKeyARN = aws.String(aws.ToString(c.KMSKeyArn))
	dlq := ""
	if c.DeadLetterConfig != nil {
		dlq = aws.ToString(c.DeadLetterConfig.TargetArn)
	}
	s.DeadLetterARN = aws.String(dlq)
	s.Layers = []string{}
	for _, l := range c.Layers {
		s.Layers = append(s.Layers, aws.ToString(l.Arn))
	}
	s.Env = map[string]string{}
	if c.Environment != nil {
		maps.Copy(s.Env, c.Environment.Variables)
		if c.Environment.Error != nil {
			o.envErr = aws.ToString(c.Environment.Error.ErrorCode)
			if o.envErr == "" {
				o.envErr = "unknown"
			}
		}
	}
	s.VPC = &VPC{SubnetIDs: []string{}, SecurityGroupIDs: []string{}}
	if v := c.VpcConfig; v != nil {
		s.VPC = &VPC{SubnetIDs: sortedCopy(v.SubnetIds), SecurityGroupIDs: sortedCopy(v.SecurityGroupIds), IPv6DualStack: aws.ToBool(v.Ipv6AllowedForDualStack)}
	}
	s.FileSystems = []FileSystem{}
	for _, f := range c.FileSystemConfigs {
		s.FileSystems = append(s.FileSystems, FileSystem{ARN: aws.ToString(f.Arn), MountPath: aws.ToString(f.LocalMountPath)})
	}
	s.Logging = &Logging{Format: "Text"}
	if l := c.LoggingConfig; l != nil {
		s.Logging = &Logging{Format: string(l.LogFormat), ApplicationLevel: string(l.ApplicationLogLevel), SystemLevel: string(l.SystemLogLevel), LogGroup: aws.ToString(l.LogGroup)}
		if s.Logging.Format == "" {
			s.Logging.Format = "Text"
		}
	}
	return o
}

type fieldCheck struct {
	name string
	set  func(Settings) bool
	same func(want, have Settings) bool
}

func strField(name string, get func(*Settings) *string, deflt string) fieldCheck {
	return fieldCheck{
		name: name,
		set:  func(s Settings) bool { return *get(&s) != "" },
		same: func(w, h Settings) bool {
			want := *get(&w)
			if want == "" {
				want = deflt
			}
			return want == *get(&h)
		},
	}
}

func intField(name string, get func(*Settings) *int32, deflt int32) fieldCheck {
	return fieldCheck{
		name: name,
		set:  func(s Settings) bool { return *get(&s) != 0 },
		same: func(w, h Settings) bool {
			want := *get(&w)
			if want == 0 {
				want = deflt
			}
			return want == *get(&h)
		},
	}
}

func ptrField(name string, get func(*Settings) **string) fieldCheck {
	return fieldCheck{
		name: name,
		set:  func(s Settings) bool { return *get(&s) != nil },
		same: func(w, h Settings) bool { return aws.ToString(*get(&w)) == aws.ToString(*get(&h)) },
	}
}

var fieldChecks = []fieldCheck{
	strField("runtime", func(s *Settings) *string { return &s.Runtime }, ""),
	strField("handler", func(s *Settings) *string { return &s.Handler }, ""),
	strField("role", func(s *Settings) *string { return &s.Role }, ""),
	strField("architecture", func(s *Settings) *string { return &s.Architecture }, ""),
	intField("memorySize", func(s *Settings) *int32 { return &s.MemoryMB }, 0),
	intField("timeout", func(s *Settings) *int32 { return &s.TimeoutSec }, 0),
	intField("ephemeralStorage", func(s *Settings) *int32 { return &s.EphemeralMB }, 512),
	strField("snapStart", func(s *Settings) *string { return &s.SnapStart }, "None"),
	strField("tracing", func(s *Settings) *string { return &s.Tracing }, "PassThrough"),
	ptrField("kmsKeyArn", func(s *Settings) **string { return &s.KMSKeyARN }),
	ptrField("deadLetterConfig", func(s *Settings) **string { return &s.DeadLetterARN }),
	{
		name: "layers",
		set:  func(s Settings) bool { return s.Layers != nil },
		same: func(w, h Settings) bool { return slices.Equal(nilToEmpty(w.Layers), h.Layers) },
	},
	{
		name: "environment",
		set:  func(s Settings) bool { return s.Env != nil },
		same: func(w, h Settings) bool { return maps.Equal(w.Env, h.Env) || (len(w.Env) == 0 && len(h.Env) == 0) },
	},
	{
		name: "vpc",
		set:  func(s Settings) bool { return s.VPC != nil },
		same: func(w, h Settings) bool {
			v := w.VPC
			if v == nil {
				v = &VPC{}
			}
			return slices.Equal(sortedCopy(v.SubnetIDs), h.VPC.SubnetIDs) && slices.Equal(sortedCopy(v.SecurityGroupIDs), h.VPC.SecurityGroupIDs) &&
				v.IPv6DualStack == h.VPC.IPv6DualStack
		},
	},
	{
		name: "fileSystems",
		set:  func(s Settings) bool { return s.FileSystems != nil },
		same: func(w, h Settings) bool {
			return slices.Equal(sortedFS(w.FileSystems), sortedFS(h.FileSystems))
		},
	},
	{
		name: "logging",
		set:  func(s Settings) bool { return s.Logging != nil },
		same: func(w, h Settings) bool {
			l := w.Logging
			if l == nil {
				l = &Logging{}
			}
			format := l.Format
			if format == "" {
				format = "Text"
			}
			opt := func(want, have string) bool { return want == "" || want == have }
			return format == h.Logging.Format && opt(l.ApplicationLevel, h.Logging.ApplicationLevel) &&
				opt(l.SystemLevel, h.Logging.SystemLevel) && opt(l.LogGroup, h.Logging.LogGroup)
		},
	},
}

func nilToEmpty(in []string) []string {
	if in == nil {
		return []string{}
	}
	return in
}

func sortedFS(in []FileSystem) []FileSystem {
	out := append([]FileSystem{}, in...)
	slices.SortFunc(out, func(a, b FileSystem) int { return strings.Compare(a.ARN+"|"+a.MountPath, b.ARN+"|"+b.MountPath) })
	return out
}

// diff names the fields of want that the observed configuration does not have.
// With preserve, a field that want does not set is not compared; without it
// (a full configuration) every field is. It names fields only: values (env) are
// secrets and never appear in an error. When the environment is compared but
// Lambda could not read it (a KMS error) it returns an error instead of a
// mismatch that would never go away.
func (o observed) diff(want Settings, preserve bool) ([]string, error) {
	var d []string
	for _, f := range fieldChecks {
		if preserve && !f.set(want) {
			continue
		}
		if f.name == "environment" && o.envErr != "" {
			return nil, fmt.Errorf("%w: code %s", ErrEnvironmentUnreadable, o.envErr)
		}
		if !f.same(want, o.Settings) {
			d = append(d, f.name)
		}
	}
	return d, nil
}

// codeDiff is the code part of a comparison.
func (o observed) codeDiff(want string) []string {
	if o.code != want {
		return []string{"code"}
	}
	return nil
}

// sameConfiguration says whether two configurations are the same version of the
// function as far as a deploy cares: same code and every supported field.
func sameConfiguration(a, b *lambdatypes.FunctionConfiguration) bool {
	x, y := observe(a), observe(b)
	if x.code != y.code {
		return false
	}
	d, err := x.diff(y.Settings, false)
	return err == nil && len(d) == 0
}
