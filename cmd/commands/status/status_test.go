package status

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/spf13/cobra"

	"github.com/Drafteame/draft-deploy/internal/recovery"
	"github.com/Drafteame/draft-deploy/internal/recovery/awsapi"
	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	recoverpkg "github.com/Drafteame/draft-deploy/internal/recovery/recover"
	"github.com/Drafteame/draft-deploy/internal/recovery/store"
	"github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

const table = "state"

type scanOnce struct {
	awsapi.DynamoDB
	items []map[string]types.AttributeValue
}

func (s scanOnce) Scan(context.Context, *dynamodb.ScanInput, ...func(*dynamodb.Options)) (*dynamodb.ScanOutput, error) {
	return &dynamodb.ScanOutput{Items: s.items}, nil
}

type factory struct{ db awsapi.DynamoDB }

func (f factory) NewDynamoDB(context.Context) (awsapi.DynamoDB, error) { return f.db, nil }
func (factory) NewS3(context.Context) (awsapi.S3, error)               { return nil, nil }

// withFakes replaces the environment of the command with an in-memory table
// holding one blocked service.
func withFakes(t *testing.T) {
	t.Helper()
	ddb := fault.NewDynamoDB(table)
	st, err := store.New(ddb, table)
	if err != nil {
		t.Fatal(err)
	}
	pk := model.PartitionKey("111111111111", "us-east-1", "orders", "prod")
	state := model.State{Key: model.Key{PK: pk, SK: model.SKState}, Availability: model.AvailabilityBlocked, Generation: 3, ActiveOperationID: "op1"}
	op := model.Op{
		Key: model.Key{PK: pk, SK: model.OpSK("op1")}, Kind: model.OpKindDeploy, Status: model.OpBlocked,
		Direction: model.DirectionForward, Revision: 1, BlockReason: model.BlockDrift,
	}
	for _, w := range []store.Write{store.Create(state), store.Create(op)} {
		if err := st.Do(t.Context(), w); err != nil {
			t.Fatal(err)
		}
	}
	item, err := attributevalue.MarshalMap(state)
	if err != nil {
		t.Fatal(err)
	}
	old := newEnv
	t.Cleanup(func() { newEnv = old })
	newEnv = func(cmd *cobra.Command, _ string) (recoverpkg.CommandEnv, error) {
		return recoverpkg.CommandEnv{
			Config:   recovery.Config{StateTable: table, PackageBucket: "b"},
			Factory:  factory{db: scanOnce{DynamoDB: ddb, items: []map[string]types.AttributeValue{item}}},
			Identity: func(context.Context) (string, string, error) { return "111111111111", "us-east-1", nil },
			Out:      cmd.OutOrStdout(),
		}, nil
	}
}

func run(t *testing.T, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := newCmd()
	var out, errb bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errb)
	cmd.SetArgs(args)
	err = cmd.ExecuteContext(t.Context())
	return out.String(), errb.String(), err
}

func TestStatusCommandShowsService(t *testing.T) {
	withFakes(t)
	out, _, err := run(t, "--service-name", "orders", "--stage", "prod")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Availability: BLOCKED", "adopt --service-name orders --stage prod"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
}

func TestStatusCommandJSON(t *testing.T) {
	withFakes(t)
	out, _, err := run(t, "--service-name", "orders", "--stage", "prod", "--json")
	if err != nil || !strings.Contains(out, `"schemaVersion": 1`) {
		t.Fatalf("err=%v out=%s", err, out)
	}
}

func TestStatusCommandBlockedJSON(t *testing.T) {
	withFakes(t)
	out, _, err := run(t, "--blocked", "--json")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"schemaVersion": 1`, `"count": 1`, `"service": "orders"`, `"reason": "DRIFT"`} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
}

func TestStatusCommandBlockedExcludesServiceName(t *testing.T) {
	withFakes(t)
	if _, _, err := run(t, "--blocked", "--service-name", "orders"); err == nil {
		t.Fatal("--blocked with --service-name must fail")
	}
}

// TestStatusCommandDisabledMode uses the real environment of the command: with
// no table and no bucket it must stop before any AWS client exists.
func TestStatusCommandDisabledMode(t *testing.T) {
	t.Setenv(recovery.EnvStateTable, "")
	t.Setenv(recovery.EnvPackageBucket, "")
	old := recovery.Flags
	recovery.Flags = recovery.Config{}
	t.Cleanup(func() { recovery.Flags = old })

	out, errOut, err := run(t, "--service-name", "orders", "--stage", "prod")
	if err == nil || !strings.Contains(err.Error(), "recoverable mode is not active") {
		t.Fatalf("err=%v", err)
	}
	if out != "" {
		t.Fatalf("stdout must stay empty: %q", out)
	}
	if !strings.Contains(errOut, "not active") {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestStatusCommandIsRegistered(t *testing.T) {
	if GetCmd().Use != "status" || GetCmd().RunE == nil {
		t.Fatal("status command is not wired")
	}
}
