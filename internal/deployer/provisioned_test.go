package deployer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"
)

// provisionedFake serves alias and provisioned concurrency reads from scripted
// responses; the last response repeats once a script is exhausted.
type provisionedFake struct {
	aliases  []*lambda.GetAliasOutput
	aliasErr error
	configs  []*lambda.GetProvisionedConcurrencyConfigOutput
	puts     []error

	aliasReads  int
	configReads int
	putCalls    []int32
	deletes     int
}

func (f *provisionedFake) GetAlias(_ context.Context, _ *lambda.GetAliasInput, _ ...func(*lambda.Options)) (*lambda.GetAliasOutput, error) {
	f.aliasReads++
	if f.aliasErr != nil {
		return nil, f.aliasErr
	}
	return f.aliases[min(f.aliasReads, len(f.aliases))-1], nil
}

func (f *provisionedFake) GetProvisionedConcurrencyConfig(_ context.Context, _ *lambda.GetProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.GetProvisionedConcurrencyConfigOutput, error) {
	f.configReads++
	if len(f.configs) == 0 {
		return nil, &types.ProvisionedConcurrencyConfigNotFoundException{}
	}
	return f.configs[min(f.configReads, len(f.configs))-1], nil
}

func (f *provisionedFake) PutProvisionedConcurrencyConfig(_ context.Context, in *lambda.PutProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.PutProvisionedConcurrencyConfigOutput, error) {
	f.putCalls = append(f.putCalls, aws.ToInt32(in.ProvisionedConcurrentExecutions))
	if len(f.puts) >= len(f.putCalls) {
		return nil, f.puts[len(f.putCalls)-1]
	}
	return &lambda.PutProvisionedConcurrencyConfigOutput{}, nil
}

func (f *provisionedFake) DeleteProvisionedConcurrencyConfig(_ context.Context, _ *lambda.DeleteProvisionedConcurrencyConfigInput, _ ...func(*lambda.Options)) (*lambda.DeleteProvisionedConcurrencyConfigOutput, error) {
	f.deletes++
	return &lambda.DeleteProvisionedConcurrencyConfigOutput{}, nil
}

func liveAlias() *lambda.GetAliasOutput {
	return &lambda.GetAliasOutput{FunctionVersion: aws.String("47")}
}

func requested(value int32, status types.ProvisionedConcurrencyStatusEnum) *lambda.GetProvisionedConcurrencyConfigOutput {
	return &lambda.GetProvisionedConcurrencyConfigOutput{RequestedProvisionedConcurrentExecutions: aws.Int32(value), Status: status}
}

func recordLogs(lines *[]string) LogFunc {
	return func(format string, args ...any) { *lines = append(*lines, fmt.Sprintf(format, args...)) }
}

func TestPrepareAliasResourcesReportsMissingAlias(t *testing.T) {
	fake := &provisionedFake{aliasErr: &types.ResourceNotFoundException{}, configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)}}
	var logs []string

	if err := prepareAliasResources(context.Background(), fake, recordLogs(&logs), "fn", "live", nil); err != nil {
		t.Fatalf("prepareAliasResources() error = %v", err)
	}
	if fake.deletes != 0 || fake.configReads != 0 {
		t.Fatalf("deletes=%d configReads=%d, want no provisioned concurrency calls on a missing alias", fake.deletes, fake.configReads)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "alias live is missing") {
		t.Fatalf("logs = %v, want missing alias warning", logs)
	}
}

func TestPrepareAliasResourcesFailsOnAliasReadError(t *testing.T) {
	fake := &provisionedFake{aliasErr: &types.TooManyRequestsException{}}

	err := prepareAliasResources(context.Background(), fake, recordLogs(new([]string)), "fn", "live", nil)
	if err == nil || !strings.Contains(err.Error(), "reading alias live") {
		t.Fatalf("prepareAliasResources() error = %v, want alias read error", err)
	}
}

func TestPrepareAliasResourcesRemovesStaleProvisionedConcurrency(t *testing.T) {
	fake := &provisionedFake{aliases: []*lambda.GetAliasOutput{liveAlias()}, configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)}}

	if err := prepareAliasResources(context.Background(), fake, recordLogs(new([]string)), "fn", "live", nil); err != nil {
		t.Fatalf("prepareAliasResources() error = %v", err)
	}
	if fake.deletes != 1 {
		t.Fatalf("deletes = %d, want 1", fake.deletes)
	}
}

func TestPrepareAliasResourcesSkipsDeleteWithoutProvisionedConcurrency(t *testing.T) {
	fake := &provisionedFake{aliases: []*lambda.GetAliasOutput{liveAlias()}}

	if err := prepareAliasResources(context.Background(), fake, recordLogs(new([]string)), "fn", "live", nil); err != nil {
		t.Fatalf("prepareAliasResources() error = %v", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("deletes = %d, want 0", fake.deletes)
	}
}

func TestPrepareAliasResourcesKeepsDesiredProvisionedConcurrency(t *testing.T) {
	fake := &provisionedFake{aliases: []*lambda.GetAliasOutput{liveAlias()}, configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)}}
	desired := 8

	if err := prepareAliasResources(context.Background(), fake, recordLogs(new([]string)), "fn", "live", &desired); err != nil {
		t.Fatalf("prepareAliasResources() error = %v", err)
	}
	if fake.deletes != 0 {
		t.Fatalf("deletes = %d, want 0", fake.deletes)
	}
}

func noSleep(context.Context) error { return nil }

func weightedAlias() *lambda.GetAliasOutput {
	return &lambda.GetAliasOutput{FunctionVersion: aws.String("48"), RoutingConfig: &types.AliasRoutingConfiguration{AdditionalVersionWeights: map[string]float64{"47": 0.5}}}
}

func TestApplyProvisionedConcurrencyUnchangedWaitsWithoutPut(t *testing.T) {
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{weightedAlias(), liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{
			requested(8, types.ProvisionedConcurrencyStatusEnumInProgress),
			requested(8, types.ProvisionedConcurrencyStatusEnumReady),
		},
	}
	current := provisionedConcurrency{Requested: 8, Exists: true}

	if err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", current, 8, noSleep); err != nil {
		t.Fatalf("applyProvisionedConcurrency() error = %v", err)
	}
	if len(fake.putCalls) != 0 {
		t.Fatalf("puts = %v, want none for an unchanged value", fake.putCalls)
	}
	if fake.aliasReads != 3 || fake.configReads != 2 {
		t.Fatalf("aliasReads=%d configReads=%d, want to wait for weights to clear and READY", fake.aliasReads, fake.configReads)
	}
}

func TestApplyProvisionedConcurrencyChangedWaitsThenPuts(t *testing.T) {
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{weightedAlias(), liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)},
	}
	current := provisionedConcurrency{Requested: 8, Exists: true}

	if err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", current, 10, noSleep); err != nil {
		t.Fatalf("applyProvisionedConcurrency() error = %v", err)
	}
	if len(fake.putCalls) != 1 || fake.putCalls[0] != 10 {
		t.Fatalf("puts = %v, want one put of 10", fake.putCalls)
	}
	if fake.aliasReads < 2 {
		t.Fatalf("aliasReads = %d, want the put to wait for the alias move", fake.aliasReads)
	}
}

func TestApplyProvisionedConcurrencyNewPutsWithoutWaitingFirst(t *testing.T) {
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)},
	}

	if err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", provisionedConcurrency{}, 8, noSleep); err != nil {
		t.Fatalf("applyProvisionedConcurrency() error = %v", err)
	}
	if len(fake.putCalls) != 1 || fake.putCalls[0] != 8 {
		t.Fatalf("puts = %v, want one put of 8", fake.putCalls)
	}
	if fake.aliasReads != 1 {
		t.Fatalf("aliasReads = %d, want only the wait after the put", fake.aliasReads)
	}
}

func TestApplyProvisionedConcurrencyRetriesWeightedAliasConflict(t *testing.T) {
	conflict := &types.InvalidParameterValueException{Message: aws.String("Alias with weights can not be used with Provisioned Concurrency")}
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)},
		puts:    []error{conflict},
	}

	if err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", provisionedConcurrency{}, 8, noSleep); err != nil {
		t.Fatalf("applyProvisionedConcurrency() error = %v", err)
	}
	if len(fake.putCalls) != 2 {
		t.Fatalf("puts = %v, want a retry after the weighted alias conflict", fake.putCalls)
	}
}

func TestApplyProvisionedConcurrencyStopsRetryingConflict(t *testing.T) {
	conflict := &types.InvalidParameterValueException{Message: aws.String("Alias with weights can not be used with Provisioned Concurrency")}
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)},
		puts:    []error{conflict, conflict, conflict},
	}

	err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", provisionedConcurrency{}, 8, noSleep)
	if err == nil || len(fake.putCalls) != provisionedPutMaxAttempt {
		t.Fatalf("err=%v puts=%v, want failure after %d attempts", err, fake.putCalls, provisionedPutMaxAttempt)
	}
}

func TestApplyProvisionedConcurrencyReportsFailedStatus(t *testing.T) {
	failed := requested(8, types.ProvisionedConcurrencyStatusEnumFailed)
	failed.StatusReason = aws.String("insufficient account concurrency")
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{liveAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{failed},
	}

	err := applyProvisionedConcurrency(context.Background(), fake, recordLogs(new([]string)), "fn", "live", provisionedConcurrency{}, 8, noSleep)
	if err == nil || !strings.Contains(err.Error(), "insufficient account concurrency") {
		t.Fatalf("applyProvisionedConcurrency() error = %v, want FAILED status reason", err)
	}
}

func TestWaitProvisionedConcurrencyReadyStopsOnSleepError(t *testing.T) {
	fake := &provisionedFake{
		aliases: []*lambda.GetAliasOutput{weightedAlias()},
		configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumInProgress)},
	}
	timeout := func(context.Context) error { return context.DeadlineExceeded }

	err := waitProvisionedConcurrencyReady(context.Background(), fake, "fn", "live", timeout)
	if err == nil || !strings.Contains(err.Error(), "waiting for provisioned concurrency") {
		t.Fatalf("waitProvisionedConcurrencyReady() error = %v, want timeout error", err)
	}
}

func TestReadProvisionedConcurrency(t *testing.T) {
	missing, err := readProvisionedConcurrency(context.Background(), &provisionedFake{}, "fn", "live")
	if err != nil || missing.Exists {
		t.Fatalf("missing config = %+v, err = %v, want not existing", missing, err)
	}

	fake := &provisionedFake{configs: []*lambda.GetProvisionedConcurrencyConfigOutput{requested(8, types.ProvisionedConcurrencyStatusEnumReady)}}
	got, err := readProvisionedConcurrency(context.Background(), fake, "fn", "live")
	if err != nil || got != (provisionedConcurrency{Requested: 8, Exists: true}) {
		t.Fatalf("config = %+v, err = %v, want 8 existing", got, err)
	}
}
