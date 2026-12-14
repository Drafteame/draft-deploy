package store

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// builder allocates the aliases of one expression set. EVERY attribute name goes
// through name() (#a0, #a1, ...) and every value through value() (:v0, :v1, ...),
// so nothing depends on DynamoDB's reserved-word list (status, result, name,
// owner, type, value, token, hash, region, role, state, action, ...). An alias
// is created at its first use, so every alias that is defined is used (the real
// service rejects unused ones).
type builder struct {
	names  map[string]string // alias -> attribute
	byAttr map[string]string // attribute -> alias
	values map[string]types.AttributeValue
}

func newBuilder() *builder {
	return &builder{
		names:  map[string]string{},
		byAttr: map[string]string{},
		values: map[string]types.AttributeValue{},
	}
}

func (b *builder) name(attr string) string {
	if a, ok := b.byAttr[attr]; ok {
		return a
	}
	a := fmt.Sprintf("#a%d", len(b.names))
	b.names[a] = attr
	b.byAttr[attr] = a
	return a
}

func (b *builder) value(v types.AttributeValue) string {
	a := fmt.Sprintf(":v%d", len(b.values))
	b.values[a] = v
	return a
}

// exprNames and exprValues return nil for empty maps: the service rejects an
// empty ExpressionAttributeNames or ExpressionAttributeValues.
func (b *builder) exprNames() map[string]string {
	if len(b.names) == 0 {
		return nil
	}
	return b.names
}

func (b *builder) exprValues() map[string]types.AttributeValue {
	if len(b.values) == 0 {
		return nil
	}
	return b.values
}

// Cond is a condition over the attributes of one row. Build it with Eq, Ne,
// Lt, Le, Gt, Ge, Exists, NotExists, And, Or and Not. Attribute names are the
// dynamodbav names of the model ("status", "leaseExpiresAt", ...); an unknown
// one makes the write fail with ErrInvalidInput before DynamoDB is called.
//
// For an attribute the model omits when empty (omitempty), Eq(attr, zero) means
// "absent" and Ne(attr, zero) means "present": Eq("leaseOwner", "") is
// attribute_not_exists(leaseOwner).
type Cond struct {
	render func(b *builder, k rowKind) (string, error)
}

func cmpCond(op, attr string, v any) Cond {
	return Cond{func(b *builder, k rowKind) (string, error) {
		info, err := lookupAttr(k, attr)
		if err != nil {
			return "", err
		}
		if info.omitEmpty && isZero(v) {
			switch op {
			case "=":
				return fmt.Sprintf("attribute_not_exists(%s)", b.name(attr)), nil
			case "<>":
				return fmt.Sprintf("attribute_exists(%s)", b.name(attr)), nil
			}
		}
		av, err := marshalValue(v)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s %s %s", b.name(attr), op, b.value(av)), nil
	}}
}

// Eq is attr = v.
func Eq(attr string, v any) Cond { return cmpCond("=", attr, v) }

// Ne is attr <> v.
func Ne(attr string, v any) Cond { return cmpCond("<>", attr, v) }

// Lt is attr < v.
func Lt(attr string, v any) Cond { return cmpCond("<", attr, v) }

// Le is attr <= v.
func Le(attr string, v any) Cond { return cmpCond("<=", attr, v) }

// Gt is attr > v.
func Gt(attr string, v any) Cond { return cmpCond(">", attr, v) }

// Ge is attr >= v.
func Ge(attr string, v any) Cond { return cmpCond(">=", attr, v) }

// Exists is attribute_exists(attr).
func Exists(attr string) Cond { return fnCond("attribute_exists", attr) }

// NotExists is attribute_not_exists(attr).
func NotExists(attr string) Cond { return fnCond("attribute_not_exists", attr) }

func fnCond(fn, attr string) Cond {
	return Cond{func(b *builder, k rowKind) (string, error) {
		if _, err := lookupAttr(k, attr); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s(%s)", fn, b.name(attr)), nil
	}}
}

// And is true when every condition is true.
func And(cs ...Cond) Cond { return join(" AND ", cs) }

// Or is true when any condition is true.
func Or(cs ...Cond) Cond { return join(" OR ", cs) }

// Not negates a condition.
func Not(c Cond) Cond {
	return Cond{func(b *builder, k rowKind) (string, error) {
		s, err := c.render(b, k)
		if err != nil {
			return "", err
		}
		return "NOT (" + s + ")", nil
	}}
}

func join(sep string, cs []Cond) Cond {
	return Cond{func(b *builder, k rowKind) (string, error) {
		if len(cs) == 0 {
			return "", fmt.Errorf("%w: empty condition list", ErrInvalidInput)
		}
		parts := make([]string, len(cs))
		for i, c := range cs {
			if c.render == nil {
				return "", fmt.Errorf("%w: zero Cond", ErrInvalidInput)
			}
			s, err := c.render(b, k)
			if err != nil {
				return "", err
			}
			parts[i] = "(" + s + ")"
		}
		return strings.Join(parts, sep), nil
	}}
}

// renderAll ANDs the given rendered parts and the user conditions.
func renderAll(b *builder, k rowKind, first []string, conds []Cond) (string, error) {
	parts := append([]string(nil), first...)
	for _, c := range conds {
		if c.render == nil {
			return "", fmt.Errorf("%w: zero Cond", ErrInvalidInput)
		}
		s, err := c.render(b, k)
		if err != nil {
			return "", err
		}
		parts = append(parts, "("+s+")")
	}
	return strings.Join(parts, " AND "), nil
}

type changeOp int

const (
	opSet changeOp = iota + 1
	opRemove
	opIncr
)

// Change is one modification of an UpdateItem: Set, Remove or Incr.
type Change struct {
	op   changeOp
	attr string
	v    any
	n    int64
}

// Set writes attr = v. For an attribute the model omits when empty, a zero v
// removes the attribute instead, so rows keep the shape the model marshals.
// Keys and revision cannot be set: the store manages them.
func Set(attr string, v any) Change { return Change{op: opSet, attr: attr, v: v} }

// Remove deletes attr.
func Remove(attr string) Change { return Change{op: opRemove, attr: attr} }

// Incr adds n (>= 1) to a numeric attr (an absent attr counts as 0). Only
// UpdateState takes it (UpdateRow refuses it). A caller that
// needs to confirm an own write should prefer Set with the computed value: Incr
// attributes cannot be verified when a lost response is detected.
func Incr(attr string, n int64) Change { return Change{op: opIncr, attr: attr, n: n} }

// compiled change: the update clause plus what the own-write check verifies.
type compiled struct {
	set    map[string]types.AttributeValue // attr -> value written
	remove map[string]bool                 // attr -> removed
	incr   map[string]int64                // attr -> delta
	expr   string
}

// compileChanges builds the UpdateExpression for the changes. When bumpRevision
// is true, revision is incremented in the same expression.
func compileChanges(b *builder, k rowKind, changes []Change, bumpRevision bool) (compiled, error) {
	c := compiled{set: map[string]types.AttributeValue{}, remove: map[string]bool{}, incr: map[string]int64{}}
	var sets, removes []string
	seen := map[string]bool{}
	add := func(ch Change) error {
		info, err := lookupAttr(k, ch.attr)
		if err != nil {
			return err
		}
		if info.managed {
			return fmt.Errorf("%w: %q is managed by the store and cannot be changed", ErrInvalidInput, ch.attr)
		}
		if seen[ch.attr] {
			return fmt.Errorf("%w: attribute %q is changed twice", ErrInvalidInput, ch.attr)
		}
		seen[ch.attr] = true
		switch ch.op {
		case opSet:
			if info.omitEmpty && isZero(ch.v) {
				removes = append(removes, b.name(ch.attr))
				c.remove[ch.attr] = true
				return nil
			}
			av, err := marshalValue(ch.v)
			if err != nil {
				return err
			}
			sets = append(sets, fmt.Sprintf("%s = %s", b.name(ch.attr), b.value(av)))
			c.set[ch.attr] = av
		case opRemove:
			removes = append(removes, b.name(ch.attr))
			c.remove[ch.attr] = true
		case opIncr:
			if ch.n < 1 {
				return fmt.Errorf("%w: Incr(%q) needs a delta >= 1, got %d (counters only move forward)", ErrInvalidInput, ch.attr, ch.n)
			}
			sets = append(sets, incrClause(b, ch.attr, ch.n))
			c.incr[ch.attr] = ch.n
		default:
			return fmt.Errorf("%w: zero Change", ErrInvalidInput)
		}
		return nil
	}
	for _, ch := range changes {
		if err := add(ch); err != nil {
			return compiled{}, err
		}
	}
	if bumpRevision {
		sets = append(sets, incrClause(b, attrRevision, 1))
	}
	if len(sets) == 0 && len(removes) == 0 {
		return compiled{}, fmt.Errorf("%w: an update needs at least one change", ErrInvalidInput)
	}
	var parts []string
	if len(sets) > 0 {
		parts = append(parts, "SET "+strings.Join(sets, ", "))
	}
	if len(removes) > 0 {
		parts = append(parts, "REMOVE "+strings.Join(removes, ", "))
	}
	c.expr = strings.Join(parts, " ")
	return c, nil
}

// incrClause is "#a = if_not_exists(#a, :zero) + :n": an absent counter is 0.
func incrClause(b *builder, attr string, n int64) string {
	zero := b.value(&types.AttributeValueMemberN{Value: "0"})
	delta := b.value(&types.AttributeValueMemberN{Value: fmt.Sprintf("%d", n)})
	a := b.name(attr)
	return fmt.Sprintf("%s = if_not_exists(%s, %s) + %s", a, a, zero, delta)
}

func marshalValue(v any) (types.AttributeValue, error) {
	if v == nil {
		return nil, fmt.Errorf("%w: nil value", ErrInvalidInput)
	}
	av, err := attributevalue.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal value: %v", ErrInvalidInput, err)
	}
	return av, nil
}

func isZero(v any) bool {
	if v == nil {
		return true
	}
	return reflect.ValueOf(v).IsZero()
}
