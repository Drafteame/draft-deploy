//go:build parity

package parity

import (
	"archive/zip"
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

// Expectation is what real Lambda is documented or believed to do for a fact.
type Expectation struct {
	Val string
	// Unsure marks a belief that has not been verified against AWS. The fake
	// disagreeing with an unsure expectation is reported, not a failure.
	Unsure bool
}

func ex(v string) Expectation     { return Expectation{Val: v} }
func unsure(v string) Expectation { return Expectation{Val: v, Unsure: true} }

// Known is a declared divergence of the fake.
type Known struct {
	FakeVal string
	Reason  string
}

// Scenario is one table row: the same calls run on both targets.
type Scenario struct {
	Name string
	// Assumption names the unverified assumption of other tasks (X3, X5, X7,
	// X8) this scenario supports; it is a column of the report.
	Assumption string
	// Doc says what is exercised and, when relevant, which unverified
	// assumption of the other tasks (STATUS.md) it settles.
	Doc string
	// FakeOnly, when set, is why the AWS half is never run (it cannot be provoked
	// safely); the fake is still compared with the expectation.
	FakeOnly string
	Run      func(c *Ctx)
	// Expect lists the facts whose value is documented. Facts not listed are
	// only compared fake against AWS.
	Expect map[string]Expectation
	// KnownFake lists, by exact key, where the fake is known or suspected to
	// differ from AWS: the value the FAKE gives and why. The suite fails if the
	// fake gives another value, and also if the divergence disappears.
	KnownFake map[string]Known
	// NotModeled says the scenario uses calls the fake does not implement: a
	// fact the fake did not record (or recorded as NOT_MODELED) is a known gap.
	// The suite fails when the fake stops returning NOT_MODELED.
	NotModeled bool
}

// Ctx is what a scenario receives.
type Ctx struct {
	T   *testing.T
	Ctx context.Context
	Tgt Target
	Cl  Client
	Obs *Obs
}

// Rec records a fact; Err records an error as code and status.
func (c *Ctx) Rec(key, val string)        { c.Obs.Rec(key, val) }
func (c *Ctx) Err(step string, err error) { c.Obs.RecErr(step, err) }

// must fails the half (not the whole suite) when a setup call fails.
func (c *Ctx) must(err error, what string) {
	c.T.Helper()
	if err != nil {
		c.T.Fatalf("%s: %v", what, err)
	}
}

// Code returns a small valid zip with a Python handler; v makes the code differ.
func Code(v string) []byte {
	var b bytes.Buffer
	w := zip.NewWriter(&b)
	f, _ := w.Create("index.py")
	_, _ = f.Write([]byte("def handler(event, context):\n    return \"" + v + "\"\n"))
	_ = w.Close()
	return b.Bytes()
}

const runtime = types.RuntimePython312

// Create creates a function with the default settings and no wait; it returns
// the raw output and error so scenarios can observe the response.
func (c *Ctx) Create(name string, mut func(*lambda.CreateFunctionInput)) (*lambda.CreateFunctionOutput, error) {
	in := &lambda.CreateFunctionInput{
		FunctionName: aws.String(name),
		Role:         aws.String(c.Tgt.RoleARN()),
		Runtime:      runtime,
		Handler:      aws.String("index.handler"),
		Code:         &types.FunctionCode{ZipFile: Code("a")},
		Tags:         map[string]string{TagKey: c.Tgt.RunID()},
	}
	if mut != nil {
		mut(in)
	}
	return c.Cl.CreateFunction(c.Ctx, in)
}

// Setup creates a function and waits until it is Active and idle.
func (c *Ctx) Setup(suffix string) string {
	name := c.Tgt.NewName(c.T, suffix)
	_, err := c.Create(name, nil)
	c.must(err, "setup CreateFunction")
	c.Settle(name)
	return name
}

// Settle polls $LATEST until State is Active and no update is in progress.
func (c *Ctx) Settle(name string) *types.FunctionConfiguration {
	c.T.Helper()
	deadline := time.Now().Add(5 * time.Minute)
	for {
		out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
		c.must(err, "settle GetFunction")
		cfg := out.Configuration
		if cfg.State == types.StateFailed || cfg.State == types.StateInactive {
			c.T.Fatalf("settle %s: state %s (%s)", name, cfg.State, aws.ToString(cfg.StateReason))
		}
		if cfg.State != types.StatePending && cfg.LastUpdateStatus != types.LastUpdateStatusInProgress {
			return cfg
		}
		if time.Now().After(deadline) || c.Ctx.Err() != nil {
			c.T.Fatalf("settle %s: still %s/%s after 5m", name, cfg.State, cfg.LastUpdateStatus)
		}
		time.Sleep(2 * time.Second)
	}
}

// Latest reads $LATEST (no qualifier).
func (c *Ctx) Latest(name string) *types.FunctionConfiguration {
	c.T.Helper()
	out, err := c.Cl.GetFunction(c.Ctx, &lambda.GetFunctionInput{FunctionName: aws.String(name)})
	c.must(err, "GetFunction")
	return out.Configuration
}

// Rev returns the RevisionId of $LATEST.
func (c *Ctx) Rev(name string) string { return aws.ToString(c.Latest(name).RevisionId) }

// Update applies a configuration change and waits.
func (c *Ctx) Update(name string, mut func(*lambda.UpdateFunctionConfigurationInput)) {
	c.T.Helper()
	in := &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name)}
	mut(in)
	_, err := c.Cl.UpdateFunctionConfiguration(c.Ctx, in)
	c.must(err, "setup UpdateFunctionConfiguration")
	c.Settle(name)
}

// PublishNew changes the description (so there is something to publish),
// waits, publishes and returns the version number.
func (c *Ctx) PublishNew(name, desc string) string {
	c.T.Helper()
	c.Update(name, func(in *lambda.UpdateFunctionConfigurationInput) { in.Description = aws.String(desc) })
	out, err := c.Cl.PublishVersion(c.Ctx, &lambda.PublishVersionInput{FunctionName: aws.String(name)})
	c.must(err, "setup PublishVersion")
	return aws.ToString(out.Version)
}

// RejectNext injects an error on the fake; it is a no-op on AWS (scenarios that
// use it are FakeOnly).
func (c *Ctx) fake() *fakes.Lambda { return c.Tgt.Fake() }

func fnName(n string) *string { return aws.String(n) }
