//go:build parity

package parity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go/middleware"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

const (
	// Prefix is the name prefix of every function the suite creates. The suite
	// never creates, changes or deletes a function without it.
	Prefix = "draft-deploy-parity-"
	// TagKey marks the functions of one run; its value is the run id.
	TagKey = "draft-deploy-parity"

	envEnable  = "DRAFT_DEPLOY_PARITY_AWS"
	envRole    = "DRAFT_DEPLOY_PARITY_ROLE_ARN"
	envAccount = "DRAFT_DEPLOY_PARITY_ACCOUNT_ID"
	envSweep   = "DRAFT_DEPLOY_PARITY_SWEEP"
)

// Client is the Lambda surface a scenario may use: the recoverable-mode
// surface plus the resource policy calls the B1 fake does not model.
type Client interface {
	awsapi.Lambda
	AddPermission(ctx context.Context, in *lambda.AddPermissionInput, opts ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error)
	RemovePermission(ctx context.Context, in *lambda.RemovePermissionInput, opts ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error)
	GetPolicy(ctx context.Context, in *lambda.GetPolicyInput, opts ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error)
}

// Target is where a scenario runs: the B1 fake or a disposable real Lambda.
type Target interface {
	Name() string
	Client() Client
	// NewName returns a function name that is safe to create on this target and
	// registers it for cleanup when the test ends.
	NewName(t *testing.T, suffix string) string
	RoleARN() string
	// Fake is the concrete fake, or nil on AWS. Scenarios use it only to inject
	// faults that cannot be provoked safely on AWS (429).
	Fake() *fakes.Lambda
	// RunID is the value of the parity tag.
	RunID() string
}

func newRunID() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// ---- fake target ------------------------------------------------------------

type fakeClient struct{ *fakes.Lambda }

func (fakeClient) AddPermission(context.Context, *lambda.AddPermissionInput, ...func(*lambda.Options)) (*lambda.AddPermissionOutput, error) {
	return nil, errNotModeled
}

func (fakeClient) RemovePermission(context.Context, *lambda.RemovePermissionInput, ...func(*lambda.Options)) (*lambda.RemovePermissionOutput, error) {
	return nil, errNotModeled
}

func (fakeClient) GetPolicy(context.Context, *lambda.GetPolicyInput, ...func(*lambda.Options)) (*lambda.GetPolicyOutput, error) {
	return nil, errNotModeled
}

type fakeTarget struct {
	l     *fakes.Lambda
	runID string
}

func newFakeTarget() *fakeTarget {
	return &fakeTarget{l: fakes.NewLambda(nil), runID: newRunID()}
}

func (f *fakeTarget) Name() string    { return "fake" }
func (f *fakeTarget) Client() Client  { return fakeClient{f.l} }
func (f *fakeTarget) RoleARN() string { return "arn:aws:iam::123456789012:role/parity" }
func (f *fakeTarget) Fake() *fakes.Lambda {
	return f.l
}
func (f *fakeTarget) RunID() string { return f.runID }
func (f *fakeTarget) NewName(_ *testing.T, suffix string) string {
	return Prefix + f.runID + "-" + suffix
}

// ---- AWS target -------------------------------------------------------------

// awsEnv is the explicit configuration the AWS half needs.
type awsEnv struct{ Profile, Region, Role, Account string }

// loadAWSEnv validates the opt-in. It fails with a message that lists every
// missing or invalid variable. getenv is injectable for tests.
func loadAWSEnv(getenv func(string) string) (*awsEnv, error) {
	var problems []string
	if v := getenv(envEnable); v != "1" {
		problems = append(problems, fmt.Sprintf("%s must be exactly 1 (got %q)", envEnable, v))
	}
	e := &awsEnv{
		Profile: getenv("AWS_PROFILE"),
		Region:  firstNonEmpty(getenv("AWS_REGION"), getenv("AWS_DEFAULT_REGION")),
		Role:    getenv(envRole),
		Account: getenv(envAccount),
	}
	if e.Profile == "" {
		problems = append(problems, "AWS_PROFILE is required (the dev profile you chose; no default profile, no static keys)")
	}
	if strings.Contains(strings.ToLower(e.Profile), "prod") {
		problems = append(problems, fmt.Sprintf("AWS_PROFILE %q looks like production; the suite only runs in a disposable dev account", e.Profile))
	}
	if getenv("AWS_ACCESS_KEY_ID") != "" || getenv("AWS_SESSION_TOKEN") != "" {
		problems = append(problems, "AWS_ACCESS_KEY_ID/AWS_SESSION_TOKEN are set; unset them and use AWS_PROFILE so the account is the one you chose")
	}
	if e.Region == "" {
		problems = append(problems, "AWS_REGION is required")
	}
	if e.Role == "" {
		problems = append(problems, envRole+" is required (execution role ARN for the disposable functions)")
	}
	if e.Account == "" {
		problems = append(problems, envAccount+" is required (12-digit id of the dev account; checked against STS before anything is created)")
	}
	if e.Account != "" && e.Role != "" && !strings.Contains(e.Role, ":"+e.Account+":") {
		problems = append(problems, envRole+" does not belong to "+envAccount)
	}
	if len(problems) > 0 {
		return nil, errors.New("AWS half of the parity suite is misconfigured:\n  - " + strings.Join(problems, "\n  - "))
	}
	return e, nil
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}

// allowedOps is the closed list of Lambda operations the suite may send.
var allowedOps = map[string]bool{
	"CreateFunction": true, "DeleteFunction": true, "UpdateFunctionCode": true,
	"UpdateFunctionConfiguration": true, "PublishVersion": true, "CreateAlias": true,
	"UpdateAlias": true, "PutFunctionConcurrency": true, "DeleteFunctionConcurrency": true,
	"PutProvisionedConcurrencyConfig": true, "DeleteProvisionedConcurrencyConfig": true,
	"PutFunctionEventInvokeConfig": true, "DeleteFunctionEventInvokeConfig": true,
	"TagResource": true, "UntagResource": true, "GetFunction": true, "GetAlias": true,
	"ListVersionsByFunction": true, "GetFunctionConcurrency": true,
	"GetProvisionedConcurrencyConfig": true, "GetFunctionEventInvokeConfig": true,
	"ListTags": true, "AddPermission": true, "RemovePermission": true, "GetPolicy": true,
	"ListFunctions": true,
}

// guard refuses, before any request leaves the process, every call that is not
// on a function created by this run (or, in sweep mode, any function carrying
// the parity prefix).
type guard struct {
	mu    sync.Mutex
	owned map[string]bool
	sweep bool
}

func newGuard(sweep bool) *guard { return &guard{owned: map[string]bool{}, sweep: sweep} }

func (g *guard) register(name string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.owned[name] = true
}

func baseFunctionName(name string) string {
	if strings.HasPrefix(name, "arn:") {
		if parts := strings.Split(name, ":"); len(parts) >= 7 {
			return parts[6]
		}
	}
	return name
}

func (g *guard) check(op string, params any) error {
	if !allowedOps[op] {
		return fmt.Errorf("parity guard: operation %s is not allowed", op)
	}
	if op == "ListFunctions" {
		if g.sweep {
			return nil
		}
		return errors.New("parity guard: ListFunctions only allowed in sweep mode")
	}
	v := reflect.ValueOf(params)
	for v.IsValid() && (v.Kind() == reflect.Ptr || v.Kind() == reflect.Interface) {
		v = v.Elem()
	}
	var name string
	if v.IsValid() && v.Kind() == reflect.Struct {
		for _, f := range []string{"FunctionName", "Resource"} {
			fv := v.FieldByName(f)
			if fv.IsValid() && fv.Kind() == reflect.Ptr && !fv.IsNil() {
				name = fv.Elem().String()
			}
		}
	}
	if name == "" {
		return fmt.Errorf("parity guard: %s without FunctionName/Resource refused", op)
	}
	base := baseFunctionName(name)
	if !strings.HasPrefix(base, Prefix) {
		return fmt.Errorf("parity guard: %s on %q refused: name does not start with %s", op, base, Prefix)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.sweep && !g.owned[base] {
		return fmt.Errorf("parity guard: %s on %q refused: not created by this run", op, base)
	}
	return nil
}

func (g *guard) apiOption(stack *middleware.Stack) error {
	return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("parityGuard",
		func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
			if err := g.check(middleware.GetOperationName(ctx), in.Parameters); err != nil {
				return middleware.InitializeOutput{}, middleware.Metadata{}, err
			}
			return next.HandleInitialize(ctx, in)
		}), middleware.Before)
}

type awsTarget struct {
	cl    *lambda.Client
	g     *guard
	env   *awsEnv
	runID string
}

// newAWSTarget builds the real client and verifies the account with STS before
// returning. It is the only place that loads credentials.
func newAWSTarget(ctx context.Context, env *awsEnv, sweep bool) (*awsTarget, error) {
	cfg, err := config.LoadDefaultConfig(ctx,
		config.WithSharedConfigProfile(env.Profile),
		config.WithRegion(env.Region),
		config.WithRetryMaxAttempts(1), // errors must surface as the product code sees them
	)
	if err != nil {
		return nil, fmt.Errorf("load AWS config for profile %q: %w", env.Profile, err)
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, fmt.Errorf("sts:GetCallerIdentity with profile %q: %w", env.Profile, err)
	}
	if aws.ToString(id.Account) != env.Account {
		return nil, fmt.Errorf("profile %q is account %s but %s=%s: refusing to run", env.Profile, aws.ToString(id.Account), envAccount, env.Account)
	}
	g := newGuard(sweep)
	return &awsTarget{
		cl:    lambda.NewFromConfig(cfg, func(o *lambda.Options) { o.APIOptions = append(o.APIOptions, g.apiOption) }),
		g:     g,
		env:   env,
		runID: newRunID(),
	}, nil
}

func (a *awsTarget) Name() string        { return "aws" }
func (a *awsTarget) Client() Client      { return a.cl }
func (a *awsTarget) RoleARN() string     { return a.env.Role }
func (a *awsTarget) Fake() *fakes.Lambda { return nil }
func (a *awsTarget) RunID() string       { return a.runID }

// NewName returns Prefix<runID>-<suffix>, registers it with the guard and
// schedules its deletion.
func (a *awsTarget) NewName(t *testing.T, suffix string) string {
	name := Prefix + a.runID + "-" + suffix
	a.g.register(name)
	t.Cleanup(func() { a.deleteOwned(t, name) })
	return name
}

// deleteOwned deletes name if, and only if, it carries the parity prefix and
// this run's tag (or the sweep tag check passes). A missing function is fine.
func (a *awsTarget) deleteOwned(t *testing.T, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	if !strings.HasPrefix(name, Prefix) {
		t.Errorf("parity cleanup: refusing to delete %q: missing prefix %s", name, Prefix)
		return
	}
	out, err := a.cl.GetFunction(ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	if code, _ := errInfo(err); code == "ResourceNotFoundException" {
		return
	} else if err != nil {
		t.Errorf("parity cleanup: cannot read %s, delete it by hand (see runbook): %v", name, err)
		return
	}
	if out.Tags[TagKey] == "" {
		t.Errorf("parity cleanup: refusing to delete %s: it has no %s tag", name, TagKey)
		return
	}
	if _, err := a.cl.DeleteFunction(ctx, &lambda.DeleteFunctionInput{FunctionName: aws.String(name)}); err != nil {
		if code, _ := errInfo(err); code != "ResourceNotFoundException" {
			t.Errorf("parity cleanup: delete %s failed, delete it by hand (see runbook): %v", name, err)
		}
	}
}

// sweep deletes every function with the parity prefix AND the parity tag left
// behind by earlier runs. It only runs with DRAFT_DEPLOY_PARITY_SWEEP=1.
func (a *awsTarget) sweep(t *testing.T) {
	ctx := context.Background()
	p := lambda.NewListFunctionsPaginator(a.cl, &lambda.ListFunctionsInput{})
	n := 0
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			t.Fatalf("list functions: %v", err)
		}
		for _, f := range page.Functions {
			name := aws.ToString(f.FunctionName)
			if !strings.HasPrefix(name, Prefix) {
				continue
			}
			t.Logf("sweeping %s", name)
			a.deleteOwned(t, name)
			n++
		}
	}
	t.Logf("sweep finished: %d function(s) with prefix %s processed", n, Prefix)
}
