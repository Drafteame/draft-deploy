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
//     that $LATEST has the expected CodeSha256. Result: {"codeSha256":"..."}.
//   - UpdateSettings applies the configuration fields that travel inside the
//     version. A zero field is PRESERVE and is not touched. Env REPLACES the whole
//     map (a partial Env deletes the other variables).
//   - Publish makes a version from $LATEST without duplicating one. The expected
//     state of the version is the Baseline (the full configuration observed in AWS,
//     built by G1 from the snapshot) overlaid with Want.Settings; it is compared in
//     EVERY supported field, so a manual edit of $LATEST that the plan does not
//     touch (for example the memory) is refused, not published. Inside the call:
//     (1) $LATEST must equal the expected state, else the step fails without
//     publishing (ErrLatestMismatch); (2) when the latest published version is the
//     same as $LATEST and passes CheckPublishedVersion it is reused and
//     PublishVersion is not called; (3) otherwise PublishVersion runs with
//     CodeSha256 (Lambda refuses if $LATEST moved) and a Description with the
//     operation and step number, so that if the response is lost the version is
//     found by that description instead of publishing another one; (4) the
//     PUBLISHED version, read with its own qualifier, must equal the expected state
//     before the step is CONFIRMED. A published version is immutable, so once
//     Publish confirms the alias can move to it knowing its configuration is the
//     expected one, not just that of $LATEST. Result: {"version":"7"}.
//   - If (4) fails (ErrPublishedMismatch) the version STAYS published and its
//     number is not stored in the ledger, so version cleanup (X9) cannot see it.
//     The error and PublishResult.Orphan name it so the caller can report it.
//
// X6 must call CheckPublishedVersion inside its UPDATE_ALIAS Spec.Call (after
// the engine's Guard), with Publish.Expected(), right before it moves the alias.
//
// # Contract with the engine
//
//   - Rule 5: the engine runs Guard once before the Call, but the Call waits for
//     Lambda (up to ReadyTimeout, minutes). Config.Guard (G1 passes lease.Guard)
//     runs IMMEDIATELY before every mutating call, with no I/O in between, and
//     before every poll read. If it fails AWS is not called by that attempt and the
//     step stays unapplied.
//   - Mutating calls are sent with RetryMaxAttempts=1: the SDK must not retry
//     inside, because an attempt that applied the change followed by one that gets
//     a conflict would look like a rejection (engine package documentation). The
//     engine owns the retries. The production Lambda client should also be built
//     with that limit (see the report of X3).
//   - Each step has a Verify, so an ambiguous answer (timeout, 5xx, a lost
//     response, a retries-exhausted conflict or a stale RevisionId) is resolved by
//     reading AWS before the step is closed. The same functions (VerifyCode,
//     VerifySettings, VerifyPublish) resolve a step a cut process left INTENT or
//     UNKNOWN (engine.Resolve; ResolvePublish finds the number of the step). They
//     are the single verifier of these three kinds.
//   - AfterFailed is never set by these steps; the caller sets it only on a
//     rollback step or on the explicit retry of a step that verify found not
//     applied (see engine.Spec).
//   - A stale RevisionId (412) is never retried with the same value: the step is
//     FAILED. The caller re-observes the function (L1 Snapshot.RevisionID) and
//     builds a NEW step with the fresh value.
//   - The total wait for a busy function is bounded per step (ReadyTimeout), not
//     per engine attempt.
//
// # Known limits (read before wiring G1)
//
//   - A function whose Environment Lambda cannot decrypt (a KMS error) makes EVERY
//     Publish fail with ErrEnvironmentUnreadable, even when the plan does not touch
//     the environment: by design, the comparison is complete and the environment is
//     part of it.
//   - Logging is compared only in the fields that the expected state sets (the log
//     group and the levels when not empty). If the Baseline does not carry them a
//     change there is a false negative: G1 must build the Baseline from a complete
//     observed configuration.
//   - The normalization of defaults (ephemeral storage 512, tracing PassThrough,
//     SnapStart None, no layers, no VPC, logging format Text) is an ASSUMPTION, not
//     verified against real AWS.
//
// # Secrets
//
// Environment values are secrets (resolved SSM). They are sent to Lambda and
// compared in memory, but the ledger gets only the sorted keys (no value, no
// hash), and neither telemetry nor errors carry a value: the text of AWS errors is
// not used, only the operation and the error code.
package lambda

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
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
	// Guard is the lease guard (G1 passes lease.Guard). Required. It runs right
	// before every mutating call and before every poll read.
	Guard func() error
	// OnRevision, when not nil, receives the SETTLED RevisionId of $LATEST after
	// UpdateFunctionCode and UpdateFunctionConfiguration, with the function name.
	// It is NOT the RevisionId in the response of the call: AWS moves the
	// RevisionId of $LATEST between that response and the settled state (T0 run
	// d15f566a, settled.revisionEqualsResponse = no), so the response one would
	// get a 412 on the next call that carries a RevisionId. It is handed
	// (adoptSettledRevision) only after the settled configuration matched what the
	// step requested.
	//
	// It is NOT handed when the settled configuration does not match what the
	// step requested (someone else changed a requested field meanwhile): that
	// foreign RevisionId is not adopted, the step ends with a mismatch and the
	// caller must Observe or Seed again. It is not handed either when the
	// mutation fails or the settled configuration has no RevisionId. It does not
	// change Desired or Result.
	//
	// Documented limit: a foreign change of a field the step did NOT request
	// leaves the settled configuration matching, so it cannot be told apart from
	// the move AWS makes on settle and its RevisionId is adopted
	// (TestUnrelatedForeignChangeIsNotDetectableAndIsAdopted).
	//
	// Not covered (residual window, the caller must refresh by reading): the
	// output of PublishVersion carries the RevisionId of the NEW VERSION, not of
	// $LATEST, so it is never passed; AddPermission and RemovePermission (X7)
	// return no RevisionId at all.
	OnRevision func(function, revisionID string)
	// Clock paces the polling of an updating function (default engine.RealClock).
	Clock        engine.Clock
	PollInterval time.Duration // default DefaultPollInterval
	ReadyTimeout time.Duration // default DefaultReadyTimeout, per step
}

// Steps builds the steps of ONE operation.
type Steps struct {
	run          Runner
	api          awsapi.Lambda
	opID         string
	guard        func() error
	onRevision   func(function, revisionID string)
	clock        engine.Clock
	pollInterval time.Duration
	readyTimeout time.Duration
}

// New validates cfg and returns the step builder.
func New(cfg Config) (*Steps, error) {
	if cfg.Engine == nil || cfg.Lambda == nil || cfg.OpID == "" || cfg.Guard == nil {
		return nil, fmt.Errorf("%w: an engine, a Lambda client, the operation id and the lease guard are required", ErrInvalidParams)
	}
	s := &Steps{run: cfg.Engine, api: cfg.Lambda, opID: cfg.OpID, guard: cfg.Guard, onRevision: cfg.OnRevision, clock: cfg.Clock, pollInterval: cfg.PollInterval, readyTimeout: cfg.ReadyTimeout}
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

// codeResult is the result of UPDATE_CODE (same key as the verifier of X2).
func codeResult(sha string) string { return canonical(map[string]any{"codeSha256": sha}) }

func (c Code) diff(cfg *lambdatypes.FunctionConfiguration) []string {
	o := observe(cfg)
	d := o.codeDiff(c.CodeSHA256)
	if c.Architecture != "" && o.Architecture != c.Architecture {
		d = append(d, "architecture")
	}
	return d
}

// adoptSettledRevision hands OnRevision the RevisionId of the SETTLED $LATEST.
// AWS moves the RevisionId of $LATEST between the response of UpdateFunctionCode
// or UpdateFunctionConfiguration and the settled state (T0 parity run:
// settled.revisionEqualsResponse = no), so the one in the response is stale for
// the next call that carries a RevisionId (it would get 412, which the engine does
// not retry). It is called only after the settled configuration matched what the
// step asked for. When it does not match (someone else changed the function
// meanwhile) the foreign RevisionId is NOT adopted: OnRevision is not called, the
// step ends with a mismatch, and Revisions.after Forgets the saved value, so the
// next RevisionId-carrying call needs Observe or Seed and the verification path
// decides, instead of silently chaining on top of a concurrent change.
//
// lambda.revision_id.after is the same settled value; it is not recorded for the
// RevisionId of the response, which is stale by then, nor on a mismatch.
func (s *Steps) adoptSettledRevision(ctx context.Context, function string, cfg *lambdatypes.FunctionConfiguration) {
	if cfg == nil || cfg.RevisionId == nil {
		return
	}
	telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(cfg.RevisionId)))
	if s.onRevision != nil {
		s.onRevision(function, aws.ToString(cfg.RevisionId))
	}
}

// UpdateCode points $LATEST at the verified ZIP (step UPDATE_CODE). It does not
// publish.
func (s *Steps) UpdateCode(ctx context.Context, c Code) (engine.Result, error) {
	if err := c.validate(); err != nil {
		return engine.Result{}, err
	}
	dl := s.deadline()
	call := func(ctx context.Context) (string, error) {
		if _, err := s.settle(ctx, c.Function, "", false, dl); err != nil {
			return "", err
		}
		attrs := []telemetry.Attributer{telemetry.LambdaCodeSHA256(c.CodeSHA256)}
		if c.RevisionID != "" {
			attrs = append(attrs, telemetry.LambdaRevisionBefore(c.RevisionID))
		}
		telemetry.Annotate(ctx, attrs...)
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
		if err := s.guard(); err != nil { // rule 5: nothing between the guard and the call
			return "", err
		}
		_, err := s.api.UpdateFunctionCode(ctx, in, singleAttempt)
		if err != nil {
			return "", safe("UpdateFunctionCode", err)
		}
		cfg, err := s.settled(ctx, c.Function)
		if err != nil {
			return "", err
		}
		if d := c.diff(cfg); len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		s.adoptSettledRevision(ctx, c.Function, cfg)
		return codeResult(c.CodeSHA256), nil
	}
	return s.step(ctx, model.StepUpdateCode, c.Function, c.desired(), c.AfterFailed, call, s.VerifyCode(c))
}

// VerifyCode reads AWS and says whether $LATEST has the code of c. It also
// resolves an UPDATE_CODE step a cut process left INTENT or UNKNOWN.
func (s *Steps) VerifyCode(c Code) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		cfg, err := s.settle(ctx, c.Function, "", false, s.deadline())
		if err != nil {
			return false, "", err
		}
		applied := cfg.LastUpdateStatus != lambdatypes.LastUpdateStatusFailed && len(c.diff(cfg)) == 0
		return applied, codeResult(c.CodeSHA256), nil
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

// postCallErr: an error found while checking after the mutation was accepted. A
// mismatch is definite; anything else (an unreadable environment) is not known.
func postCallErr(err error) error {
	if errors.Is(err, ErrEnvironmentUnreadable) {
		return fmt.Errorf("%w: %w", engine.ErrResultUnknown, err)
	}
	return err
}

// UpdateSettings applies the fields of the version's configuration (step
// UPDATE_PUBLISHED_CONFIG) to $LATEST and waits until Lambda is done.
func (s *Steps) UpdateSettings(ctx context.Context, c SettingsChange) (engine.Result, error) {
	if err := c.validate(); err != nil {
		return engine.Result{}, err
	}
	st := c.Settings
	dl := s.deadline()
	call := func(ctx context.Context) (string, error) {
		if _, err := s.settle(ctx, c.Function, "", false, dl); err != nil {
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
		in := configInput(c)
		if err := s.guard(); err != nil { // rule 5: nothing between the guard and the call
			return "", err
		}
		_, err := s.api.UpdateFunctionConfiguration(ctx, in, singleAttempt)
		if err != nil {
			return "", safe("UpdateFunctionConfiguration", err)
		}
		cfg, err := s.settled(ctx, c.Function)
		if err != nil {
			return "", err
		}
		d, err := observe(cfg).diff(st, true)
		if err != nil {
			return "", postCallErr(err)
		}
		if len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		s.adoptSettledRevision(ctx, c.Function, cfg)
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
	if st.EphemeralMB != 0 {
		in.EphemeralStorage = &lambdatypes.EphemeralStorage{Size: aws.Int32(st.EphemeralMB)}
	}
	if st.SnapStart != "" {
		in.SnapStart = &lambdatypes.SnapStart{ApplyOn: lambdatypes.SnapStartApplyOn(st.SnapStart)}
	}
	if st.Tracing != "" {
		in.TracingConfig = &lambdatypes.TracingConfig{Mode: lambdatypes.TracingMode(st.Tracing)}
	}
	if st.KMSKeyARN != nil {
		in.KMSKeyArn = aws.String(*st.KMSKeyARN)
	}
	if st.DeadLetterARN != nil {
		in.DeadLetterConfig = &lambdatypes.DeadLetterConfig{TargetArn: aws.String(*st.DeadLetterARN)}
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
		in.VpcConfig = &lambdatypes.VpcConfig{
			SubnetIds: append([]string{}, st.VPC.SubnetIDs...), SecurityGroupIds: append([]string{}, st.VPC.SecurityGroupIDs...),
			Ipv6AllowedForDualStack: aws.Bool(st.VPC.IPv6DualStack),
		}
	}
	if st.FileSystems != nil {
		in.FileSystemConfigs = []lambdatypes.FileSystemConfig{}
		for _, f := range st.FileSystems {
			in.FileSystemConfigs = append(in.FileSystemConfigs, lambdatypes.FileSystemConfig{Arn: aws.String(f.ARN), LocalMountPath: aws.String(f.MountPath)})
		}
	}
	if l := st.Logging; l != nil {
		lc := &lambdatypes.LoggingConfig{LogFormat: lambdatypes.LogFormat(l.Format)}
		if l.ApplicationLevel != "" {
			lc.ApplicationLogLevel = lambdatypes.ApplicationLogLevel(l.ApplicationLevel)
		}
		if l.SystemLevel != "" {
			lc.SystemLogLevel = lambdatypes.SystemLogLevel(l.SystemLevel)
		}
		if l.LogGroup != "" {
			lc.LogGroup = aws.String(l.LogGroup)
		}
		in.LoggingConfig = lc
	}
	if c.RevisionID != "" {
		in.RevisionId = aws.String(c.RevisionID)
	}
	return in
}

// VerifySettings reads AWS and says whether $LATEST has the fields of c.
func (s *Steps) VerifySettings(c SettingsChange) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		cfg, err := s.settle(ctx, c.Function, "", false, s.deadline())
		if err != nil {
			return false, "", err
		}
		d, err := observe(cfg).diff(c.Settings, true)
		if err != nil {
			return false, "", err
		}
		return cfg.LastUpdateStatus != lambdatypes.LastUpdateStatusFailed && len(d) == 0, "", nil
	}
}

// Published is what a published version must have: the code and the Settings
// that override the baseline. Publish.Expected returns it with the FULL Settings.
type Published struct {
	CodeSHA256 string
	Settings   Settings
}

// Publish is the PUBLISH_VERSION step.
type Publish struct {
	Function string
	// Want is the code and the fields the plan changes (zero = PRESERVE).
	Want Published
	// Baseline is the FULL configuration observed in AWS before the deploy, built
	// by G1 from the snapshot. The published version must equal Baseline overlaid
	// with Want.Settings in every supported field (see Settings). Required.
	Baseline    Settings
	RevisionID  string
	AfterFailed bool
}

func (p Publish) validate() error {
	switch {
	case p.Function == "" || p.Want.CodeSHA256 == "":
		return fmt.Errorf("%w: function and code sha256 are required", ErrInvalidParams)
	case !p.Baseline.validBaseline():
		return fmt.Errorf("%w: the full baseline configuration is required (runtime, handler, role, architecture, memory, timeout, ephemeral storage)", ErrInvalidParams)
	}
	return nil
}

// Expected is the state the published version must have: the baseline with the
// planned changes on top, and the code.
func (p Publish) Expected() Published {
	return Published{CodeSHA256: p.Want.CodeSHA256, Settings: overlay(p.Baseline, p.Want.Settings)}
}

// PublishResult is how a Publish ended. Version is the number of the version the
// alias can move to; Reused says that no PublishVersion call was needed. Orphan is
// set when a version WAS published but failed the check: it stays in AWS and is
// not recorded in the ledger.
type PublishResult struct {
	engine.Result
	Version string
	Reused  bool
	Orphan  string
}

func versionResult(v string) string { return canonical(map[string]any{"version": v}) }

// VersionOf extracts the version number from the Result of a PUBLISH_VERSION step.
func VersionOf(result string) (string, error) {
	var r struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal([]byte(result), &r); err != nil || r.Version == "" {
		return "", fmt.Errorf("%w: %q is not the result of a publish step", ErrInvalidParams, result)
	}
	return r.Version, nil
}

// description is written in the version so a lost response is resolved by
// finding it (SPEC: "se escribe el id del deploy y del paso en la descripción").
func (s *Steps) description(seq int64) string {
	return fmt.Sprintf("draft-deploy op=%s step=%d", s.opID, seq)
}

// publishedDiff compares a published version with the expected state (full).
func publishedDiff(cfg *lambdatypes.FunctionConfiguration, want Published) ([]string, error) {
	var d []string
	// Inactive is valid: Lambda frees the resources of an idle version and brings
	// it back when it is invoked, so refusing it would block every redeploy.
	if cfg.State == lambdatypes.StateFailed {
		d = append(d, "state")
	}
	o := observe(cfg)
	d = append(d, o.codeDiff(want.CodeSHA256)...)
	sd, err := o.diff(want.Settings, false)
	if err != nil {
		return nil, err
	}
	return append(d, sd...), nil
}

// Publish publishes a version from $LATEST without duplicating one (see the
// package documentation). The result of the step is {"version":"<n>"}.
func (s *Steps) Publish(ctx context.Context, p Publish) (PublishResult, error) {
	if err := p.validate(); err != nil {
		return PublishResult{}, err
	}
	seq := s.run.Next()
	if rv, ok := s.run.(interface {
		Reserve(context.Context) (context.Context, int64, func())
	}); ok {
		// Lanes run in parallel: the number must not move between here and the INTENT.
		var release func()
		ctx, seq, release = rv.Reserve(ctx)
		defer release()
	}
	exp := p.Expected()
	dl := s.deadline()
	reused, orphan := false, ""
	call := func(ctx context.Context) (string, error) {
		reused, orphan = false, ""
		latest, err := s.settle(ctx, p.Function, "", false, dl)
		if err != nil {
			return "", err
		}
		d, err := observe(latest).diff(exp.Settings, false)
		if err != nil {
			return "", err
		}
		d = append(observe(latest).codeDiff(exp.CodeSHA256), d...)
		if len(d) > 0 {
			return "", &mismatchError{kind: ErrLatestMismatch, fields: d}
		}
		versions, err := s.versions(ctx, p.Function)
		if err != nil {
			return "", err
		}
		if last := lastPublished(versions); last != nil && sameConfiguration(last, latest) {
			if err := s.checkVersion(ctx, p.Function, aws.ToString(last.Version), exp, dl, false); err != nil {
				return "", err
			}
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
		if err := s.guard(); err != nil { // rule 5: nothing between the guard and the call
			return "", err
		}
		out, err := s.api.PublishVersion(ctx, in, singleAttempt)
		if err != nil {
			return "", safe("PublishVersion", err)
		}
		if out == nil || aws.ToString(out.Version) == "" {
			return "", unknownAfterCall("PublishVersion", errors.New("the answer has no version"))
		}
		v := aws.ToString(out.Version)
		if out.RevisionId != nil {
			telemetry.Annotate(ctx, telemetry.LambdaRevisionAfter(aws.ToString(out.RevisionId)))
		}
		if err := s.checkVersion(ctx, p.Function, v, exp, s.deadline(), true); err != nil {
			var me *mismatchError
			if errors.As(err, &me) {
				me.version, orphan = v, v
			}
			return "", err
		}
		return s.publishedAs(ctx, &lambdatypes.FunctionConfiguration{Version: out.Version, CodeSha256: out.CodeSha256}), nil
	}
	res, err := s.step(ctx, model.StepPublishVersion, p.Function,
		map[string]any{"codeSha256": exp.CodeSHA256, "description": s.description(seq), "settings": exp.Settings.desired()},
		p.AfterFailed, call, s.VerifyPublish(p, seq))
	pr := PublishResult{Result: res, Reused: reused, Orphan: orphan}
	if res.Seq != 0 && res.Seq != seq {
		return pr, fmt.Errorf("%w: expected %d, got %d", ErrSeqMismatch, seq, res.Seq)
	}
	if res.Status == model.StepConfirmed {
		if v, verr := VersionOf(res.Result); verr == nil {
			pr.Version = v
		} else if err == nil {
			err = verr
		}
	}
	return pr, err
}

// publishedAs annotates the step with the version and returns the step result.
func (s *Steps) publishedAs(ctx context.Context, c *lambdatypes.FunctionConfiguration) string {
	v := aws.ToString(c.Version)
	telemetry.Annotate(ctx, telemetry.LambdaVersion(v), telemetry.LambdaCodeSHA256(aws.ToString(c.CodeSha256)))
	return versionResult(v)
}

// CheckPublishedVersion reads the PUBLISHED version (its own qualifier, not
// $LATEST), waits while it is Pending (SnapStart), and returns ErrPublishedMismatch,
// naming the fields, when it is Failed (Inactive is valid) or does not have the expected
// code and configuration. want is Publish.Expected(): the FULL state. Publish runs
// it before confirming and before reusing a version; X6 runs it inside its
// UPDATE_ALIAS Spec.Call, after the engine's Guard, right before it moves the
// alias. A published version is immutable, so what it reports is what the alias
// will serve. It makes AWS calls: never run it outside a Call or a Verify.
func (s *Steps) CheckPublishedVersion(ctx context.Context, function, version string, want Published) error {
	return s.checkVersion(ctx, function, version, want, s.deadline(), false)
}

func (s *Steps) checkVersion(ctx context.Context, function, version string, want Published, dl time.Time, afterCall bool) error {
	if version == "" || version == "$LATEST" {
		return fmt.Errorf("%w: a published version number is required", ErrInvalidParams)
	}
	cfg, err := s.settle(ctx, function, version, afterCall, dl)
	if err != nil {
		return err
	}
	d, err := publishedDiff(cfg, want)
	if err != nil {
		if afterCall {
			return postCallErr(err)
		}
		return err
	}
	if len(d) > 0 {
		return &mismatchError{kind: ErrPublishedMismatch, fields: d}
	}
	return nil
}

// VerifyPublish reads AWS and says whether the publish of step seq is there:
// first the version with this step's description, then, only if there is none,
// the latest published version when it already has the expected state. Both are
// compared in every supported field (Baseline and Want), as Publish does. A
// version with the description that does not match is not applied. The result
// is {"version":"<n>"}.
func (s *Steps) VerifyPublish(p Publish, seq int64) engine.VerifyFunc {
	return func(ctx context.Context) (bool, string, error) {
		exp := p.Expected()
		versions, err := s.versions(ctx, p.Function)
		if err != nil {
			return false, "", err
		}
		matches := func(c *lambdatypes.FunctionConfiguration) (bool, error) {
			d, err := publishedDiff(c, exp)
			return len(d) == 0, err
		}
		tag := s.description(seq)
		for i := range versions {
			if aws.ToString(versions[i].Description) == tag {
				ok, err := matches(&versions[i])
				return ok, versionResult(aws.ToString(versions[i].Version)), err
			}
		}
		if last := lastPublished(versions); last != nil {
			ok, err := matches(last)
			if err != nil {
				return false, "", err
			}
			if ok {
				return true, versionResult(aws.ToString(last.Version)), nil
			}
		}
		return false, "", nil
	}
}

// Resolver is what ResolvePublish needs from *engine.Engine.
type Resolver interface {
	Last() (model.Step, bool)
	Resolve(ctx context.Context, rs engine.ResolveSpec) (engine.Result, error)
}

// ResolvePublish is what resume runs when the last step of the ledger is a
// PUBLISH_VERSION left INTENT or UNKNOWN: it takes the number of that step (the
// one written in the description of the version) and resolves it with
// VerifyPublish. p must be the Publish the step was built from.
func (s *Steps) ResolvePublish(ctx context.Context, r Resolver, p Publish) (engine.Result, error) {
	if err := p.validate(); err != nil {
		return engine.Result{}, err
	}
	last, ok := r.Last()
	if !ok || last.Kind != model.StepPublishVersion {
		return engine.Result{}, fmt.Errorf("%w: the last step is not a PUBLISH_VERSION", ErrInvalidParams)
	}
	seq, err := strconv.ParseInt(strings.TrimPrefix(last.SK, model.StepPrefix(s.opID)), 10, 64)
	if err != nil || seq < 1 {
		return engine.Result{}, fmt.Errorf("%w: step row %q has no step number", ErrInvalidParams, last.SK)
	}
	return r.Resolve(ctx, engine.ResolveSpec{Function: p.Function, Verify: s.VerifyPublish(p, seq)})
}

// versions lists every published version (not $LATEST), following the markers.
func (s *Steps) versions(ctx context.Context, fn string) ([]lambdatypes.FunctionConfiguration, error) {
	var out []lambdatypes.FunctionConfiguration
	var marker *string
	for {
		page, err := s.api.ListVersionsByFunction(ctx, &awslambda.ListVersionsByFunctionInput{FunctionName: aws.String(fn), Marker: marker})
		if err != nil {
			return nil, safe("ListVersionsByFunction", err)
		}
		for _, v := range page.Versions {
			if n := aws.ToString(v.Version); n != "" && n != "$LATEST" {
				out = append(out, v)
			}
		}
		if aws.ToString(page.NextMarker) == "" {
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
