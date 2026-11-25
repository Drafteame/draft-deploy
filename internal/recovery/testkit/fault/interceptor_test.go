//go:build faultinject

package fault

import (
	"context"
	"errors"
	"net"
	"os"
	"testing"

	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/smithy-go"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

func put(inj *Injector, d *DynamoDB, sk string) error {
	_, err := WrapDynamoDB(inj, d).PutItem(bg(), &dynamodb.PutItemInput{TableName: aws.String(tbl), Item: item("p", sk)})
	return err
}

func exists(t *testing.T, d *DynamoDB, sk string) bool {
	t.Helper()
	out, err := d.GetItem(t.Context(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", sk)})
	if err != nil {
		t.Fatal(err)
	}
	return out.Item != nil
}

func TestFailCallNWithThrottling(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	inj := NewInjector(Rule{Op: "PutItem", Call: 2, Kind: Throttle})

	if err := put(inj, d, "1"); err != nil {
		t.Fatalf("call 1: %v", err)
	}
	err := put(inj, d, "2")
	var api smithy.APIError
	if !errors.As(err, &api) || api.ErrorCode() != "ThrottlingException" {
		t.Fatalf("call 2 err = %v, want ThrottlingException", err)
	}
	if exists(t, d, "2") {
		t.Fatal("a throttled call must not be applied")
	}
	if err := put(inj, d, "3"); err != nil {
		t.Fatalf("call 3: %v", err)
	}
}

func TestFailCallNWithTimeout(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	err := put(NewInjector(Rule{Op: "PutItem", Call: 1, Kind: Timeout}), d, "1")
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("err = %v, want a timeout net.Error", err)
	}
	if exists(t, d, "1") {
		t.Fatal("a timeout injected before the call must not apply it")
	}
}

func TestFailCallNWith5xx(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	err := put(NewInjector(Rule{Op: "PutItem", Call: 1, Kind: ServerError}), d, "1")
	var re *smithyhttp.ResponseError
	if !errors.As(err, &re) || re.HTTPStatusCode() != 500 {
		t.Fatalf("err = %v, want HTTP 500 response error", err)
	}
	if exists(t, d, "1") {
		t.Fatal("a 5xx injected before the call must not apply it")
	}
}

func TestLostResponseAppliesTheChange(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	err := put(NewInjector(Rule{Op: "PutItem", Call: 1, Kind: LostResponse}), d, "1")
	if !errors.Is(err, ErrLostResponse) {
		t.Fatalf("err = %v, want ErrLostResponse", err)
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("a lost response must look like an ambiguous timeout, got %v", err)
	}
	if !exists(t, d, "1") {
		t.Fatal("a lost response must apply the change")
	}
}

func TestRuleWithoutOpCountsEveryCallAndTimesRepeats(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	inj := NewInjector(Rule{Call: 2, Times: 2, Kind: ServerError})
	w := WrapDynamoDB(inj, d)
	in := &dynamodb.PutItemInput{TableName: aws.String(tbl), Item: item("p", "1")}
	get := &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "1")}

	var errs []bool
	_, err := w.PutItem(bg(), in)
	errs = append(errs, err != nil)
	_, err = w.GetItem(bg(), get)
	errs = append(errs, err != nil)
	_, err = w.GetItem(bg(), get)
	errs = append(errs, err != nil)
	_, err = w.GetItem(bg(), get)
	errs = append(errs, err != nil)
	want := []bool{false, true, true, false}
	for i := range want {
		if errs[i] != want[i] {
			t.Fatalf("failures = %v, want %v", errs, want)
		}
	}
	if got := inj.Calls(); len(got) != 4 || got[0] != "PutItem" || got[1] != "GetItem" {
		t.Fatalf("calls = %v", got)
	}
}

func TestRuleCountsPerOperation(t *testing.T) {
	t.Parallel()
	d := NewDynamoDB(tbl)
	inj := NewInjector(Rule{Op: "PutItem", Call: 2, Kind: Throttle})
	w := WrapDynamoDB(inj, d)
	// Gets do not advance the PutItem counter.
	for range 3 {
		if _, err := w.GetItem(bg(), &dynamodb.GetItemInput{TableName: aws.String(tbl), Key: key("p", "1")}); err != nil {
			t.Fatal(err)
		}
	}
	if err := put(inj, d, "1"); err != nil {
		t.Fatalf("first put: %v", err)
	}
	if err := put(inj, d, "2"); err == nil {
		t.Fatal("second put should be throttled")
	}
}

func TestWrappersCoverTheOtherClients(t *testing.T) {
	t.Parallel()
	l := WrapLambda(NewInjector(Rule{Op: "UpdateAlias", Call: 1, Kind: Throttle}), stubLambda{})
	_, err := l.UpdateAlias(bg(), &lambda.UpdateAliasInput{})
	if err == nil {
		t.Fatal("UpdateAlias should be throttled")
	}
	if _, err := l.GetAlias(bg(), &lambda.GetAliasInput{}); err != nil {
		t.Fatalf("GetAlias: %v", err)
	}
}

func bg() context.Context { return context.Background() }

// stubLambda answers the two calls the test makes; any other call panics on the nil embed.
type stubLambda struct{ awsapi.Lambda }

func (stubLambda) GetAlias(context.Context, *lambda.GetAliasInput, ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	return &lambda.GetAliasOutput{}, nil
}

func (stubLambda) UpdateAlias(context.Context, *lambda.UpdateAliasInput, ...func(*lambda.Options)) (*lambda.UpdateAliasOutput, error) {
	return &lambda.UpdateAliasOutput{}, nil
}
