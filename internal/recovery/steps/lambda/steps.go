// Package lambda holds the steps that put code and configuration on a Lambda
// function and publish a version (X3): UPDATE_CODE, UPDATE_PUBLISHED_CONFIG and
// PUBLISH_VERSION. Every AWS call goes through engine.Engine.Run, so each one is
// written to the ledger as INTENT before it is sent and closed after, runs under
// the lease guard and is retried or verified by the engine.
//
// # What a step does
//
//   - UpdateCode points $LATEST at the ZIP that P2 verified, by bucket, key AND
//     S3 object version (VerifiedZip.VersionID): Lambda then reads exactly the
//     bytes that were hashed. Without the version the step is refused before
//     anything is written. It waits until Lambda finishes the update and checks
//     that $LATEST has the expected CodeSha256.
//   - UpdateSettings applies the configuration fields that travel inside the
//     version (runtime, handler, role, memory, timeout, layers, environment,
//     VPC, SnapStart). A zero field is PRESERVE and is not touched.
//   - Publish makes a version from $LATEST without duplicating one. Inside the
//     call: (1) $LATEST must have the desired code and configuration; (2) when the
//     latest published version already has the same code and configuration it is
//     reused and PublishVersion is not called; (3) otherwise PublishVersion runs
//     with CodeSha256 (Lambda refuses if $LATEST moved) and a Description with
//     the operation and step number, so that if the response is lost the version
//     is found by that description instead of publishing another one; (4) the
//     PUBLISHED version, read with its own qualifier, must have the desired code
//     and configuration before the step is CONFIRMED. A published version is
//     immutable, so once Publish confirms, the alias can move to it knowing that
//     its configuration is the desired one, not just that of $LATEST. X6 calls
//     CheckPublishedVersion right before moving the alias as well.
//
// # Contract with the engine
//
//   - Mutating calls are sent with RetryMaxAttempts=1: the SDK must not retry
//     inside, because an attempt that applied the change followed by one that gets
//     a conflict would look like a rejection (engine package documentation). The
//     engine owns the retries. The production Lambda client should also be built
//     with that limit (see the report of X3).
//   - Each step has a Verify, so an ambiguous answer (timeout, 5xx, a lost
//     response, a retries-exhausted conflict or a stale RevisionId) is resolved by
//     reading AWS before the step is closed. The same functions (VerifyCode,
//     VerifySettings, VerifyPublish) resolve a step a cut process left INTENT or
//     UNKNOWN (engine.Resolve).
//   - AfterFailed is never set by these steps; the caller sets it only on a
//     rollback step or on the explicit retry of a step that verify found not
//     applied (see engine.Spec).
//   - A stale RevisionId (412) is never retried with the same value: the step is
//     FAILED. The caller re-observes the function (L1 Snapshot.RevisionID) and
//     builds a NEW step with the fresh value.
//
// # Secrets
//
// Environment values are secrets (resolved SSM). They are sent to Lambda and
// compared, but the ledger gets only the keys and a sha256 of the map, and
// neither telemetry nor errors ever carry a value.
package lambda

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awslambda "github.com/aws/aws-sdk-go-v2/service/lambda"
	lambdatypes "github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/engine"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	"github.com/Drafteame/draft-deploy/internal/recovery/telemetry"
)

// Runner is what the steps need from *engine.Engine.
type Runner interface {
	Run(ctx context.Context, spec engine.Spec) (engine.Result, error)
	// Next is the number the next step will get; Publish writes it in the
	// description of the version. Steps of one operation run one at a time.
	Next() int64
}

// Config configures New.
type Config struct {
	Engine Runner
	Lambda awsapi.Lambda
	OpID   string
	// Clock paces the polling of an updating function (default engine.RealClock).
	Clock        engine.Clock
	PollInterval time.Duration // default DefaultPollInterval
	ReadyTimeout time.Duration // default DefaultReadyTimeout
}

// Steps builds the steps of ONE operation.
type Steps struct {
	run          Runner
	api          awsapi.Lambda
	opID         string
	clock        engine.Clock
	pollInterval time.Duration
	readyTimeout time.Duration
}

// New validates cfg and returns the step builder.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.Lambda == nil || cfg.OpID == "" {
		return nil, fmt.Errorf("%w: an engine, a Lambda client and the operation id are required", ErrInvalidParams)
	}
	s := &Steps{run: cfg.Engine, api: cfg.Lambda, opID: cfg.OpID, clock: cfg.Clock, pollInterval: cfg.PollInterval, readyTimeout: cfg.ReadyTimeout}
	if s.clock == nil {
		s.clock = engine.RealClock{}
	}
	if s.pollInterval <= 0 {
		s.pollInterval = DefaultPollInterval
	}
	if s.readyTimeout <= 0 {
		s.readyTimeout = DefaultReadyTimeout
	}
	return s, nil
}

// singleAttempt keeps the SDK from retrying inside a mutating call.
func singleAttempt(o *awslambda.Options) { o.RetryMaxAttempts = 1 }

func (s *Steps) step(ctx context.Context, kind model.StepKind, fn string, desired map[string]any, afterFailed bool,
	call func(context.Context) (string, error), verify engine.VerifyFunc) (engine.Result, error) {
	return s.run.Run(ctx, engine.Spec{
		Kind: kind, Function: fn, Desired: canonical(desired), Call: call, Verify: verify, AfterFailed: afterFailed,
	})
}

// Code is the UPDATE_CODE step.
type Code struct {
	Function string
	// Bucket, Key and ObjectVersion name the ZIP P2 verified (VerifiedZip.Key and
	// .VersionID). ObjectVersion is mandatory.
	Bucket        string
	Key           string
	ObjectVersion string
	// CodeSHA256 is what Lambda will report for the ZIP: base64 of the digest
	// (CodeSHA256FromHex converts the manifest's hex sha256).
	CodeSHA256 string
	// Architecture ("arm64" or "x86_64") is sent with the code when not empty.
	Architecture string
	// RevisionID, when not empty, makes Lambda refuse the call if the function
	// changed since it was read (X7 extends its use).
	RevisionID  string
	AfterFailed bool
}

func (c Code) validate() error {
	switch {
	case c.Function == "" || c.Bucket == "" || c.Key == "" || c.CodeSHA256 == "":
		return fmt.Errorf("%w: function, bucket, key and code sha256 are required", ErrInvalidParams)
	case c.ObjectVersion == "":
		return ErrVersionIDRequired
	}
	return nil
}

func (c Code) desired() map[string]any {
	m := map[string]any{"codeSha256": c.CodeSHA256, "s3Bucket": c.Bucket, "s3Key": c.Key, "s3ObjectVersion": c.ObjectVersion}
	if c.Architecture != "" {
		m["architecture"] = c.Architecture
	}
	return m
}

func codeDiff(cfg *lambdatypes.FunctionConfiguration, want, arch string) []string {
	var d []string
	if aws.ToString(cfg.CodeSha256) != want {
		d = append(d, "code")
	}
	if arch != "" && viewOf(cfg).arch != arch {
		d = append(d, "architecture")
	}
	return d
}

// UpdateCode points $LATEST at the verified ZIP (step UPDATE_CODE). It does not
// publish.
func (s *Steps) UpdateCode(ctx context.Context, c Code) (engine.Result, error) {
	if err := c.validate(); err != nil {
		return engine.Result{}, err
	}
	call := func(ctx context.Context) (string, error) {
		if _, err := s.settle(ctx, c.Function, false); err != nil {
			return "", err
		}
		annotate := []telemetry.Attributer{telemetry.LambdaCodeSHA256(c.CodeSHA256)}
		if c.RevisionID != "" {
			annotate = append(annotate, telemetry.LambdaRevisionBefore(c.RevisionID))
		}
		telemetry.Annotate(ctx, annotate...)
		in := &awslambda.UpdateFunctionCodeInput{
			FunctionName: aws.String(c.Function), S3Bucket: aws.String(c.Bucket), S3Key: aws.String(c.Key),
			S3ObjectVersion: aws.String(c.ObjectVersion),
		}
		if c.Architecture != "" {
			in.Architectures = []lambdatypes.Architecture{lambdatypes.Architecture(c.Architecture)}
		}
		if c.RevisionID != "" {
			in.RevisionId = aws.String(c.RevisionID)
		}
		out, err := s.api.UpdateFunctionCode(ctx, in, singleAttempt)
		if err != nil {
			return "", err
		}
		if out != nil && out.RevisionId != nil {
			telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
		}
		cfg, err := s.settled(ctx, c.Function)
		if err != nil {
			return "", err
		}
		if d := codeDiff(cfg, c.CodeSHA256, c.Architecture); len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		return c.CodeSHA256, nil
	}
	return s.step(ctx, model.StepUpdateCode, c.Function, c.desired(), c.AfterFailed, call, s.VerifyCode(c))
}

// VerifyCode reads AWS and says whether $LATEST has the code of c. It also
// resolves an UPDATE_CODE step a cut process left INTENT or UNKNOWN.
func (s *Steps) VerifyCode(c Code) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		cfg, err := s.settle(ctx, c.Function, false)
		if err != nil {
			return false, "", err
		}
		applied := cfg.LastUpdateStatus != lambdatypes.LastUpdateStatusFailed && len(codeDiff(cfg, c.CodeSHA256, c.Architecture)) == 0
		return applied, c.CodeSHA256, nil
	}
}

// SettingsChange is the UPDATE_PUBLISHED_CONFIG step.
type SettingsChange struct {
	Function    string
	Settings    Settings
	RevisionID  string
	AfterFailed bool
}

func (c SettingsChange) validate() error {
	if c.Function == "" || c.Settings.empty() {
		return fmt.Errorf("%w: a function and at least one field to set are required", ErrInvalidParams)
	}
	return nil
}

// UpdateSettings applies the fields of the version's configuration (step
// UPDATE_PUBLISHED_CONFIG) to $LATEST and waits until Lambda is done.
func (s *Steps) UpdateSettings(ctx context.Context, c SettingsChange) (engine.Result, error) {
	if err := c.validate(); err != nil {
		return engine.Result{}, err
	}
	st := c.Settings
	call := func(ctx context.Context) (string, error) {
		if _, err := s.settle(ctx, c.Function, false); err != nil {
			return "", err
		}
		var attrs []telemetry.Attributer
		if st.MemoryMB != 0 {
			attrs = append(attrs, telemetry.LambdaMemoryMB(int64(st.MemoryMB)))
		}
		if st.TimeoutSec != 0 {
			attrs = append(attrs, telemetry.LambdaTimeoutS(int64(st.TimeoutSec)))
		}
		if c.RevisionID != "" {
			attrs = append(attrs, telemetry.LambdaRevisionBefore(c.RevisionID))
		}
		telemetry.Annotate(ctx, attrs...)
		out, err := s.api.UpdateFunctionConfiguration(ctx, configInput(c), singleAttempt)
		if err != nil {
			return "", err
		}
		if out != nil && out.RevisionId != nil {
			telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
		}
		cfg, err := s.settled(ctx, c.Function)
		if err != nil {
			return "", err
		}
		if d := settingsDiff(cfg, st); len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		return "", nil
	}
	return s.step(ctx, model.StepUpdatePublishedConfig, c.Function, st.desired(), c.AfterFailed, call, s.VerifySettings(c))
}

func configInput(c SettingsChange) *awslambda.UpdateFunctionConfigurationInput {
	st := c.Settings
	in := &awslambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(c.Function)}
	if st.Runtime != "" {
		in.Runtime = lambdatypes.Runtime(st.Runtime)
	}
	if st.Handler != "" {
		in.Handler = aws.String(st.Handler)
	}
	if st.Role != "" {
		in.Role = aws.String(st.Role)
	}
	if st.MemoryMB != 0 {
		in.MemorySize = aws.Int32(st.MemoryMB)
	}
	if st.TimeoutSec != 0 {
		in.Timeout = aws.Int32(st.TimeoutSec)
	}
	if st.SnapStart != "" {
		in.SnapStart = &lambdatypes.SnapStart{ApplyOn: lambdatypes.SnapStartApplyOn(st.SnapStart)}
	}
	if st.Layers != nil {
		in.Layers = append([]string{}, st.Layers...)
	}
	if st.Env != nil {
		vars := make(map[string]string, len(st.Env))
		for k, v := range st.Env {
			vars[k] = v
		}
		in.Environment = &lambdatypes.Environment{Variables: vars}
	}
	if st.VPC != nil {
		in.VpcConfig = &lambdatypes.VpcConfig{SubnetIds: append([]string{}, st.VPC.SubnetIDs...), SecurityGroupIds: append([]string{}, st.VPC.SecurityGroupIDs...)}
	}
	if c.RevisionID != "" {
		in.RevisionId = aws.String(c.RevisionID)
	}
	return in
}

// VerifySettings reads AWS and says whether $LATEST has the fields of c.
func (s *Steps) VerifySettings(c SettingsChange) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		cfg, err := s.settle(ctx, c.Function, false)
		if err != nil {
			return false, "", err
		}
		return cfg.LastUpdateStatus != lambdatypes.LastUpdateStatusFailed && len(settingsDiff(cfg, c.Settings)) == 0, "", nil
	}
}

// Published is what a published version must have.
type Published struct {
	CodeSHA256   string
	Architecture string
	Settings     Settings
}

func (p Published) diff(cfg *lambdatypes.FunctionConfiguration) []string {
	return append(codeDiff(cfg, p.CodeSHA256, p.Architecture), settingsDiff(cfg, p.Settings)...)
}

// Publish is the PUBLISH_VERSION step.
type Publish struct {
	Function    string
	Want        Published
	RevisionID  string
	AfterFailed bool
}

func (p Publish) validate() error {
	if p.Function == "" || p.Want.CodeSHA256 == "" {
		return fmt.Errorf("%w: function and code sha256 are required", ErrInvalidParams)
	}
	return nil
}

// PublishResult is how a Publish ended. Version is the number of the version the
// alias can move to; Reused says that no PublishVersion call was needed.
type PublishResult struct {
	engine.Result
	Version string
	Reused  bool
}

// description is written in the version so a lost response is resolved by
// finding it (SPEC: "se escribe el id del deploy y del paso en la descripción").
func (s *Steps) description(seq int64) string {
	return fmt.Sprintf("draft-deploy op=%s step=%d", s.opID, seq)
}

// Publish publishes a version from $LATEST without duplicating one (see the
// package documentation). The version number is the step's result.
func (s *Steps) Publish(ctx context.Context, p Publish) (PublishResult, error) {
	if err := p.validate(); err != nil {
		return PublishResult{}, err
	}
	seq := s.run.Next()
	reused := false
	call := func(ctx context.Context) (string, error) {
		reused = false
		latest, err := s.settle(ctx, p.Function, false)
		if err != nil {
			return "", err
		}
		if d := p.Want.diff(latest); len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		versions, err := s.versions(ctx, p.Function)
		if err != nil {
			return "", err
		}
		if last := lastPublished(versions); last != nil && sameConfiguration(last, latest) {
			reused = true
			return s.publishedAs(ctx, last), nil
		}
		in := &awslambda.PublishVersionInput{
			FunctionName: aws.String(p.Function), CodeSha256: latest.CodeSha256, Description: aws.String(s.description(seq)),
		}
		if p.RevisionID != "" {
			in.RevisionId = aws.String(p.RevisionID)
			telemetry.Annotate(ctx, telemetry.LambdaRevisionBefore(p.RevisionID))
		}
		out, err := s.api.PublishVersion(ctx, in, singleAttempt)
		if err != nil {
			return "", err
		}
		if out == nil || aws.ToString(out.Version) == "" {
			return "", unknownAfterCall("PublishVersion", errors.New("the answer has no version"))
		}
		if out.RevisionId != nil {
			telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
		}
		if err := s.CheckPublishedVersion(ctx, p.Function, aws.ToString(out.Version), p.Want); err != nil {
			if errors.Is(err, ErrPublishedMismatch) {
				return "", err
			}
			return "", unknownAfterCall("read the published version", err)
		}
		return s.publishedAs(ctx, &lambdatypes.FunctionConfiguration{Version: out.Version, CodeSha256: out.CodeSha256}), nil
	}
	res, err := s.step(ctx, model.StepPublishVersion, p.Function,
		map[string]any{"codeSha256": p.Want.CodeSHA256, "description": s.description(seq), "settings": p.Want.Settings.desired()},
		p.AfterFailed, call, s.VerifyPublish(p, seq))
	pr := PublishResult{Result: res, Reused: reused}
	if res.Status == model.StepConfirmed {
		pr.Version = res.Result
	}
	return pr, err
}

// publishedAs annotates the step with the version and returns its number.
func (s *Steps) publishedAs(ctx context.Context, c *lambdatypes.FunctionConfiguration) string {
	v := aws.ToString(c.Version)
	telemetry.Annotate(ctx, telemetry.LambdaVersion(v), telemetry.LambdaCodeSHA256(aws.ToString(c.CodeSha256)))
	return v
}

// CheckPublishedVersion reads the PUBLISHED version (its own qualifier, not
// $LATEST) and returns ErrPublishedMismatch, naming the fields, when it does not
// have the desired code or configuration. Publish runs it before confirming;
// X6 runs it right before moving the alias. A published version is immutable, so
// what it reports now is what the alias will serve.
func (s *Steps) CheckPublishedVersion(ctx context.Context, function, version string, want Published) error {
	if version == "" || version == "$LATEST" {
		return fmt.Errorf("%w: a published version number is required", ErrInvalidParams)
	}
	cfg, err := s.getFunction(ctx, function, version)
	if err != nil {
		return err
	}
	if d := want.diff(cfg); len(d) > 0 {
		return &mismatchError{kind: ErrPublishedMismatch, fields: d}
	}
	return nil
}

// VerifyPublish reads AWS and says whether the publish of step seq is there:
// first the version with this step's description, then the latest published
// version when it already has the desired code and configuration. A version with
// the description that does not match is not applied. The result is the version
// number. It also resolves a PUBLISH_VERSION step a cut process left INTENT or
// UNKNOWN (pass the number the step had).
func (s *Steps) VerifyPublish(p Publish, seq int64) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		versions, err := s.versions(ctx, p.Function)
		if err != nil {
			return false, "", err
		}
		tag := s.description(seq)
		for i := range versions {
			if aws.ToString(versions[i].Description) == tag {
				return len(p.Want.diff(&versions[i])) == 0, aws.ToString(versions[i].Version), nil
			}
		}
		if last := lastPublished(versions); last != nil && len(p.Want.diff(last)) == 0 {
			return true, aws.ToString(last.Version), nil
		}
		return false, "", nil
	}
}

// versions lists every published version (not $LATEST), following the markers.
func (s *Steps) versions(ctx context.Context, fn string) ([]lambdatypes.FunctionConfiguration, error) {
	var out []lambdatypes.FunctionConfiguration
	var marker *string
	for {
		page, err := s.api.ListVersionsByFunction(ctx, &awslambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn), Marker: marker})
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			if n := aws.ToString(v.Version); n != "" && n != "$LATEST" {
				out = append(out, v)
			}
		}
		if page.NextMarker == nil || aws.ToString(page.NextMarker) == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}

// lastPublished is the version with the highest number, or nil.
func lastPublished(vs []lambdatypes.FunctionConfiguration) *lambdatypes.FunctionConfiguration {
	var best *lambdatypes.FunctionConfiguration
	var bestN int64 = -1
	for i := range vs {
		n, err := strconv.ParseInt(aws.ToString(vs[i].Version), 10, 64)
		if err == nil && n > bestN {
			best, bestN = &vs[i], n
		}
	}
	return best
}
