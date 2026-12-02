package store

import (
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
	fakeddb "github.com/Drafteame/draft-deploy/internal/recovery/testkit/fault"
)

func TestRowsRoundTripEveryRowType(t *testing.T) {
	t.Parallel()
	cases := map[string]any{
		"state": testState("exec-1", 4),
		"request": model.Request{
			Key: model.Key{PK: testPK, SK: model.RequestSK("h1")}, OperationID: "op-X"},
		"op": model.Op{
			Key: model.Key{PK: testPK, SK: model.OpSK("op-X")}, Kind: model.OpKindDeploy, Status: model.OpBlocked,
			Phase: model.PhaseUpdatingCode, Direction: model.DirectionForward, Revision: 3, BaseGeneration: 12,
			PackageRef: "s3://b/manifest.json", BlockReason: model.BlockDrift, BlockedStep: 2, ClosedGeneration: 13,
			AdoptActor: "role/oncall", AdoptReason: "why", ObservedRef: "s3://b/observed-op-0.json"},
		"function": model.FunctionRow{
			Key: model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}, Classification: model.ClassCodeAndConfig},
		"step": model.Step{
			Key: model.Key{PK: testPK, SK: model.StepSK("op-X", 7)}, Kind: model.StepTakeover, Status: model.StepConfirmed,
			Desired: `{"a":1}`, ExecutionID: "exec-1", LeaseEpoch: 5, Result: "ok", PreviousOwner: "exec-0",
			ConfirmedBy: "run 4821/1 completed", ObservedRef: "s3://b/o.json", Actor: "me", Reason: "r"},
	}
	for name, row := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			it, err := marshalRow(row)
			if err != nil {
				t.Fatal(err)
			}
			back := reflect.New(reflect.TypeOf(row))
			if err := unmarshalRow(it, back.Interface()); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back.Elem().Interface(), row) {
				t.Fatalf("round trip = %+v, want %+v", back.Elem().Interface(), row)
			}
		})
	}
}

func TestZeroOmitEmptyAttributesAreAbsent(t *testing.T) {
	t.Parallel()
	st := model.State{Key: model.Key{PK: testPK, SK: model.SKState}, Availability: model.AvailabilityAvailable, Generation: 3, LeaseEpoch: 4}
	op := model.Op{Key: model.Key{PK: testPK, SK: model.OpSK("op-X")}, Kind: model.OpKindDeploy, Status: model.OpPending, Direction: model.DirectionForward, Revision: 1}
	step := model.Step{Key: model.Key{PK: testPK, SK: model.StepSK("op-X", 1)}, Kind: model.StepUpdateCode, Status: model.StepIntent, LeaseEpoch: 4}
	for _, tc := range []struct {
		name   string
		row    any
		absent []string
		there  []string
	}{
		{"state", st, []string{"leaseExpiresAt", "leaseOwner", "leaseRunId", "baselineRef", "activeOperationId"}, []string{"leaseEpoch", "generation", "availability"}},
		{"op", op, []string{"blockedStep", "closedGeneration", "blockReason", "phase", "packageRef", "adoptActor", "observedRef"}, []string{"revision", "baseGeneration", "status"}},
		{"step", step, []string{"desired", "result", "executionId", "previousOwner"}, []string{"leaseEpoch", "kind", "status"}},
	} {
		it, err := marshalRow(tc.row)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range tc.absent {
			if _, ok := it[a]; ok {
				t.Errorf("%s: zero %q must be omitted", tc.name, a)
			}
		}
		for _, a := range tc.there {
			if _, ok := it[a]; !ok {
				t.Errorf("%s: %q must be written even when zero (not omitempty)", tc.name, a)
			}
		}
	}
}

func TestKeyFormatsMatchContracts(t *testing.T) {
	t.Parallel()
	for sk, want := range map[string]rowKind{
		"STATE":                           kindState,
		"REQUEST#abc":                     kindRequest,
		"OP#op-X":                         kindOp,
		"OP#op-X#FUNCTION#api":            kindFunction,
		"OP#op-X#STEP#000000000002":       kindStep,
		model.StepSK("op-X", 123):         kindStep,
		model.FunctionSK("op-X", "trace"): kindFunction,
	} {
		got, err := kindOfSK(sk)
		if err != nil || got != want {
			t.Errorf("kindOfSK(%q) = %v, %v; want %v", sk, got, err, want)
		}
	}
	for _, bad := range []string{"", "state", "REQUEST#", "OP#", "OP#x#NOPE#1", "OP#x#STEP#", "OP##STEP#1", "OTHER#1"} {
		if _, err := kindOfSK(bad); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("kindOfSK(%q): err = %v, want ErrInvalidInput", bad, err)
		}
	}
	if _, err := checkKey(model.Key{PK: "STATE", SK: "STATE"}); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("a PK that is not SERVICE#... must be rejected, got %v", err)
	}
}

func TestCreateRejectsMismatchedKeys(t *testing.T) {
	t.Parallel()
	s, _, g := newTestStore(t)
	bad := testOp("op-X", 1, model.OpRunning)
	bad.SK = model.SKState // an Op written at the STATE key would overwrite nothing today, but is a bug
	if err := s.Do(t.Context(), Create(bad)); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("Op with STATE key: err = %v, want ErrInvalidInput", err)
	}
	st := testState("a", 1)
	st.SK = model.OpSK("x")
	if err := s.Do(t.Context(), Create(st)); !errors.Is(err, ErrInvalidInput) {
		t.Errorf("State with OP key: err = %v, want ErrInvalidInput", err)
	}
	if g.Calls() != 0 {
		t.Errorf("rejected writes reached DynamoDB")
	}
}

// reservedSample returns a non-zero value for an attribute of a row type.
func reservedSample(t *testing.T, k rowKind, attr string) any {
	t.Helper()
	var find func(rt reflect.Type) (reflect.Type, bool)
	find = func(rt reflect.Type) (reflect.Type, bool) {
		for i := range rt.NumField() {
			f := rt.Field(i)
			tag, ok := f.Tag.Lookup("dynamodbav")
			if f.Anonymous && !ok {
				if ft, ok := find(f.Type); ok {
					return ft, true
				}
				continue
			}
			if name, _, _ := strings.Cut(tag, ","); name == attr {
				return f.Type, true
			}
		}
		return nil, false
	}
	ft, ok := find(kindTypes[k])
	if !ok {
		t.Fatalf("attribute %q not found in %s", attr, k)
	}
	v := reflect.New(ft).Elem()
	switch ft.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Int64:
		v.SetInt(1)
	case reflect.Bool:
		v.SetBool(true)
	default:
		t.Fatalf("no sample for %s", ft)
	}
	return v.Interface()
}

// TestEveryModelAttributeWorksThroughAliases writes and compares every
// attribute of every row type, including DynamoDB's reserved words (status,
// result, ...). The fake rejects a reserved name without an alias, so passing
// proves the store never depends on that list.
func TestEveryModelAttributeWorksThroughAliases(t *testing.T) {
	t.Parallel()

	t.Run("control: the fake rejects a bare reserved word", func(t *testing.T) {
		t.Parallel()
		fake := fakeddb.NewDynamoDB(testTable)
		_, err := fake.UpdateItem(t.Context(), &dynamodb.UpdateItemInput{
			TableName:                 aws.String(testTable),
			Key:                       keyItem(model.Key{PK: testPK, SK: model.OpSK("x")}),
			UpdateExpression:          aws.String("SET status = :v"),
			ConditionExpression:       aws.String("result = :v"),
			ExpressionAttributeValues: map[string]types.AttributeValue{":v": &types.AttributeValueMemberS{Value: "x"}},
		})
		if err == nil || !strings.Contains(err.Error(), "eserved") {
			t.Fatalf("fake accepted a reserved word without alias: %v", err)
		}
	})

	seed := map[rowKind]any{
		kindState:    testState("", 0),
		kindOp:       testOp("op-X", 1, model.OpRunning),
		kindFunction: model.FunctionRow{Key: model.Key{PK: testPK, SK: model.FunctionSK("op-X", "api")}, Classification: model.ClassNoop},
		kindStep:     testStep("op-X", 1, model.StepIntent),
	}
	for kind := range seed {
		var attrs []string
		for a, info := range attrTables()[kind] {
			if !info.managed {
				attrs = append(attrs, a)
			}
		}
		sort.Strings(attrs)
		for _, attr := range attrs {
			t.Run(kind.String()+"/"+attr, func(t *testing.T) {
				t.Parallel()
				s, _, _ := newTestStore(t)
				switch r := seed[kind].(type) {
				case model.State:
					r.LeaseOwner, r.LeaseEpoch = "", 0
					mustDo(t, s, Create(r))
				case model.Op:
					mustDo(t, s, Create(r))
				case model.FunctionRow:
					mustDo(t, s, Create(r))
				case model.Step:
					mustDo(t, s, Create(r))
				}
				sample := reservedSample(t, kind, attr)
				// The condition is a tautology that names the attribute in every
				// comparison form, so every alias is exercised and used.
				taut := Or(Eq(attr, sample), Ne(attr, sample), NotExists(attr), Exists(attr), Lt(attr, sample), Ge(attr, sample))
				var w Write
				switch kind {
				case kindState:
					w = UpdateState(testPK, Fence{Owner: "", Epoch: 0}, []Change{Set(attr, sample)}, taut)
				default:
					key := keyOfSeed(seed[kind])
					rev := int64(0)
					if kind == kindOp {
						rev = 1
					}
					w = UpdateRow(key, rev, []Change{Set(attr, sample)}, taut)
				}
				if err := s.Do(t.Context(), w); err != nil {
					t.Fatalf("write through aliases failed: %v", err)
				}
			})
		}
	}
}

func keyOfSeed(row any) model.Key {
	k, _, err := keyOfRow(row)
	if err != nil {
		panic(err)
	}
	return k
}
