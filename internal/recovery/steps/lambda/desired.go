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
}

// Settings are the configuration fields that travel inside a published version
// (SPEC: "los que viajan dentro de la versión"). A zero value means PRESERVE
// (the field is not touched and not compared). SET is a non-zero value. REMOVE
// is an explicit empty value: a non-nil empty Layers or Env, or a non-nil empty
// VPC. Env holds the RESOLVED values (SSM already read by the caller): they are
// secrets, so they are never written to the ledger, to telemetry or to an error
// (only a digest is).
type Settings struct {
	Runtime    string
	Handler    string
	Role       string
	MemoryMB   int32
	TimeoutSec int32
	// SnapStart is "None" or "PublishedVersions".
	SnapStart string
	Layers    []string
	Env       map[string]string
	VPC       *VPC
}

func (s Settings) empty() bool {
	return s.Runtime == "" && s.Handler == "" && s.Role == "" && s.MemoryMB == 0 && s.TimeoutSec == 0 &&
		s.SnapStart == "" && s.Layers == nil && s.Env == nil && s.VPC == nil
}

// desired is the canonical form stored in STEP.desired (CONTRACTS, Conventions:
// canonical JSON, keys sorted). Env goes in as a digest, never as values.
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
	set("snapStart", s.SnapStart)
	if s.MemoryMB != 0 {
		m["memoryMb"] = s.MemoryMB
	}
	if s.TimeoutSec != 0 {
		m["timeoutSec"] = s.TimeoutSec
	}
	if s.Layers != nil {
		m["layers"] = append([]string{}, s.Layers...)
	}
	if s.Env != nil {
		m["env"] = map[string]any{"keys": slices.Sorted(maps.Keys(s.Env)), "sha256": envDigest(s.Env)}
	}
	if s.VPC != nil {
		m["vpc"] = map[string]any{"subnets": sortedCopy(s.VPC.SubnetIDs), "securityGroups": sortedCopy(s.VPC.SecurityGroupIDs)}
	}
	return m
}

func envDigest(env map[string]string) string {
	b, _ := json.Marshal(env) // map keys are sorted; strings cannot fail to encode
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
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

// view is the comparable part of a function configuration.
type view struct {
	code, arch, runtime, handler, role, snapStart string
	memory, timeout                               int32
	layers                                        []string
	env                                           map[string]string
	subnets, groups                               []string
}

func viewOf(c *lambdatypes.FunctionConfiguration) view {
	v := view{
		code: aws.ToString(c.CodeSha256), runtime: string(c.Runtime), handler: aws.ToString(c.Handler), role: aws.ToString(c.Role),
		memory: aws.ToInt32(c.MemorySize), timeout: aws.ToInt32(c.Timeout), snapStart: "None",
		layers: []string{}, env: map[string]string{},
	}
	if len(c.Architectures) > 0 {
		v.arch = string(c.Architectures[0])
	}
	if c.SnapStart != nil && c.SnapStart.ApplyOn != "" {
		v.snapStart = string(c.SnapStart.ApplyOn)
	}
	for _, l := range c.Layers {
		v.layers = append(v.layers, aws.ToString(l.Arn))
	}
	if c.Environment != nil {
		maps.Copy(v.env, c.Environment.Variables)
	}
	if c.VpcConfig != nil {
		v.subnets, v.groups = sortedCopy(c.VpcConfig.SubnetIds), sortedCopy(c.VpcConfig.SecurityGroupIds)
	} else {
		v.subnets, v.groups = []string{}, []string{}
	}
	return v
}

// settingsDiff names the Settings fields that the configuration does not have.
// It names fields only: values (env) are secrets and never appear in an error.
func settingsDiff(c *lambdatypes.FunctionConfiguration, s Settings) []string {
	have := viewOf(c)
	var d []string
	str := func(name, want, got string) {
		if want != "" && want != got {
			d = append(d, name)
		}
	}
	str("runtime", s.Runtime, have.runtime)
	str("handler", s.Handler, have.handler)
	str("role", s.Role, have.role)
	str("snapStart", s.SnapStart, have.snapStart)
	if s.MemoryMB != 0 && s.MemoryMB != have.memory {
		d = append(d, "memorySize")
	}
	if s.TimeoutSec != 0 && s.TimeoutSec != have.timeout {
		d = append(d, "timeout")
	}
	if s.Layers != nil && !slices.Equal(s.Layers, have.layers) {
		d = append(d, "layers")
	}
	if s.Env != nil && !maps.Equal(s.Env, have.env) {
		d = append(d, "environment")
	}
	if s.VPC != nil && (!slices.Equal(sortedCopy(s.VPC.SubnetIDs), have.subnets) || !slices.Equal(sortedCopy(s.VPC.SecurityGroupIDs), have.groups)) {
		d = append(d, "vpc")
	}
	return d
}

// sameConfiguration says whether two configurations are the same version of
// the function as far as a deploy cares: same code and same every compared field.
func sameConfiguration(a, b *lambdatypes.FunctionConfiguration) bool {
	x, y := viewOf(a), viewOf(b)
	return x.code == y.code && x.arch == y.arch && x.runtime == y.runtime && x.handler == y.handler && x.role == y.role &&
		x.snapStart == y.snapStart && x.memory == y.memory && x.timeout == y.timeout && slices.Equal(x.layers, y.layers) &&
		maps.Equal(x.env, y.env) && slices.Equal(x.subnets, y.subnets) && slices.Equal(x.groups, y.groups)
}
