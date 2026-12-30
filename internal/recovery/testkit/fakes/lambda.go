package fakes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"github.com/aws/smithy-go"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// ErrResponseLost is returned by a Lambda call whose change was applied but
// whose response never reached the caller (see Lambda.LoseResponse).
var ErrResponseLost = errors.New("fakes: response lost after the change was applied")

// defaultSettleReads is how many reads of $LATEST report an update as
// InProgress before it turns Successful (see SetUpdateSettleReads).
const defaultSettleReads = 1

const (
	// defaultListPage is the page size of ListVersionsByFunction when MaxItems is not set.
	defaultListPage  = 50
	listMarkerPrefix = "v-"
)

const (
	latestQualifier = "$LATEST"
	fakeRegion      = "us-east-1"
	fakeAccount     = "123456789012"
)

// FunctionARN returns the ARN the fake gives to a function.
func FunctionARN(name string) string {
	return fmt.Sprintf("arn:aws:lambda:%s:%s:function:%s", fakeRegion, fakeAccount, name)
}

type version struct {
	cfg types.FunctionConfiguration
}

type alias struct {
	name        string
	description string
	version     string
	weights     map[string]float64
	revisionID  string
	// transitOne and transitZero are how many GetAlias reads still show the routing of the move that
	// re-provisioned the alias: the old version with weight 1, then with weight 0 (transitOld), before
	// the alias reads as the single new version.
	transitOne, transitZero int
	transitOld              string
}

// provConfig is one provisioned concurrency configuration.
type provConfig struct {
	requested int32
	status    types.ProvisionedConcurrencyStatusEnum
	reason    string
	pending   int // reads that still report IN_PROGRESS
	// moveFrom is the version the alias pointed to before the UpdateAlias that is
	// re-provisioning this config ("" when no move is in progress). When the config
	// turns READY the RevisionIds of the alias and of both versions move, see
	// finishMove.
	moveFrom string
}

type function struct {
	latest       types.FunctionConfiguration
	dirty        bool // $LATEST changed since the last published version
	versions     []*version
	aliases      map[string]*alias
	reserved     *int32
	provisioned  map[string]*provConfig
	lastVersion  int
	eventInvoke  map[string]lambda.PutFunctionEventInvokeConfigInput
	eventInvokeT map[string]time.Time
	tags         map[string]string
	policies     map[string]*policy // by qualifier ("" is $LATEST), see lambda_policy.go
	settleLeft   int                // reads of $LATEST that still report LastUpdateStatus InProgress
	movePending  bool               // $LATEST RevisionId has to move when the last update settles, see settleMove
}

// Lambda is an in-memory fake of awsapi.Lambda. It models RevisionId (changes
// on every modification of code, configuration or versions, and of an alias;
// rejected when it does not match), immutable published versions, aliases with
// weighted routing, reserved and provisioned concurrency, asynchronous
// invocation config and tags. It can also lose a response after applying the
// change (LoseResponse) or reject a call without applying it (RejectNext), and
// it implements awsapi.LambdaInvoker (see Invoke).
//
// RevisionId of $LATEST changes with code, configuration and version publication,
// and (confirmed by the T0 parity run against AWS, run 19bf12f0) with
// PutFunctionConcurrency, PutProvisionedConcurrencyConfig, TagResource and
// UntagResource. DeleteFunctionConcurrency does the same on the owner's word and
// by symmetry; the log does not show it. DeleteProvisionedConcurrencyConfig on an
// alias moves it (T0 run d15f566a). It is not known whether the asynchronous
// invocation config calls and UpdateAlias move it, so they do not. An alias has its own RevisionId.
//
// Provisioned concurrency on an ALIAS also moves the RevisionId of the published
// version the alias points to (T0 run d15f566a): Put and Delete; Delete also moves
// the one of $LATEST. The alias's own RevisionId does not move. On a version
// qualifier it is unconfirmed and nothing but the Put's $LATEST moves.
//
// UpdateFunctionCode and UpdateFunctionConfiguration leave the function with
// LastUpdateStatus InProgress, as AWS does (T0 run 19bf12f0: a PublishVersion or
// UpdateFunctionCode right after an update got 409 ResourceConflictException):
// the status turns Successful after SetUpdateSettleReads reads of $LATEST
// (GetFunction without qualifier or with $LATEST; default 1), and until then
// another UpdateFunctionCode, UpdateFunctionConfiguration or PublishVersion
// fails with ResourceConflictException and changes nothing.
//
// Moving an alias that has provisioned concurrency to another version (UpdateAlias,
// a rollback included) re-provisions it (T0 run 272be83e): the status goes
// IN_PROGRESS, the RevisionId of the new version moves right away, and when the
// config turns READY the RevisionIds of the alias and of both versions move (see
// reprovision). Moving an alias without provisioned concurrency changes nothing new.
//
// Known limits, not modeled: provisioned concurrency is not checked against
// reserved concurrency (the real limit is not verified here); versions are never
// reclaimed.
//
// Resource policies (AddPermission, RemovePermission, GetPolicy) have their own
// RevisionId, separate from the function's, and do not move the function's (see
// lambda_policy.go).
type Lambda struct {
	mu     sync.Mutex
	clock  func() time.Time
	rev    int64
	funcs  map[string]*function
	calls  map[string]int
	lose   map[string]int
	reject map[string][]error

	provReadyAfter int
	// weightedOne and weightedZero are how many GetAlias reads show the old version with weight 1, then
	// with weight 0, after a move of an alias that has provisioned concurrency.
	weightedOne, weightedZero int
	// noListTags models a role without lambda:ListTags: ListTags is AccessDenied and GetFunction
	// silently omits Tags (documented AWS behavior; the omission is not measured by T0).
	noListTags    bool
	rejectPutInPC error // a Put on a config that is IN_PROGRESS fails with it (default: the measured 400); nil accepts it
	settleReads   int   // reads of $LATEST an update stays InProgress for
	revOnSettle   bool
	handlers      map[handlerKey]InvokeHandler
	invocations   map[string][]Invocation
	roller        func() float64
}

// NewLambda returns an empty fake. A nil clock uses time.Now.
func NewLambda(clock func() time.Time) *Lambda {
	if clock == nil {
		clock = time.Now
	}
	return &Lambda{
		clock:       clock,
		settleReads: defaultSettleReads,
		revOnSettle: true,
		funcs:       map[string]*function{},
		calls:       map[string]int{},
		lose:        map[string]int{},
		reject:      map[string][]error{},

		rejectPutInPC: putInProgressError(),

		handlers:    map[handlerKey]InvokeHandler{},
		invocations: map[string][]Invocation{},
		roller:      func() float64 { return 0.999 },
	}
}

// LoseResponse makes the next n calls of method (for example
// "UpdateFunctionConfiguration") apply their change and then return
// ErrResponseLost with no output.
func (l *Lambda) LoseResponse(method string, n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lose[method] += n
}

// RejectNext makes the next call of method fail with err without applying
// anything. Use it for throttling, a 5xx, or to simulate an update in progress:
//
//	l.RejectNext("UpdateFunctionConfiguration", &types.ResourceConflictException{Message: aws.String("The operation cannot be performed at this time. An update is in progress for resource")})
//
// Errors are returned raw, as the typed SDK errors or the error passed in, and
// not wrapped in *smithy.OperationError as the real client does: match them with
// errors.As, never with a type assertion or a comparison.
func (l *Lambda) RejectNext(method string, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.reject[method] = append(l.reject[method], err)
}

// CallCount returns how many times method was called, including rejected ones.
func (l *Lambda) CallCount(method string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls[method]
}

// RouteInvocation returns the version an invocation of the alias would reach
// given roll in [0,1). It is a test helper, not a Lambda API: additional
// versions are taken in alphabetical order of version string, each owning the
// next slice [acc, acc+weight) of the roll; whatever is left goes to the alias
// primary version. Real Lambda routes randomly.
func (l *Lambda) RouteInvocation(fnName, aliasName string, roll float64) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.fn(fnName)
	if err != nil {
		return "", err
	}
	if _, ok := f.aliases[aliasName]; !ok {
		return "", notFound("Alias not found: " + aliasName)
	}
	return f.route(aliasName, roll), nil
}

func notFound(msg string) error { return &types.ResourceNotFoundException{Message: aws.String(msg)} }

func (l *Lambda) nextRev() string {
	l.rev++
	return fmt.Sprintf("00000000-0000-4000-8000-%012d", l.rev)
}

func (l *Lambda) now() string { return l.clock().UTC().Format("2006-01-02T15:04:05.000+0000") }

func (l *Lambda) fn(name string) (*function, error) {
	if err := checkLookupName(name); err != nil {
		return nil, err
	}
	f, ok := l.funcs[baseName(name)]
	if !ok {
		return nil, notFound("Function not found: " + FunctionARN(baseName(name)))
	}
	if f.latest.LastUpdateStatus != types.LastUpdateStatusInProgress {
		// An update that settled at once (settle reads 0) moves the RevisionId
		// between its response and the first later call, as AWS does.
		f.settleMove(l)
	}
	return f, nil
}

// baseName accepts a plain name or a full function ARN.
func baseName(name string) string {
	if strings.HasPrefix(name, "arn:") {
		parts := strings.Split(name, ":")
		if len(parts) >= 7 {
			return parts[6]
		}
	}
	return name
}

// begin records the call and reports an injected rejection. It must be called
// with l.mu held.
func (l *Lambda) begin(method string) error {
	l.calls[method]++
	if q := l.reject[method]; len(q) > 0 {
		l.reject[method] = q[1:]
		return q[0]
	}
	return nil
}

// finish drops a successful output when the response is meant to be lost.
func finish[T any](l *Lambda, method string, out *T, err error) (*T, error) {
	if err == nil && l.lose[method] > 0 {
		l.lose[method]--
		return nil, ErrResponseLost
	}
	return out, err
}

// mutate runs a writer under the lock with call accounting and fault hooks.
func mutate[T any](l *Lambda, method string, apply func() (*T, error)) (*T, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.begin(method); err != nil {
		return nil, err
	}
	out, err := apply()
	return finish(l, method, out, err)
}

// read runs a reader under the lock with call accounting and fault hooks.
func read[T any](l *Lambda, method string, get func() (*T, error)) (*T, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.begin(method); err != nil {
		return nil, err
	}
	return get()
}

func checkRevision(have string, want *string) error {
	if want != nil && *want != have {
		return &types.PreconditionFailedException{Message: aws.String(
			"The Revision Id provided does not match the latest Revision Id. Call the GetFunction/GetAlias API to retrieve the latest Revision Id")}
	}
	return nil
}

func (f *function) touch(l *Lambda) {
	f.latest.RevisionId = aws.String(l.nextRev())
	f.latest.LastModified = aws.String(l.now())
	f.dirty = true
}

// bumpRevision moves the RevisionId of $LATEST without marking it changed since
// the last published version: PublishVersion still has nothing to publish. AWS
// does this for reserved and provisioned concurrency and for tags (T0 run
// 19bf12f0), which change the function resource but not its code or configuration.
func (f *function) bumpRevision(l *Lambda) {
	f.latest.RevisionId = aws.String(l.nextRev())
}

// settleMove moves the RevisionId of $LATEST once for the update that is
// settling: the RevisionId in the response of UpdateFunctionCode and
// UpdateFunctionConfiguration is not the one of the settled function (T0 run
// against AWS: settled.revisionEqualsResponse = no).
func (f *function) settleMove(l *Lambda) {
	if f.movePending {
		f.movePending = false
		f.bumpRevision(l)
	}
}

// bumpAliasTarget moves the RevisionId of the published version an alias points
// to, when q is an alias: provisioned concurrency on an alias changes that
// version (T0 run d15f566a, put/delete_provisioned_concurrency_alias: version and
// aliasFn changed), not the alias's own RevisionId. A weighted second version is
// not touched (unconfirmed). Nothing happens when q is a version number or the
// alias points to $LATEST.
func (f *function) bumpAliasTarget(l *Lambda, q string) {
	a, ok := f.aliases[q]
	if !ok {
		return
	}
	for _, v := range f.versions {
		if aws.ToString(v.cfg.Version) == a.version {
			v.cfg.RevisionId = aws.String(l.nextRev())
		}
	}
}

// reprovision models what AWS does when an alias that has provisioned concurrency
// is moved to another version (T0 run 272be83e, provisioned_concurrency_alias_move):
// the config goes IN_PROGRESS again (it is provisioned for the new version, about 3
// minutes on AWS) and the RevisionId of the new version moves right after the
// call. When the config turns READY (finishMove) the RevisionIds of the alias,
// the old version and the new one move. It becomes READY after the same number of
// reads as a first Put (SetProvisionedReadyAfter), and at least one read reports
// IN_PROGRESS. It applies to a move back (rollback) as well. A change of
// description or routing weights alone does not re-provision (unconfirmed).
func (f *function) reprovision(l *Lambda, a *alias, p *provConfig, oldVersion string) {
	p.status, p.reason = types.ProvisionedConcurrencyStatusEnumInProgress, ""
	p.pending = max(l.provReadyAfter, 1)
	p.moveFrom = oldVersion
	f.bumpAliasTarget(l, a.name)
}

// finishMove moves the RevisionIds that AWS moves when the re-provisioning of a
// moved alias ends: the alias, the version it pointed to and the one it points to.
func (f *function) finishMove(l *Lambda, a *alias, p *provConfig) {
	from := p.moveFrom
	p.moveFrom = ""
	a.revisionID = l.nextRev()
	for _, v := range f.versions {
		if ver := aws.ToString(v.cfg.Version); ver == from || ver == a.version {
			v.cfg.RevisionId = aws.String(l.nextRev())
		}
	}
}

// busy is the 409 AWS answers to a change of a function whose
// previous update has not finished.
func (f *function) busy() error {
	if f.latest.LastUpdateStatus == types.LastUpdateStatusInProgress {
		return &types.ResourceConflictException{Message: aws.String(
			"The operation cannot be performed at this time. An update is in progress for resource: " + aws.ToString(f.latest.FunctionArn))}
	}
	return nil
}

// startUpdate marks the function as updating after a code or configuration
// change: InProgress until settleReads reads of $LATEST have happened.
func (f *function) startUpdate(l *Lambda) {
	f.movePending = l.revOnSettle
	if l.settleReads <= 0 {
		f.latest.LastUpdateStatus = types.LastUpdateStatusSuccessful
		f.settleLeft = 0
		return
	}
	f.latest.LastUpdateStatus = types.LastUpdateStatusInProgress
	f.settleLeft = l.settleReads
}

func (f *function) version(q string) (*types.FunctionConfiguration, bool) {
	for _, v := range f.versions {
		if aws.ToString(v.cfg.Version) == q {
			c := v.cfg
			return &c, true
		}
	}
	return nil, false
}

// resolve maps a qualifier (empty, $LATEST, a version number or an alias name)
// to a configuration copy.
func (f *function) resolve(q string) (*types.FunctionConfiguration, error) {
	if q == "" || q == latestQualifier {
		c := f.latest
		return &c, nil
	}
	if a, ok := f.aliases[q]; ok {
		q = a.version
	}
	if c, ok := f.version(q); ok {
		return c, nil
	}
	return nil, notFound("Function not found: " + aws.ToString(f.latest.FunctionArn) + ":" + q)
}

// publish snapshots $LATEST as a new version, or returns the last version when
// nothing changed since it was published (as Lambda does).
func (f *function) publish(l *Lambda, desc *string) *types.FunctionConfiguration {
	if !f.dirty && len(f.versions) > 0 {
		c := f.versions[len(f.versions)-1].cfg
		return &c
	}
	f.lastVersion++
	n := f.lastVersion
	c := f.latest
	c.Version = aws.String(strconv.Itoa(n))
	c.FunctionArn = aws.String(FunctionARN(aws.ToString(f.latest.FunctionName)) + ":" + strconv.Itoa(n))
	c.RevisionId = aws.String(l.nextRev())
	c.LastUpdateStatus = types.LastUpdateStatusSuccessful // a version is a settled snapshot
	if desc != nil {
		c.Description = desc
	}
	f.versions = append(f.versions, &version{cfg: c})
	f.latest.RevisionId = aws.String(l.nextRev())
	f.dirty = false
	out := c
	return &out
}

func codeSha(zip []byte, bucket, key, ver *string, image *string) string {
	switch {
	case zip != nil:
		// Lambda reports the base64 of the SHA-256 digest of the ZIP.
		sum := sha256.Sum256(zip)
		return base64.StdEncoding.EncodeToString(sum[:])
	case bucket != nil:
		return fmt.Sprintf("s3:%s/%s@%s", aws.ToString(bucket), aws.ToString(key), aws.ToString(ver))
	case image != nil:
		return "image:" + *image
	}
	return ""
}

// CreateFunction implements awsapi.LambdaWriter.
func (l *Lambda) CreateFunction(_ context.Context, in *lambda.CreateFunctionInput, _ ...func(*lambda.Options)) (*lambda.CreateFunctionOutput, error) {
	return mutate(l, "CreateFunction", func() (*lambda.CreateFunctionOutput, error) {
		if err := firstErr(checkCreateName(aws.ToString(in.FunctionName)), checkMemory(in.MemorySize), checkTimeout(in.Timeout), checkRuntime(in.Runtime), checkRole(in.Role)); err != nil {
			return nil, err
		}
		if in.Environment != nil {
			if err := checkEnvironment(in.Environment.Variables); err != nil {
				return nil, err
			}
		}
		name := aws.ToString(in.FunctionName)
		if _, ok := l.funcs[name]; ok {
			return nil, &types.ResourceConflictException{Message: aws.String("Function already exist: " + name)}
		}
		cfg := types.FunctionConfiguration{
			FunctionName:  aws.String(name),
			FunctionArn:   aws.String(FunctionARN(name)),
			Version:       aws.String(latestQualifier),
			Runtime:       in.Runtime,
			Handler:       in.Handler,
			Role:          in.Role,
			Description:   in.Description,
			MemorySize:    in.MemorySize,
			Timeout:       in.Timeout,
			Architectures: in.Architectures,
			PackageType:   in.PackageType,
			State:         types.StateActive,
			RevisionId:    aws.String(l.nextRev()),
			LastModified:  aws.String(l.now()),
		}
		if in.Code != nil {
			cfg.CodeSha256 = aws.String(codeSha(in.Code.ZipFile, in.Code.S3Bucket, in.Code.S3Key, in.Code.S3ObjectVersion, in.Code.ImageUri))
		}
		if in.Environment != nil {
			cfg.Environment = &types.EnvironmentResponse{Variables: in.Environment.Variables}
		}
		for _, a := range in.Layers {
			cfg.Layers = append(cfg.Layers, types.Layer{Arn: aws.String(a)})
		}
		cfg.VpcConfig = vpcResponse(in.VpcConfig)
		f := &function{
			latest:       cfg,
			dirty:        true,
			aliases:      map[string]*alias{},
			provisioned:  map[string]*provConfig{},
			eventInvoke:  map[string]lambda.PutFunctionEventInvokeConfigInput{},
			eventInvokeT: map[string]time.Time{},
			tags:         copyTags(in.Tags),
			policies:     map[string]*policy{},
		}
		l.funcs[name] = f
		out := copyFields(&lambda.CreateFunctionOutput{}, f.latest)
		if in.Publish {
			v := f.publish(l, nil)
			out = copyFields(&lambda.CreateFunctionOutput{}, *v)
		}
		return out, nil
	})
}

// vpcResponse is the VPC placement a function reports for the one it was given (nil: none).
func vpcResponse(in *types.VpcConfig) *types.VpcConfigResponse {
	if in == nil {
		return nil
	}
	return &types.VpcConfigResponse{
		SubnetIds: slices.Clone(in.SubnetIds), SecurityGroupIds: slices.Clone(in.SecurityGroupIds),
		Ipv6AllowedForDualStack: in.Ipv6AllowedForDualStack,
	}
}

func copyTags(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// copyFields copies every exported field of src into the field of dst with the
// same name and type. The SDK output structs of calls that return a function
// configuration or an alias share their fields but are distinct types.
func copyFields[D any, S any](dst *D, src S) *D {
	d := reflect.ValueOf(dst).Elem()
	s := reflect.ValueOf(src)
	for i := range s.NumField() {
		name := s.Type().Field(i).Name
		if f := d.FieldByName(name); f.IsValid() && f.CanSet() && f.Type() == s.Field(i).Type() {
			f.Set(s.Field(i))
		}
	}
	return dst
}

// DeleteFunction implements awsapi.LambdaWriter. With a version qualifier it
// deletes only that version, and refuses while an alias points to it.
func (l *Lambda) DeleteFunction(_ context.Context, in *lambda.DeleteFunctionInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionOutput, error) {
	return mutate(l, "DeleteFunction", func() (*lambda.DeleteFunctionOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q := aws.ToString(in.Qualifier)
		if q == "" {
			delete(l.funcs, baseName(aws.ToString(in.FunctionName)))
			return &lambda.DeleteFunctionOutput{}, nil
		}
		if _, isAlias := f.aliases[q]; q == latestQualifier || isAlias {
			return nil, &types.InvalidParameterValueException{Message: aws.String("Deleting " + q + " is not allowed: the qualifier must be a version number")}
		}
		for i, v := range f.versions {
			if aws.ToString(v.cfg.Version) != q {
				continue
			}
			for _, a := range f.aliases {
				if a.version == q || a.weights[q] > 0 {
					return nil, &types.ResourceConflictException{Message: aws.String("Version " + q + " is used by alias " + a.name)}
				}
			}
			f.versions = append(f.versions[:i], f.versions[i+1:]...)
			delete(f.provisioned, q)
			delete(f.eventInvoke, q)
			delete(f.eventInvokeT, q)
			delete(f.policies, q)
			return &lambda.DeleteFunctionOutput{}, nil
		}
		// AWS answers OK to the deletion of a version that does not exist (T0 run
		// 19bf12f0, delete_function delete_missing_version: fake=404 aws=ok).
		return &lambda.DeleteFunctionOutput{}, nil
	})
}

// UpdateFunctionCode implements awsapi.LambdaWriter.
func (l *Lambda) UpdateFunctionCode(_ context.Context, in *lambda.UpdateFunctionCodeInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionCodeOutput, error) {
	return mutate(l, "UpdateFunctionCode", func() (*lambda.UpdateFunctionCodeOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.busy(); err != nil {
			return nil, err
		}
		if err := checkRevision(aws.ToString(f.latest.RevisionId), in.RevisionId); err != nil {
			return nil, err
		}
		f.latest.CodeSha256 = aws.String(codeSha(in.ZipFile, in.S3Bucket, in.S3Key, in.S3ObjectVersion, in.ImageUri))
		f.touch(l)
		f.startUpdate(l)
		cfg := f.latest
		if in.Publish {
			cfg = *f.publish(l, nil)
		}
		out := copyFields(&lambda.UpdateFunctionCodeOutput{}, cfg)
		return out, nil
	})
}

// UpdateFunctionConfiguration implements awsapi.LambdaWriter. Only the fields
// that are set in the input change.
func (l *Lambda) UpdateFunctionConfiguration(_ context.Context, in *lambda.UpdateFunctionConfigurationInput, _ ...func(*lambda.Options)) (*lambda.UpdateFunctionConfigurationOutput, error) {
	return mutate(l, "UpdateFunctionConfiguration", func() (*lambda.UpdateFunctionConfigurationOutput, error) {
		if err := firstErr(checkMemory(in.MemorySize), checkTimeout(in.Timeout), checkRuntime(in.Runtime), checkRole(in.Role)); err != nil {
			return nil, err
		}
		if in.Environment != nil {
			if err := checkEnvironment(in.Environment.Variables); err != nil {
				return nil, err
			}
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.busy(); err != nil {
			return nil, err
		}
		if err := checkRevision(aws.ToString(f.latest.RevisionId), in.RevisionId); err != nil {
			return nil, err
		}
		c := &f.latest
		if in.Description != nil {
			c.Description = in.Description
		}
		if in.Handler != nil {
			c.Handler = in.Handler
		}
		if in.MemorySize != nil {
			c.MemorySize = in.MemorySize
		}
		if in.Timeout != nil {
			c.Timeout = in.Timeout
		}
		if in.Role != nil {
			c.Role = in.Role
		}
		if in.Runtime != "" {
			c.Runtime = in.Runtime
		}
		if in.KMSKeyArn != nil {
			c.KMSKeyArn = in.KMSKeyArn
		}
		if in.Environment != nil {
			c.Environment = &types.EnvironmentResponse{Variables: in.Environment.Variables}
		}
		if in.Layers != nil {
			c.Layers = nil
			for _, a := range in.Layers {
				c.Layers = append(c.Layers, types.Layer{Arn: aws.String(a)})
			}
		}
		if in.VpcConfig != nil {
			c.VpcConfig = vpcResponse(in.VpcConfig)
		}
		if in.SnapStart != nil {
			c.SnapStart = &types.SnapStartResponse{ApplyOn: in.SnapStart.ApplyOn}
		}
		if in.TracingConfig != nil {
			c.TracingConfig = &types.TracingConfigResponse{Mode: in.TracingConfig.Mode}
		}
		if in.EphemeralStorage != nil {
			c.EphemeralStorage = in.EphemeralStorage
		}
		f.touch(l)
		f.startUpdate(l)
		out := copyFields(&lambda.UpdateFunctionConfigurationOutput{}, f.latest)
		return out, nil
	})
}

// PublishVersion implements awsapi.LambdaWriter.
func (l *Lambda) PublishVersion(_ context.Context, in *lambda.PublishVersionInput, _ ...func(*lambda.Options)) (*lambda.PublishVersionOutput, error) {
	return mutate(l, "PublishVersion", func() (*lambda.PublishVersionOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		if err := f.busy(); err != nil {
			return nil, err
		}
		if err := checkRevision(aws.ToString(f.latest.RevisionId), in.RevisionId); err != nil {
			return nil, err
		}
		if in.CodeSha256 != nil && *in.CodeSha256 != aws.ToString(f.latest.CodeSha256) {
			return nil, &types.InvalidParameterValueException{Message: aws.String(
				"CodeSHA256 (" + *in.CodeSha256 + ") is different from current CodeSHA256 in $LATEST (" + aws.ToString(f.latest.CodeSha256) + "). Please try again with the CodeSHA256 in $LATEST.")}
		}
		out := copyFields(&lambda.PublishVersionOutput{}, *f.publish(l, in.Description))
		return out, nil
	})
}

// checkRouting validates the final state of an alias: every weighted version
// exists, none is the primary version, and an alias on $LATEST cannot route.
func (f *function) checkRouting(primary string, w map[string]float64) error {
	if len(w) > 0 && primary == latestQualifier {
		return &types.InvalidParameterValueException{Message: aws.String("Alias routing is not supported on an alias that points to $LATEST")}
	}
	for v := range w {
		if v == primary {
			return &types.InvalidParameterValueException{Message: aws.String("Alias routing configuration must not include the alias primary version " + v)}
		}
		if _, ok := f.version(v); !ok {
			return notFound("Function version not found: " + v)
		}
	}
	return nil
}

func aliasOutput(f *function, a *alias) lambda.GetAliasOutput {
	out := lambda.GetAliasOutput{
		AliasArn:        aws.String(aws.ToString(f.latest.FunctionArn) + ":" + a.name),
		Name:            aws.String(a.name),
		Description:     aws.String(a.description),
		FunctionVersion: aws.String(a.version),
		RevisionId:      aws.String(a.revisionID),
	}
	if a.transitOne > 0 {
		out.RoutingConfig = &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{a.transitOld: 1}}
	} else if a.transitZero > 0 {
		out.RoutingConfig = &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{a.transitOld: 0}}
	} else if len(a.weights) > 0 {
		w := make(map[string]float64, len(a.weights))
		for k, v := range a.weights {
			w[k] = v
		}
		out.RoutingConfig = &types.AliasRoutingConfiguration{AdditionalVersionWeights: w}
	}
	return out
}

// CreateAlias implements awsapi.LambdaWriter.
func (l *Lambda) CreateAlias(_ context.Context, in *lambda.CreateAliasInput, _ ...func(*lambda.Options)) (*lambda.CreateAliasOutput, error) {
	return mutate(l, "CreateAlias", func() (*lambda.CreateAliasOutput, error) {
		if in.RoutingConfig != nil {
			if err := checkWeights(in.RoutingConfig.AdditionalVersionWeights); err != nil {
				return nil, err
			}
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		name := aws.ToString(in.Name)
		if _, ok := f.aliases[name]; ok {
			return nil, &types.ResourceConflictException{Message: aws.String("Alias already exists: " + name)}
		}
		ver := aws.ToString(in.FunctionVersion)
		if ver != latestQualifier {
			if _, ok := f.version(ver); !ok {
				return nil, notFound("Function version not found: " + ver)
			}
		}
		a := &alias{name: name, description: aws.ToString(in.Description), version: ver, revisionID: l.nextRev()}
		if in.RoutingConfig != nil {
			a.weights = in.RoutingConfig.AdditionalVersionWeights
		}
		if err := f.checkRouting(ver, a.weights); err != nil {
			return nil, err
		}
		f.aliases[name] = a
		return copyFields(&lambda.CreateAliasOutput{}, aliasOutput(f, a)), nil
	})
}

// UpdateAlias implements awsapi.LambdaWriter. A non-nil, empty RoutingConfig
// clears the routing; a nil one leaves it alone.
func (l *Lambda) UpdateAlias(_ context.Context, in *lambda.UpdateAliasInput, _ ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return mutate(l, "UpdateAlias", func() (*lambda.UpdateAliasOutput, error) {
		if in.RoutingConfig != nil {
			if err := checkWeights(in.RoutingConfig.AdditionalVersionWeights); err != nil {
				return nil, err
			}
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		a, ok := f.aliases[aws.ToString(in.Name)]
		if !ok {
			return nil, notFound("Alias not found: " + aws.ToString(in.Name))
		}
		if err := checkRevision(a.revisionID, in.RevisionId); err != nil {
			return nil, err
		}
		if in.FunctionVersion != nil {
			if _, ok := f.version(*in.FunctionVersion); !ok && *in.FunctionVersion != latestQualifier {
				return nil, notFound("Function version not found: " + *in.FunctionVersion)
			}
		}
		newVersion, newWeights := a.version, a.weights
		if in.FunctionVersion != nil {
			newVersion = *in.FunctionVersion
		}
		if in.RoutingConfig != nil {
			newWeights = in.RoutingConfig.AdditionalVersionWeights
		}
		if err := f.checkRouting(newVersion, newWeights); err != nil {
			return nil, err
		}
		oldVersion := a.version
		a.version = newVersion
		a.weights = newWeights
		a.transitOne, a.transitZero, a.transitOld = 0, 0, ""
		if in.Description != nil {
			a.description = *in.Description
		}
		a.revisionID = l.nextRev()
		if p := f.provisioned[a.name]; p != nil && newVersion != oldVersion {
			a.transitOne, a.transitZero, a.transitOld = l.weightedOne, l.weightedZero, oldVersion
			f.reprovision(l, a, p, oldVersion)
		}
		return copyFields(&lambda.UpdateAliasOutput{}, aliasOutput(f, a)), nil
	})
}

// PutFunctionConcurrency implements awsapi.LambdaWriter.
func (l *Lambda) PutFunctionConcurrency(_ context.Context, in *lambda.PutFunctionConcurrencyInput, _ ...func(*lambda.Options)) (*lambda.PutFunctionConcurrencyOutput, error) {
	return mutate(l, "PutFunctionConcurrency", func() (*lambda.PutFunctionConcurrencyOutput, error) {
		if err := checkReserved(in.ReservedConcurrentExecutions); err != nil {
			return nil, err
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		f.reserved = in.ReservedConcurrentExecutions
		f.bumpRevision(l)
		return &lambda.PutFunctionConcurrencyOutput{ReservedConcurrentExecutions: in.ReservedConcurrentExecutions}, nil
	})
}

// DeleteFunctionConcurrency implements awsapi.LambdaWriter.
func (l *Lambda) DeleteFunctionConcurrency(_ context.Context, in *lambda.DeleteFunctionConcurrencyInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionConcurrencyOutput, error) {
	return mutate(l, "DeleteFunctionConcurrency", func() (*lambda.DeleteFunctionConcurrencyOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		f.reserved = nil
		f.bumpRevision(l)
		return &lambda.DeleteFunctionConcurrencyOutput{}, nil
	})
}

// provisionedTarget validates that the qualifier is a published version or an
// alias, the only targets Lambda accepts for provisioned concurrency.
func (f *function) provisionedTarget(q *string) (string, error) {
	qq := aws.ToString(q)
	if qq == "" || qq == latestQualifier {
		return "", &types.InvalidParameterValueException{Message: aws.String("Provisioned concurrency needs a published version or an alias qualifier")}
	}
	if _, err := f.resolve(qq); err != nil {
		return "", err
	}
	return qq, nil
}

// PutProvisionedConcurrencyConfig implements awsapi.LambdaWriter.
func (l *Lambda) PutProvisionedConcurrencyConfig(_ context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	return mutate(l, "PutProvisionedConcurrencyConfig", func() (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
		if err := checkProvisioned(in.ProvisionedConcurrentExecutions); err != nil {
			return nil, err
		}
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q, err := f.provisionedTarget(in.Qualifier)
		if err != nil {
			return nil, err
		}
		if old := f.provisioned[q]; old != nil && old.status == types.ProvisionedConcurrencyStatusEnumInProgress && l.rejectPutInPC != nil {
			// Measured (T0 parity run, scenario provisioned_concurrency_put_during_in_progress): the Put is rejected, changed
			// value or not, and nothing of the config changes; while the Puts are rejected only the alias's own RevisionId
			// moves (v2 and $LATEST do not). The cause of that move (the rejected call or the re-provisioning) is unknown;
			// the fake moves it once per rejected Put.
			if a, ok := f.aliases[q]; ok {
				a.revisionID = l.nextRev()
			}
			return nil, l.rejectPutInPC
		}
		p := &provConfig{requested: aws.ToInt32(in.ProvisionedConcurrentExecutions), status: types.ProvisionedConcurrencyStatusEnumReady}
		if l.provReadyAfter > 0 {
			p.status, p.pending = types.ProvisionedConcurrencyStatusEnumInProgress, l.provReadyAfter
		}
		f.provisioned[q] = p
		f.bumpRevision(l)
		f.bumpAliasTarget(l, q)
		out := p.view()
		return &lambda.PutProvisionedConcurrencyConfigOutput{
			RequestedProvisionedConcurrentExecutions: out.RequestedProvisionedConcurrentExecutions,
			AllocatedProvisionedConcurrentExecutions: out.AllocatedProvisionedConcurrentExecutions,
			AvailableProvisionedConcurrentExecutions: out.AvailableProvisionedConcurrentExecutions,
			Status:                                   out.Status,
			StatusReason:                             out.StatusReason,
			LastModified:                             aws.String(l.now()),
		}, nil
	})
}

// DeleteProvisionedConcurrencyConfig implements awsapi.LambdaWriter.
func (l *Lambda) DeleteProvisionedConcurrencyConfig(_ context.Context, in *lambda.DeleteProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	return mutate(l, "DeleteProvisionedConcurrencyConfig", func() (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q, err := f.provisionedTarget(in.Qualifier)
		if err != nil {
			return nil, err
		}
		// Deleting a config that is not there is OK on AWS (T0 run 19bf12f0,
		// provisioned_concurrency delete_again: fake=404 aws=ok).
		if f.provisioned[q] != nil {
			delete(f.provisioned, q)
			// Unconfirmed when the qualifier is a version, and when there was nothing to delete.
			if _, isAlias := f.aliases[q]; isAlias {
				f.bumpRevision(l)
				f.bumpAliasTarget(l, q)
			}
		}
		return &lambda.DeleteProvisionedConcurrencyConfigOutput{}, nil
	})
}

// PutFunctionEventInvokeConfig implements awsapi.LambdaWriter (asynchronous invocation).
func (l *Lambda) PutFunctionEventInvokeConfig(_ context.Context, in *lambda.PutFunctionEventInvokeConfigInput, _ ...func(*lambda.Options)) (*lambda.PutFunctionEventInvokeConfigOutput, error) {
	return mutate(l, "PutFunctionEventInvokeConfig", func() (*lambda.PutFunctionEventInvokeConfigOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q := qualifierOrLatest(in.Qualifier)
		if _, err := f.resolve(q); err != nil {
			return nil, err
		}
		f.eventInvoke[q] = *in
		now := l.clock()
		f.eventInvokeT[q] = now
		return &lambda.PutFunctionEventInvokeConfigOutput{
			FunctionArn:              f.latest.FunctionArn,
			DestinationConfig:        in.DestinationConfig,
			MaximumEventAgeInSeconds: in.MaximumEventAgeInSeconds,
			MaximumRetryAttempts:     in.MaximumRetryAttempts,
			LastModified:             &now,
		}, nil
	})
}

// DeleteFunctionEventInvokeConfig implements awsapi.LambdaWriter.
func (l *Lambda) DeleteFunctionEventInvokeConfig(_ context.Context, in *lambda.DeleteFunctionEventInvokeConfigInput, _ ...func(*lambda.Options)) (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
	return mutate(l, "DeleteFunctionEventInvokeConfig", func() (*lambda.DeleteFunctionEventInvokeConfigOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q := qualifierOrLatest(in.Qualifier)
		if _, ok := f.eventInvoke[q]; !ok {
			return nil, notFound("The function " + aws.ToString(f.latest.FunctionArn) + " doesn't have an EventInvokeConfig")
		}
		delete(f.eventInvoke, q)
		delete(f.eventInvokeT, q)
		return &lambda.DeleteFunctionEventInvokeConfigOutput{}, nil
	})
}

func qualifierOrLatest(q *string) string {
	if q == nil || *q == "" {
		return latestQualifier
	}
	return *q
}

// TagResource implements awsapi.LambdaWriter.
func (l *Lambda) TagResource(_ context.Context, in *lambda.TagResourceInput, _ ...func(*lambda.Options)) (*lambda.TagResourceOutput, error) {
	return mutate(l, "TagResource", func() (*lambda.TagResourceOutput, error) {
		f, err := l.fn(aws.ToString(in.Resource))
		if err != nil {
			return nil, err
		}
		for k, v := range in.Tags {
			f.tags[k] = v
		}
		f.bumpRevision(l)
		return &lambda.TagResourceOutput{}, nil
	})
}

// UntagResource implements awsapi.LambdaWriter.
func (l *Lambda) UntagResource(_ context.Context, in *lambda.UntagResourceInput, _ ...func(*lambda.Options)) (*lambda.UntagResourceOutput, error) {
	return mutate(l, "UntagResource", func() (*lambda.UntagResourceOutput, error) {
		f, err := l.fn(aws.ToString(in.Resource))
		if err != nil {
			return nil, err
		}
		for _, k := range in.TagKeys {
			delete(f.tags, k)
		}
		f.bumpRevision(l)
		return &lambda.UntagResourceOutput{}, nil
	})
}

// GetFunction implements awsapi.LambdaReader.
func (l *Lambda) GetFunction(_ context.Context, in *lambda.GetFunctionInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionOutput, error) {
	return read(l, "GetFunction", func() (*lambda.GetFunctionOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		c, err := f.resolve(aws.ToString(in.Qualifier))
		if err != nil {
			return nil, err
		}
		if q := aws.ToString(in.Qualifier); (q == "" || q == latestQualifier) && f.latest.LastUpdateStatus == types.LastUpdateStatusInProgress {
			// This read still sees the update in progress (c is already a copy);
			// the next one after the last pending read sees it settled.
			if f.settleLeft > 0 {
				f.settleLeft--
			} else {
				f.latest.LastUpdateStatus = types.LastUpdateStatusSuccessful
				c.LastUpdateStatus = types.LastUpdateStatusSuccessful
				f.settleMove(l)
				c.RevisionId = f.latest.RevisionId
			}
		}
		out := &lambda.GetFunctionOutput{Configuration: c}
		// MEASURED on AWS (T0, getfunction_carries_tags_and_concurrency): only a GetFunction WITHOUT
		// qualifier carries the tags and the Concurrency block; with Qualifier = a version or an alias
		// it returns neither. (Qualifier "$LATEST" was not measured; it is treated as no qualifier.)
		if q := aws.ToString(in.Qualifier); q == "" || q == latestQualifier {
			if !l.noListTags {
				out.Tags = copyTags(f.tags)
			}
			if f.reserved != nil {
				out.Concurrency = &types.Concurrency{ReservedConcurrentExecutions: f.reserved}
			}
		}
		return out, nil
	})
}

// GetAlias implements awsapi.LambdaReader.
func (l *Lambda) GetAlias(_ context.Context, in *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return read(l, "GetAlias", func() (*lambda.GetAliasOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		a, ok := f.aliases[aws.ToString(in.Name)]
		if !ok {
			return nil, notFound("Cannot find alias arn: " + aws.ToString(in.Name))
		}
		out := aliasOutput(f, a)
		if a.transitOne > 0 {
			a.transitOne--
		} else if a.transitZero > 0 {
			a.transitZero--
		}
		return &out, nil
	})
}

// ListVersionsByFunction implements awsapi.LambdaReader. $LATEST comes first,
// then the published versions in ascending order. Like AWS it returns at most
// MaxItems versions (default 50) and a NextMarker while there are more; pass it as
// Marker to get the next page. The marker is opaque to callers (here the number of
// the first version of the next page). MaxItems outside 1..10000 and a malformed
// Marker are rejected as the API documents; neither is confirmed by the T0 log.
func (l *Lambda) ListVersionsByFunction(_ context.Context, in *lambda.ListVersionsByFunctionInput, _ ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error) {
	return read(l, "ListVersionsByFunction", func() (*lambda.ListVersionsByFunctionOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		limit := int32(defaultListPage)
		if in.MaxItems != nil {
			limit = *in.MaxItems
			if limit < 1 || limit > 10000 {
				return nil, validationError("1 validation error detected: Value '" + strconv.Itoa(int(limit)) + "' at 'maxItems' failed to satisfy constraint: Member must have value between 1 and 10000")
			}
		}
		all := make([]types.FunctionConfiguration, 0, len(f.versions)+1)
		all = append(all, f.latest)
		for _, v := range f.versions {
			all = append(all, v.cfg)
		}
		start := 0
		if m := aws.ToString(in.Marker); m != "" {
			from, ok := strings.CutPrefix(m, listMarkerPrefix)
			n, err := strconv.Atoi(from)
			if !ok || err != nil {
				return nil, &types.InvalidParameterValueException{Message: aws.String("Invalid marker: " + m)}
			}
			// The first version at or after the marker (versions may have been deleted since).
			start = len(all)
			for i := 1; i < len(all); i++ {
				if v, _ := strconv.Atoi(aws.ToString(all[i].Version)); v >= n {
					start = i
					break
				}
			}
		}
		end := min(start+int(limit), len(all))
		out := &lambda.ListVersionsByFunctionOutput{Versions: all[start:end]}
		if end < len(all) {
			out.NextMarker = aws.String(listMarkerPrefix + aws.ToString(all[end].Version))
		}
		return out, nil
	})
}

// GetFunctionConcurrency implements awsapi.LambdaReader. With no reserved
// concurrency the output carries a nil value, as the real API does.
func (l *Lambda) GetFunctionConcurrency(_ context.Context, in *lambda.GetFunctionConcurrencyInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionConcurrencyOutput, error) {
	return read(l, "GetFunctionConcurrency", func() (*lambda.GetFunctionConcurrencyOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		return &lambda.GetFunctionConcurrencyOutput{ReservedConcurrentExecutions: f.reserved}, nil
	})
}

// GetProvisionedConcurrencyConfig implements awsapi.LambdaReader.
func (l *Lambda) GetProvisionedConcurrencyConfig(_ context.Context, in *lambda.GetProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	return read(l, "GetProvisionedConcurrencyConfig", func() (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q, err := f.provisionedTarget(in.Qualifier)
		if err != nil {
			return nil, err
		}
		p, ok := f.provisioned[q]
		if !ok {
			return nil, &types.ProvisionedConcurrencyConfigNotFoundException{Message: aws.String("No provisioned concurrency config for " + q)}
		}
		out := p.view()
		if p.status == types.ProvisionedConcurrencyStatusEnumInProgress {
			if p.pending > 0 {
				p.pending--
			} else if p.pending == 0 {
				p.status = types.ProvisionedConcurrencyStatusEnumReady
				if a, ok := f.aliases[q]; ok && p.moveFrom != "" {
					f.finishMove(l, a, p)
				}
				p.moveFrom = ""
				out = p.view()
			}
		}
		return out, nil
	})
}

// GetFunctionEventInvokeConfig implements awsapi.LambdaReader.
func (l *Lambda) GetFunctionEventInvokeConfig(_ context.Context, in *lambda.GetFunctionEventInvokeConfigInput, _ ...func(*lambda.Options)) (*lambda.GetFunctionEventInvokeConfigOutput, error) {
	return read(l, "GetFunctionEventInvokeConfig", func() (*lambda.GetFunctionEventInvokeConfigOutput, error) {
		f, err := l.fn(aws.ToString(in.FunctionName))
		if err != nil {
			return nil, err
		}
		q := qualifierOrLatest(in.Qualifier)
		c, ok := f.eventInvoke[q]
		if !ok {
			return nil, notFound("The function " + aws.ToString(f.latest.FunctionArn) + " doesn't have an EventInvokeConfig")
		}
		t := f.eventInvokeT[q]
		return &lambda.GetFunctionEventInvokeConfigOutput{
			FunctionArn:              f.latest.FunctionArn,
			DestinationConfig:        c.DestinationConfig,
			MaximumEventAgeInSeconds: c.MaximumEventAgeInSeconds,
			MaximumRetryAttempts:     c.MaximumRetryAttempts,
			LastModified:             &t,
		}, nil
	})
}

// ListTags implements awsapi.LambdaReader.
func (l *Lambda) ListTags(_ context.Context, in *lambda.ListTagsInput, _ ...func(*lambda.Options)) (*lambda.ListTagsOutput, error) {
	return read(l, "ListTags", func() (*lambda.ListTagsOutput, error) {
		if l.noListTags {
			return nil, &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform: lambda:ListTags"}
		}
		f, err := l.fn(aws.ToString(in.Resource))
		if err != nil {
			return nil, err
		}
		return &lambda.ListTagsOutput{Tags: copyTags(f.tags)}, nil
	})
}

// view is what Get returns for the config in its current status: nothing is
// allocated or available until it is READY.
func (p *provConfig) view() *lambda.GetProvisionedConcurrencyConfigOutput {
	out := &lambda.GetProvisionedConcurrencyConfigOutput{
		RequestedProvisionedConcurrentExecutions: aws.Int32(p.requested),
		AllocatedProvisionedConcurrentExecutions: aws.Int32(0),
		AvailableProvisionedConcurrentExecutions: aws.Int32(0),
		Status:                                   p.status,
	}
	if p.status == types.ProvisionedConcurrencyStatusEnumReady {
		out.AllocatedProvisionedConcurrentExecutions = aws.Int32(p.requested)
		out.AvailableProvisionedConcurrentExecutions = aws.Int32(p.requested)
	}
	if p.reason != "" {
		out.StatusReason = aws.String(p.reason)
	}
	return out
}

// SetProvisionedReadyAfter makes provisioned concurrency configs created from
// now on report IN_PROGRESS for the next n reads (GetProvisionedConcurrencyConfig)
// and READY afterwards. The default, 0, is READY immediately.
func (l *Lambda) SetProvisionedReadyAfter(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.provReadyAfter = n
}

// SetWeightedAfterMove makes an alias move that re-provisions provisioned concurrency show, in its
// next reads, the routing AWS showed in the measured move (E27, dev, 2026-12-30): the old version
// with weight 1.0 for the first one reads, then with weight 0.0 for the next zero reads, then the single new version.
// The read counts are the fake's; the measured move lasted about 85 s and then 94 to 99 s. The
// default, 0 and 0, shows no weights.
func (l *Lambda) SetWeightedAfterMove(one, zero int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.weightedOne, l.weightedZero = one, zero
}

// putInProgressMessage is the message of the fake's rejection. The measurement
// recorded the code and the HTTP status, not the message text, so this text is the
// fake's own wording.
const putInProgressMessage = "The provisioned concurrency of the alias is being updated and cannot be changed until it is READY"

// putInProgressError is what AWS answers to a PutProvisionedConcurrencyConfig on
// an alias whose config is IN_PROGRESS: HTTP 400 InvalidParameterValueException
// (measured in a real T0 parity run, with a changed and with the same value).
func putInProgressError() error {
	return &types.InvalidParameterValueException{Message: aws.String(putInProgressMessage)}
}

// SetNoListTagsPermission makes the fake behave like a role without lambda:ListTags: ListTags
// fails with AccessDeniedException and GetFunction omits the tags WITHOUT an error.
func (l *Lambda) SetNoListTagsPermission(on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.noListTags = on
}

// SetRejectPutDuringProvisioning sets how PutProvisionedConcurrencyConfig behaves
// while the existing config of the qualifier is IN_PROGRESS (for example right
// after an alias move). The DEFAULT is the measured AWS behavior: the Put fails
// with 400 InvalidParameterValueException, changed or same value, and changes
// nothing of the config (the alias RevisionId moves, see Put). code selects
// the error: "InvalidParameterValueException" (the default, the measured one) or
// "ResourceConflictException" (an alternative for tests); "" turns the rejection
// off so the Put is ACCEPTED (the pre-measurement behavior, for tests that need it).
// It panics on another code. DeleteProvisionedConcurrencyConfig is NOT
// affected: what AWS answers to a Delete during IN_PROGRESS was not measured, and
// the fake accepts it.
func (l *Lambda) SetRejectPutDuringProvisioning(code string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch code {
	case "":
		l.rejectPutInPC = nil
	case "ResourceConflictException":
		l.rejectPutInPC = &types.ResourceConflictException{Message: aws.String(putInProgressMessage)}
	case "InvalidParameterValueException":
		l.rejectPutInPC = putInProgressError()
	default:
		panic("fakes: SetRejectPutDuringProvisioning: unsupported code " + code)
	}
}

// SetAcceptPutDuringProvisioning makes a Put during IN_PROGRESS succeed again, the
// way the fake behaved before the measurement. It is SetRejectPutDuringProvisioning("").
func (l *Lambda) SetAcceptPutDuringProvisioning() { l.SetRejectPutDuringProvisioning("") }

// SetProvisionedStatus forces the status (and reason) of an existing config,
// for example FAILED with a StatusReason. The status stays until the next Put.
// Not counted as a call.
func (l *Lambda) SetProvisionedStatus(fnName, qualifier string, status types.ProvisionedConcurrencyStatusEnum, reason string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.fn(fnName)
	if err != nil {
		return err
	}
	p, ok := f.provisioned[qualifier]
	if !ok {
		return &types.ProvisionedConcurrencyConfigNotFoundException{Message: aws.String("No provisioned concurrency config for " + qualifier)}
	}
	p.status, p.reason, p.pending = status, reason, -1 // -1: sticky, reads do not advance it
	return nil
}

// ProvisionedConfigCount returns how many provisioned concurrency configs a
// function has (test introspection).
func (l *Lambda) ProvisionedConfigCount(fnName string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.fn(fnName)
	if err != nil {
		return 0
	}
	return len(f.provisioned)
}

// SetUpdateSettleReads sets how many reads of $LATEST (GetFunction without
// qualifier or with $LATEST) a function stays InProgress for after an update, for
// the updates made from now on. The default is 1; 0 makes updates instantaneous
// (they report Successful at once and nothing conflicts), which is what a test that
// does not exercise the wait wants.
func (l *Lambda) SetUpdateSettleReads(n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settleReads = n
}

// SettleUpdate finishes an update in progress at once (test helper, not a call).
func (l *Lambda) SettleUpdate(fnName string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	f, err := l.fn(fnName)
	if err != nil {
		return err
	}
	if f.latest.LastUpdateStatus == types.LastUpdateStatusInProgress {
		f.latest.LastUpdateStatus = types.LastUpdateStatusSuccessful
		f.settleMove(l)
	}
	f.settleLeft = 0
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// SetRevisionMovesOnSettle switches the RevisionId move of an update off (false)
// or back on. It is ON by default because AWS does it (T0 parity run:
// settled.revisionEqualsResponse = no for update_code and update_config): the
// RevisionId that UpdateFunctionCode or UpdateFunctionConfiguration returns (R1)
// is replaced by another one (R2) when the update settles, so a caller that keeps
// R1 holds a stale RevisionId. With settle reads of 0 the move happens between
// the response and the first later call on the function. Turn it off only for
// tests of the old behavior; it applies to the updates made from now on.
func (l *Lambda) SetRevisionMovesOnSettle(on bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revOnSettle = on
}
