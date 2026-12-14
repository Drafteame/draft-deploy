package readcache_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/readcache"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fakes"
)

func newFn(t *testing.T) (*fakes.Lambda, string) {
	t.Helper()
	l := fakes.NewLambda(nil)
	l.SetUpdateSettleReads(0)
	name := "fn"
	if _, err := l.CreateFunction(t.Context(), &lambda.CreateFunctionInput{
		FunctionName: aws.String(name), Runtime: types.RuntimeProvidedal2023, Handler: aws.String("bootstrap"),
		Role: aws.String("arn:aws:iam::123:role/r"), Code: &types.FunctionCode{ZipFile: []byte("x")},
	}); err != nil {
		t.Fatal(err)
	}
	return l, name
}

func list(t *testing.T, c lambdaAPI, name string) int {
	t.Helper()
	out, err := c.ListVersionsByFunction(t.Context(), &lambda.ListVersionsByFunctionInput{FunctionName: aws.String(name)})
	if err != nil {
		t.Fatal(err)
	}
	return len(out.Versions)
}

type lambdaAPI interface {
	ListVersionsByFunction(ctx context.Context, in *lambda.ListVersionsByFunctionInput, o ...func(*lambda.Options)) (*lambda.ListVersionsByFunctionOutput, error)
}

// Every reader of the deploy shares the list; a publish ends it, and so does a delete.
func TestVersionListIsSharedAndEndsWithAPublishOrADelete(t *testing.T) {
	l, name := newFn(t)
	rc := readcache.New()
	w := rc.Lambda(l)
	r := rc.ReadLambda(l)
	if list(t, r, name) != 1 || list(t, w, name) != 1 || list(t, r, name) != 1 {
		t.Fatal("only $LATEST expected")
	}
	if got := l.CallCount("ListVersionsByFunction"); got != 1 {
		t.Fatalf("%d calls for three readers, want 1", got)
	}
	if _, err := w.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
	if n := list(t, r, name); n != 2 {
		t.Fatalf("after the publish the list has %d entries, want 2 (a stale list)", n)
	}
	if _, err := w.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(name), Qualifier: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	if n := list(t, r, name); n != 1 {
		t.Fatalf("after the delete the list has %d entries, want 1 (a stale list)", n)
	}
}

// A write whose answer was lost may have applied: it drops the entry as well.
func TestAFailedWriteStillDropsTheEntry(t *testing.T) {
	l, name := newFn(t)
	rc := readcache.New()
	w := rc.Lambda(l)
	list(t, w, name)
	l.LoseResponse("PublishVersion", 1)
	if _, err := w.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)}); err == nil {
		t.Fatal("expected the lost response")
	}
	if n := list(t, w, name); n != 2 {
		t.Fatalf("the list has %d entries, want 2: the publish had applied", n)
	}
}

// Only the absence of provisioned concurrency is cached, and a Put ends it.
func TestProvisionedConcurrencyIsCachedOnlyWhenAbsent(t *testing.T) {
	l, name := newFn(t)
	l.SetProvisionedReadyAfter(0)
	rc := readcache.New()
	w := rc.Lambda(l)
	if _, err := w.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.CreateAlias(t.Context(), &lambda.CreateAliasInput{FunctionName: aws.String(name), Name: aws.String("live"), FunctionVersion: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	get := func() error {
		_, err := w.GetProvisionedConcurrencyConfig(t.Context(), &lambda.GetProvisionedConcurrencyConfigInput{FunctionName: aws.String(name), Qualifier: aws.String("live")})
		return err
	}
	for range 3 {
		if get() == nil {
			t.Fatal("no config expected")
		}
	}
	if got := l.CallCount("GetProvisionedConcurrencyConfig"); got != 1 {
		t.Fatalf("%d calls for three absent reads, want 1", got)
	}
	if _, err := w.PutProvisionedConcurrencyConfig(t.Context(), &lambda.PutProvisionedConcurrencyConfigInput{FunctionName: aws.String(name), Qualifier: aws.String("live"), ProvisionedConcurrentExecutions: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := get(); err != nil {
			t.Fatalf("the config exists now: %v", err)
		}
	}
	if got := l.CallCount("GetProvisionedConcurrencyConfig"); got != 3 {
		t.Fatalf("%d calls, want 3: a config that exists is read every time", got)
	}
}

// The async config (and its absence) is cached until a Put or Delete of it.
func TestAsyncConfigIsCachedUntilItChanges(t *testing.T) {
	l, name := newFn(t)
	rc := readcache.New()
	w := rc.Lambda(l)
	get := func() error {
		_, err := w.GetFunctionEventInvokeConfig(t.Context(), &lambda.GetFunctionEventInvokeConfigInput{FunctionName: aws.String(name)})
		return err
	}
	for range 3 {
		if get() == nil {
			t.Fatal("no config expected")
		}
	}
	if got := l.CallCount("GetFunctionEventInvokeConfig"); got != 1 {
		t.Fatalf("%d calls, want 1", got)
	}
	if _, err := w.PutFunctionEventInvokeConfig(t.Context(), &lambda.PutFunctionEventInvokeConfigInput{FunctionName: aws.String(name), MaximumRetryAttempts: aws.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	if err := get(); err != nil {
		t.Fatalf("the config exists now: %v", err)
	}
}

// Deleting one version patches the cached lists (no new list call); a failed delete drops them.
func TestDeletingAVersionPatchesTheCachedList(t *testing.T) {
	l, name := newFn(t)
	rc := readcache.New()
	w := rc.Lambda(l)
	for range 2 {
		if _, err := w.PublishVersion(t.Context(), &lambda.PublishVersionInput{FunctionName: aws.String(name)}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.UpdateFunctionConfiguration(t.Context(), &lambda.UpdateFunctionConfigurationInput{FunctionName: aws.String(name), Description: aws.String(t.Name() + time.Now().String())}); err != nil {
			t.Fatal(err)
		}
	}
	if n := list(t, w, name); n != 3 {
		t.Fatalf("%d entries, want $LATEST and 2 versions", n)
	}
	before := l.CallCount("ListVersionsByFunction")
	if _, err := w.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(name), Qualifier: aws.String("1")}); err != nil {
		t.Fatal(err)
	}
	if n := list(t, w, name); n != 2 || l.CallCount("ListVersionsByFunction") != before {
		t.Fatalf("%d entries, %d list calls: want the patched list (2) and no call", n, l.CallCount("ListVersionsByFunction")-before)
	}
	l.RejectNext("DeleteFunction", errors.New("connection reset"))
	if _, err := w.DeleteFunction(t.Context(), &lambda.DeleteFunctionInput{FunctionName: aws.String(name), Qualifier: aws.String("2")}); err == nil {
		t.Fatal("the rejected delete must fail")
	}
	if n := list(t, w, name); n != 2 || l.CallCount("ListVersionsByFunction") != before+1 {
		t.Fatalf("a failed delete must drop the list: %d entries, %d calls", n, l.CallCount("ListVersionsByFunction")-before)
	}
}
