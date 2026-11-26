package lifecycle

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/planner"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Code is where the package lives: the S3 object P2 uploaded. ObjectVersion is
// required: it pins the exact bytes that were verified, not whatever the key
// holds when Lambda reads it.
type Code struct {
	Bucket        string
	Key           string
	ObjectVersion string
}

// CreateInput is everything CreateFunction asks Lambda. References (ssm:) must
// already be resolved by the caller. Tags, concurrency, asynchronous invocation
// and SnapStart are not part of it: other steps apply them (X4, X3).
type CreateInput struct {
	Name         string
	Role         string
	Runtime      string
	Handler      string
	Architecture string // "arm64" or "x86_64"
	MemoryMB     int32
	TimeoutSec   int32
	Layers       []string // order matters
	Env          map[string]string
	SubnetIDs    []string
	SecurityIDs  []string
	Code         Code
	// CodeSHA256 is the ZipSHA256 of the manifest (hex, or Lambda's base64). When
	// set, the verify requires the function to carry that code.
	CodeSHA256 string
}

func (in CreateInput) validate() error {
	switch {
	case validName(in.Name) != nil:
		return validName(in.Name)
	case in.Role == "", in.Runtime == "", in.Handler == "":
		return fmt.Errorf("%w: role, runtime and handler are required", ErrInvalidInput)
	case in.Code.Bucket == "", in.Code.Key == "", in.Code.ObjectVersion == "":
		return fmt.Errorf("%w: the code needs bucket, key and object version", ErrInvalidInput)
	case in.MemoryMB <= 0, in.TimeoutSec <= 0:
		return fmt.Errorf("%w: memory and timeout are required", ErrInvalidInput)
	case in.Architecture != "arm64" && in.Architecture != "x86_64":
		return fmt.Errorf("%w: architecture %q", ErrInvalidInput, in.Architecture)
	}
	return nil
}

func (in CreateInput) lambdaInput() *lambda.CreateFunctionInput {
	out := &lambda.CreateFunctionInput{
		FunctionName: aws.String(in.Name),
		Role:         aws.String(in.Role),
		Runtime:      lambdatypes.Runtime(in.Runtime),
		Handler:      aws.String(in.Handler),
		MemorySize:   aws.Int32(in.MemoryMB),
		Timeout:      aws.Int32(in.TimeoutSec),
		PackageType:  lambdatypes.PackageTypeZip,
		Publish:      false,
		Architectures: []lambdatypes.Architecture{
			lambdatypes.Architecture(in.Architecture),
		},
		Code: &lambdatypes.FunctionCode{
			S3Bucket:        aws.String(in.Code.Bucket),
			S3Key:           aws.String(in.Code.Key),
			S3ObjectVersion: aws.String(in.Code.ObjectVersion),
		},
	}
	if len(in.Layers) > 0 {
		out.Layers = slices.Clone(in.Layers)
	}
	if len(in.Env) > 0 {
		out.Environment = &lambdatypes.Environment{Variables: maps.Clone(in.Env)}
	}
	if len(in.SubnetIDs) > 0 || len(in.SecurityIDs) > 0 {
		out.VpcConfig = &lambdatypes.VpcConfig{SubnetIds: slices.Clone(in.SubnetIDs), SecurityGroupIds: slices.Clone(in.SecurityIDs)}
	}
	return out
}

// desired is Step.Desired: canonical JSON (sorted keys, no spaces). Environment
// variables appear by NAME only; their values may be secrets.
func (in CreateInput) desired() string {
	d := map[string]any{
		"function":     in.Name,
		"role":         in.Role,
		"runtime":      in.Runtime,
		"handler":      in.Handler,
		"architecture": in.Architecture,
		"memoryMb":     in.MemoryMB,
		"timeoutSec":   in.TimeoutSec,
		"s3Bucket":     in.Code.Bucket,
		"s3Key":        in.Code.Key,
		"s3Version":    in.Code.ObjectVersion,
		"envKeys":      sortedKeys(in.Env),
		"layers":       nonNil(in.Layers),
		"subnetIds":    sortedCopy(in.SubnetIDs),
		"securityIds":  sortedCopy(in.SecurityIDs),
	}
	if in.CodeSHA256 != "" {
		d["codeSha256"] = in.CodeSHA256
	}
	return canonical(d)
}

func canonical(v any) string {
	b, err := json.Marshal(v) // maps are written with sorted keys
	if err != nil {
		return "" // unreachable: only strings, numbers and slices go in
	}
	return string(b)
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func sortedCopy(s []string) []string {
	out := slices.Clone(s)
	if out == nil {
		out = []string{}
	}
	slices.Sort(out)
	return out
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// CreateFunction creates the function (see the package documentation).
func (s *Steps) CreateFunction(ctx context.Context, in CreateInput) (engine.Result, error) {
	if err := s.check(); err != nil {
		return engine.Result{}, err
	}
	if err := in.validate(); err != nil {
		return engine.Result{}, err
	}
	return s.Engine.Run(ctx, engine.Spec{
		Kind:     model.StepCreateFunction,
		Function: in.Name,
		Desired:  in.desired(),
		Call: func(ctx context.Context) (string, error) {
			telemetry.Annotate(ctx, telemetry.LambdaMemoryMB(int64(in.MemoryMB)), telemetry.LambdaTimeoutS(int64(in.TimeoutSec)))
			if in.CodeSHA256 != "" {
				telemetry.Annotate(ctx, telemetry.LambdaCodeSHA256(in.CodeSHA256))
			}
			if _, err := s.Lambda.CreateFunction(ctx, in.lambdaInput()); err != nil {
				return "", err
			}
			cfg, err := s.waitActive(ctx, in.Name)
			if err != nil {
				return "", err
			}
			return createResult(cfg), nil
		},
		Verify: s.VerifyCreate(in),
	})
}

func createResult(cfg *lambdatypes.FunctionConfiguration) string {
	return canonical(map[string]any{
		"codeSha256": aws.ToString(cfg.CodeSha256),
		"revisionId": aws.ToString(cfg.RevisionId),
	})
}

// waitActive polls until Lambda says the function is Active and not updating.
// The time it waits is reported to the step (recovery.step.wait). A function
// that never gets ready leaves the step UNKNOWN (it exists, but we cannot say it
// is usable): resume verifies it.
func (s *Steps) waitActive(ctx context.Context, name string) (cfg *lambdatypes.FunctionConfiguration, err error) {
	wctx, end := engine.StartWait(ctx)
	var polls int64
	defer func() { end(polls, err) }()
	clk := s.clock()
	deadline := clk.Now().Add(s.maxWait())
	for {
		polls++
		out, gerr := s.Lambda.GetFunction(wctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
		switch {
		case gerr != nil && telemetry.ClassifyError(gerr) != telemetry.ClassNotFound:
			return nil, gerr
		case gerr == nil && out.Configuration != nil:
			c := out.Configuration
			switch {
			case c.State == lambdatypes.StateFailed:
				return nil, fmt.Errorf("%w: %s", ErrCreateFailed, c.StateReasonCode)
			case c.State == lambdatypes.StateActive && c.LastUpdateStatus != lambdatypes.LastUpdateStatusInProgress:
				return c, nil
			}
		}
		if !clk.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: %s did not become Active in %s", engine.ErrResultUnknown, name, s.maxWait())
		}
		if serr := clk.Sleep(wctx, s.poll()); serr != nil {
			return nil, serr
		}
	}
}

// VerifyCreate is the engine.VerifyFunc of a create: it reads AWS and says
// whether the function is there exactly as asked. A function that exists with
// other code or settings is "not applied" (the step is FAILED; the function is
// somebody else's: that is drift). A function that is not ready yet cannot be
// judged: the read is reported as inconclusive and the step stays as it was.
func (s *Steps) VerifyCreate(in CreateInput) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		out, err := s.Lambda.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(in.Name)})
		if err != nil {
			if telemetry.ClassifyError(err) == telemetry.ClassNotFound {
				return false, "", nil
			}
			return false, "", err
		}
		cfg := out.Configuration
		if cfg == nil {
			return false, "", fmt.Errorf("%w: GetFunction answered without a configuration", ErrInvalidInput)
		}
		switch {
		case cfg.State == lambdatypes.StateFailed:
			return false, "", nil
		case cfg.State != lambdatypes.StateActive || cfg.LastUpdateStatus == lambdatypes.LastUpdateStatusInProgress:
			return false, "", fmt.Errorf("%w: %s is not ready (state %s)", engine.ErrResultUnknown, in.Name, cfg.State)
		}
		if !in.matches(cfg) {
			return false, "", nil
		}
		return true, createResult(cfg), nil
	}
}

func (in CreateInput) matches(c *lambdatypes.FunctionConfiguration) bool {
	if in.CodeSHA256 != "" && !sameSHA(in.CodeSHA256, aws.ToString(c.CodeSha256)) {
		return false
	}
	arch := "arm64"
	if len(c.Architectures) > 0 {
		arch = string(c.Architectures[0])
	}
	var env map[string]string
	if c.Environment != nil {
		env = c.Environment.Variables
	}
	var layers []string
	for _, l := range c.Layers {
		layers = append(layers, aws.ToString(l.Arn))
	}
	return sameRole(in.Role, aws.ToString(c.Role)) &&
		string(c.Runtime) == in.Runtime &&
		aws.ToString(c.Handler) == in.Handler &&
		arch == in.Architecture &&
		aws.ToInt32(c.MemorySize) == in.MemoryMB &&
		aws.ToInt32(c.Timeout) == in.TimeoutSec &&
		slices.Equal(layers, in.Layers) &&
		(len(env) == len(in.Env) && (len(env) == 0 || maps.Equal(env, in.Env)))
}

// sameRole: the desired role may be a name or a path instead of an ARN.
func sameRole(want, got string) bool {
	return want == got || strings.HasSuffix(got, "/"+want)
}

// sameSHA compares two SHA-256 values that may be hex (prepare) or base64 (Lambda).
func sameSHA(a, b string) bool {
	x, y := decodeSHA(a), decodeSHA(b)
	if x == nil || y == nil {
		return a == b && a != ""
	}
	return bytes.Equal(x, y)
}

func decodeSHA(s string) []byte {
	if len(s) == 64 {
		if b, err := hex.DecodeString(s); err == nil {
			return b
		}
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil && len(b) == 32 {
		return b
	}
	return nil
}

// CreateFromManifest builds the input of a CREATE function from its manifest
// entry. Lambda's own defaults apply to what the manifest leaves out (memory 128
// MB, timeout 3 s, handler "bootstrap", arm64 unless x86_64 is asked, as the
// deployer). Role and runtime are required. REMOVE and PRESERVE count as absent
// (there is nothing to remove from a function that does not exist). A field that
// still carries an unresolved reference is refused.
func CreateFromManifest(fn model.ManifestFunction, code Code) (CreateInput, error) {
	in := CreateInput{
		Name: fn.Name, Handler: "bootstrap", Architecture: "arm64", MemoryMB: 128, TimeoutSec: 3,
		Code: code, CodeSHA256: fn.ZipSHA256,
	}
	get := func(key string) (any, bool, error) { return manifestValue(fn.Config, key) }
	var err error
	str := func(key string, dst *string) {
		if v, ok, e := get(key); e != nil {
			err = e
		} else if ok && v != nil {
			*dst = scalar(v)
		}
	}
	num := func(key string, dst *int32) {
		if v, ok, e := get(key); e != nil {
			err = e
		} else if f, isNum := v.(float64); ok && isNum {
			*dst = int32(f)
		}
	}
	list := func(key string, dst *[]string) {
		if v, ok, e := get(key); e != nil {
			err = e
		} else if ok {
			*dst = toStrings(v)
		}
	}
	str(planner.ClassifyKeyRuntime, &in.Runtime)
	str(planner.ClassifyKeyRole, &in.Role)
	str(planner.ClassifyKeyHandler, &in.Handler)
	num(planner.ClassifyKeyMemory, &in.MemoryMB)
	num(planner.ClassifyKeyTimeout, &in.TimeoutSec)
	list(planner.ClassifyKeyLayers, &in.Layers)
	list(planner.ClassifyKeyVPCSubnets, &in.SubnetIDs)
	list(planner.ClassifyKeyVPCSecurityGroups, &in.SecurityIDs)
	if v, ok, e := get(planner.ClassifyKeyEnv); e != nil {
		err = e
	} else if m, isMap := v.(map[string]any); ok && isMap {
		in.Env = make(map[string]string, len(m))
		for k, e := range m {
			in.Env[k] = scalar(e)
		}
	}
	arch := ""
	if v, ok, e := get(planner.ClassifyKeyArchitectures); e != nil {
		err = e
	} else if l := toStrings(v); ok && len(l) > 0 {
		arch = l[0]
	}
	if arch == "" {
		str(planner.ClassifyKeyArchitecture, &arch)
	}
	if arch == "x86_64" {
		in.Architecture = "x86_64"
	}
	if err != nil {
		return CreateInput{}, err
	}
	if err := in.validate(); err != nil {
		return CreateInput{}, err
	}
	return in, nil
}

// manifestValue returns the SET value of a field normalized through JSON (numbers
// become float64, lists []any). Absent, PRESERVE and REMOVE are "not present".
func manifestValue(cfg map[string]model.ManifestField, key string) (any, bool, error) {
	f, ok := cfg[key]
	if !ok || f.Action != model.FieldSet {
		return nil, false, nil
	}
	if f.Value == nil {
		if f.Ref != "" {
			return nil, false, fmt.Errorf("%w: field %q has unresolved reference %q", ErrInvalidInput, key, f.Ref)
		}
		return nil, false, nil
	}
	raw, err := json.Marshal(f.Value)
	if err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", ErrInvalidInput, key, err)
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, false, fmt.Errorf("%w: field %q: %v", ErrInvalidInput, key, err)
	}
	return v, true, nil
}

func scalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%f", x), "0"), ".")
	}
	return fmt.Sprint(v)
}

func toStrings(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, len(x))
		for i, e := range x {
			out[i] = scalar(e)
		}
		return out
	case string:
		return []string{x}
	}
	return nil
}
