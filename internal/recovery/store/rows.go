package store

import (
	"fmt"
	"reflect"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"

	"github.com/Drafteame/draft-deploy/internal/recovery/model"
)

// Attribute names shared by every row. PK and SK are the table keys; revision
// is the optimistic counter (a field of model.Op, and an attribute the store
// manages on FUNCTION and STEP rows, where an absent value means 0).
const (
	attrPK       = "PK"
	attrSK       = "SK"
	attrRevision = "revision"

	attrLeaseOwner = "leaseOwner"
	attrLeaseEpoch = "leaseEpoch"
)

// Row is the set of row types the store persists.
type Row interface {
	model.State | model.Request | model.Op | model.FunctionRow | model.Step
}

// rowKind is the kind of a row, derived from its sort key.
type rowKind int

const (
	kindState rowKind = iota + 1
	kindRequest
	kindOp
	kindFunction
	kindStep
)

func (k rowKind) String() string {
	switch k {
	case kindState:
		return "STATE"
	case kindRequest:
		return "REQUEST"
	case kindOp:
		return "OP"
	case kindFunction:
		return "FUNCTION"
	case kindStep:
		return "STEP"
	}
	return "UNKNOWN"
}

// kindOfSK classifies a sort key by the exact formats of CONTRACTS.md.
func kindOfSK(sk string) (rowKind, error) {
	opPrefix := model.OpSK("")
	switch {
	case sk == model.SKState:
		return kindState, nil
	case strings.HasPrefix(sk, model.RequestSK("")) && len(sk) > len(model.RequestSK("")):
		return kindRequest, nil
	case strings.HasPrefix(sk, opPrefix):
		rest := sk[len(opPrefix):]
		id, tail, hasTail := strings.Cut(rest, "#")
		if id == "" {
			break
		}
		switch {
		case !hasTail:
			return kindOp, nil
		case strings.HasPrefix(tail, "FUNCTION#") && len(tail) > len("FUNCTION#"):
			return kindFunction, nil
		case strings.HasPrefix(tail, "STEP#") && len(tail) > len("STEP#"):
			return kindStep, nil
		}
	}
	return 0, fmt.Errorf("%w: sort key %q is not STATE, REQUEST#<hash>, OP#<id>, OP#<id>#FUNCTION#<fn> or OP#<id>#STEP#<n>", ErrInvalidInput, sk)
}

// attrInfo describes one attribute of a row type.
type attrInfo struct {
	// omitEmpty is true when the model omits the zero value, so "zero" means
	// "absent" (a Set to zero becomes a REMOVE, an Eq to zero becomes
	// attribute_not_exists).
	omitEmpty bool
	// managed attributes (keys and revision) are read in conditions but never
	// written through Change.
	managed bool
}

var (
	kindTypes = map[rowKind]reflect.Type{
		kindState:    reflect.TypeFor[model.State](),
		kindRequest:  reflect.TypeFor[model.Request](),
		kindOp:       reflect.TypeFor[model.Op](),
		kindFunction: reflect.TypeFor[model.FunctionRow](),
		kindStep:     reflect.TypeFor[model.Step](),
	}
	attrTables = sync.OnceValue(buildAttrTables)
)

// buildAttrTables reads the dynamodbav tags of the model once.
func buildAttrTables() map[rowKind]map[string]attrInfo {
	out := map[rowKind]map[string]attrInfo{}
	for k, t := range kindTypes {
		m := map[string]attrInfo{}
		collectAttrs(t, m)
		m[attrPK] = attrInfo{managed: true}
		m[attrSK] = attrInfo{managed: true}
		// revision: a model field on OP; store-managed (absent == 0) elsewhere.
		if info, ok := m[attrRevision]; ok {
			info.managed = true
			m[attrRevision] = info
		} else if k == kindFunction || k == kindStep {
			m[attrRevision] = attrInfo{omitEmpty: true, managed: true}
		}
		out[k] = m
	}
	return out
}

func collectAttrs(t reflect.Type, into map[string]attrInfo) {
	for i := range t.NumField() {
		f := t.Field(i)
		tag, ok := f.Tag.Lookup("dynamodbav")
		if f.Anonymous && !ok {
			collectAttrs(f.Type, into)
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		into[name] = attrInfo{omitEmpty: strings.Contains(opts, "omitempty")}
	}
}

// lookupAttr returns the metadata of attr for the row kind, or ErrInvalidInput.
func lookupAttr(k rowKind, attr string) (attrInfo, error) {
	info, ok := attrTables()[k][attr]
	if !ok {
		return attrInfo{}, fmt.Errorf("%w: %s rows have no attribute %q", ErrInvalidInput, k, attr)
	}
	return info, nil
}

// item is a DynamoDB item.
type item = map[string]types.AttributeValue

// marshalRow encodes a row with the dynamodbav tags of the model.
func marshalRow(row any) (item, error) {
	it, err := attributevalue.MarshalMap(row)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal row: %v", ErrInvalidInput, err)
	}
	return it, nil
}

// unmarshalRow decodes an item into the row type pointed to by out.
func unmarshalRow(it item, out any) error {
	if err := attributevalue.UnmarshalMap(it, out); err != nil {
		return fmt.Errorf("store: unmarshal row: %w", err)
	}
	return nil
}

// keyOfRow returns the key of a row and its kind, checking that the sort key
// has the format of the row type.
func keyOfRow(row any) (model.Key, rowKind, error) {
	var (
		key  model.Key
		want rowKind
	)
	switch r := row.(type) {
	case model.State:
		key, want = r.Key, kindState
	case model.Request:
		key, want = r.Key, kindRequest
	case model.Op:
		key, want = r.Key, kindOp
	case model.FunctionRow:
		key, want = r.Key, kindFunction
	case model.Step:
		key, want = r.Key, kindStep
	default:
		return model.Key{}, 0, fmt.Errorf("%w: unsupported row type %T", ErrInvalidInput, row)
	}
	got, err := checkKey(key)
	if err != nil {
		return model.Key{}, 0, err
	}
	if got != want {
		return model.Key{}, 0, fmt.Errorf("%w: a %T cannot have sort key %q (it is a %s key)", ErrInvalidInput, row, key.SK, got)
	}
	return key, want, nil
}

// checkKey validates PK and SK and returns the row kind.
func checkKey(key model.Key) (rowKind, error) {
	if !strings.HasPrefix(key.PK, "SERVICE#") || len(key.PK) == len("SERVICE#") {
		return 0, fmt.Errorf("%w: partition key %q is not SERVICE#<acct>#<region>#<service>#<stage>", ErrInvalidInput, key.PK)
	}
	return kindOfSK(key.SK)
}

// keyItem encodes a key for GetItem, UpdateItem and ConditionCheck.
func keyItem(key model.Key) item {
	return item{
		attrPK: &types.AttributeValueMemberS{Value: key.PK},
		attrSK: &types.AttributeValueMemberS{Value: key.SK},
	}
}

// keyOfItem reads the key of an item.
func keyOfItem(it item) model.Key {
	var k model.Key
	if v, ok := it[attrPK].(*types.AttributeValueMemberS); ok {
		k.PK = v.Value
	}
	if v, ok := it[attrSK].(*types.AttributeValueMemberS); ok {
		k.SK = v.Value
	}
	return k
}

// intAttr reads a numeric attribute as int64; absent or not a number is 0.
func intAttr(it item, attr string) int64 {
	var n int64
	if v, ok := it[attr]; ok {
		if err := attributevalue.Unmarshal(v, &n); err != nil {
			return 0
		}
	}
	return n
}

// strAttr reads a string attribute; absent or not a string is "".
func strAttr(it item, attr string) string {
	if v, ok := it[attr].(*types.AttributeValueMemberS); ok {
		return v.Value
	}
	return ""
}
