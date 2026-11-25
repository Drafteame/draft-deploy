package fault

import (
	"bytes"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/smithy-go"
)

type attrs = map[string]types.AttributeValue

// errMissingSource marks an update that reads an attribute the item lacks. It
// only matters if the condition passes, so callers evaluate the condition first.
var errMissingSource = validation("the provided expression refers to an attribute that does not exist in the item")

func validation(format string, a ...any) error {
	return &smithy.GenericAPIError{Code: "ValidationException", Message: fmt.Sprintf(format, a...), Fault: smithy.FaultClient}
}

// exprEnv is what an expression can refer to: placeholders and the item.
type exprEnv struct {
	names  map[string]string
	values attrs
	item   attrs // may be nil (item does not exist)
}

func tokenize(src string) ([]string, error) {
	var toks []string
	rs := []rune(src)
	for i := 0; i < len(rs); {
		r := rs[i]
		switch {
		case unicode.IsSpace(r):
			i++
		case strings.ContainsRune("(),.+-=", r):
			toks = append(toks, string(r))
			i++
		case r == '<' || r == '>':
			if i+1 < len(rs) && (rs[i+1] == '=' || (r == '<' && rs[i+1] == '>')) {
				toks = append(toks, string(rs[i:i+2]))
				i += 2
			} else {
				toks = append(toks, string(r))
				i++
			}
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '#' || r == ':':
			j := i + 1
			for j < len(rs) && (unicode.IsLetter(rs[j]) || unicode.IsDigit(rs[j]) || rs[j] == '_') {
				j++
			}
			toks = append(toks, string(rs[i:j]))
			i = j
		default:
			return nil, validation("unsupported character %q in expression %q", r, src)
		}
	}
	return toks, nil
}

type parser struct {
	toks    []string
	pos     int
	env     *exprEnv
	touched [][]string // paths written by an update expression
}

// touch records a written path and rejects overlaps (equal, or one a prefix of the other).
func (p *parser) touch(path []string) error {
	for _, t := range p.touched {
		n := min(len(t), len(path))
		if slices.Equal(t[:n], path[:n]) {
			return validation("invalid UpdateExpression: two document paths overlap with each other: %v and %v", t, path)
		}
	}
	p.touched = append(p.touched, path)
	return nil
}

func newParser(src string, env *exprEnv) (*parser, error) {
	toks, err := tokenize(src)
	if err != nil {
		return nil, err
	}
	return &parser{toks: toks, env: env}, nil
}

func (p *parser) peek() string {
	if p.pos < len(p.toks) {
		return p.toks[p.pos]
	}
	return ""
}

func (p *parser) peekIs(kw string) bool { return strings.EqualFold(p.peek(), kw) }

func (p *parser) next() string {
	t := p.peek()
	p.pos++
	return t
}

func (p *parser) accept(kw string) bool {
	if p.peekIs(kw) {
		p.pos++
		return true
	}
	return false
}

func (p *parser) expect(kw string) error {
	if !p.accept(kw) {
		return validation("expected %q, found %q", kw, p.peek())
	}
	return nil
}

func (p *parser) done() error {
	if p.pos < len(p.toks) {
		return validation("unexpected token %q", p.peek())
	}
	return nil
}

// evalCondition evaluates a ConditionExpression, FilterExpression or
// KeyConditionExpression against env.item. An empty expression is true.
func evalCondition(src string, env *exprEnv) (bool, error) {
	if strings.TrimSpace(src) == "" {
		return true, nil
	}
	p, err := newParser(src, env)
	if err != nil {
		return false, err
	}
	ok, err := p.or()
	if err != nil {
		return false, err
	}
	return ok, p.done()
}

func (p *parser) or() (bool, error) {
	res, err := p.and()
	if err != nil {
		return false, err
	}
	for p.accept("OR") {
		r, err := p.and()
		if err != nil {
			return false, err
		}
		res = res || r
	}
	return res, nil
}

func (p *parser) and() (bool, error) {
	res, err := p.not()
	if err != nil {
		return false, err
	}
	for p.accept("AND") {
		r, err := p.not()
		if err != nil {
			return false, err
		}
		res = res && r
	}
	return res, nil
}

func (p *parser) not() (bool, error) {
	if p.accept("NOT") {
		r, err := p.not()
		return !r, err
	}
	return p.primary()
}

var boolFuncs = map[string]bool{"attribute_exists": true, "attribute_not_exists": true, "begins_with": true, "contains": true}

func (p *parser) primary() (bool, error) {
	if p.accept("(") {
		r, err := p.or()
		if err != nil {
			return false, err
		}
		return r, p.expect(")")
	}
	if name := strings.ToLower(p.peek()); boolFuncs[name] && p.pos+1 < len(p.toks) && p.toks[p.pos+1] == "(" {
		p.pos += 2
		return p.boolFunc(name)
	}
	left, lok, err := p.operand()
	if err != nil {
		return false, err
	}
	switch op := p.next(); strings.ToUpper(op) {
	case "BETWEEN":
		lo, look, err := p.operand()
		if err != nil {
			return false, err
		}
		if err := p.expect("AND"); err != nil {
			return false, err
		}
		hi, hiok, err := p.operand()
		if err != nil {
			return false, err
		}
		if c, ok := compare(lo, hi); look && hiok && ok && c > 0 {
			return false, validation("invalid ConditionExpression: BETWEEN lower bound is greater than upper bound")
		}
		if !lok || !look || !hiok {
			return false, nil
		}
		c1, ok1 := compare(left, lo)
		c2, ok2 := compare(left, hi)
		return ok1 && ok2 && c1 >= 0 && c2 <= 0, nil
	case "IN":
		if err := p.expect("("); err != nil {
			return false, err
		}
		found := false
		for {
			v, vok, err := p.operand()
			if err != nil {
				return false, err
			}
			if lok && vok && equal(left, v) {
				found = true
			}
			if !p.accept(",") {
				break
			}
		}
		return found, p.expect(")")
	case "=", "<>", "<", "<=", ">", ">=":
		right, rok, err := p.operand()
		if err != nil {
			return false, err
		}
		return cmpOp(op, left, lok, right, rok), nil
	default:
		return false, validation("unexpected token %q in condition", op)
	}
}

func cmpOp(op string, l types.AttributeValue, lok bool, r types.AttributeValue, rok bool) bool {
	if !lok || !rok {
		return op == "<>"
	}
	switch op {
	case "=":
		return equal(l, r)
	case "<>":
		return !equal(l, r)
	}
	c, ok := compare(l, r)
	if !ok {
		return false
	}
	switch op {
	case "<":
		return c < 0
	case "<=":
		return c <= 0
	case ">":
		return c > 0
	default:
		return c >= 0
	}
}

func (p *parser) boolFunc(name string) (bool, error) {
	switch name {
	case "attribute_exists", "attribute_not_exists":
		path, err := p.path()
		if err != nil {
			return false, err
		}
		if err := p.expect(")"); err != nil {
			return false, err
		}
		_, ok := lookup(p.env.item, path)
		return ok == (name == "attribute_exists"), nil
	default: // begins_with, contains
		a, aok, err := p.operand()
		if err != nil {
			return false, err
		}
		if err := p.expect(","); err != nil {
			return false, err
		}
		b, bok, err := p.operand()
		if err != nil {
			return false, err
		}
		if err := p.expect(")"); err != nil {
			return false, err
		}
		return aok && bok && strFunc(name, a, b), nil
	}
}

func strFunc(name string, a, b types.AttributeValue) bool {
	as, aok := a.(*types.AttributeValueMemberS)
	bs, bok := b.(*types.AttributeValueMemberS)
	if aok && bok {
		if name == "begins_with" {
			return strings.HasPrefix(as.Value, bs.Value)
		}
		return strings.Contains(as.Value, bs.Value)
	}
	if name == "contains" {
		if k, ok := elementKey(a, b); ok {
			return slices.Contains(setKeys(a), k)
		}
		if l, ok := a.(*types.AttributeValueMemberL); ok {
			for _, e := range l.Value {
				if equal(e, b) {
					return true
				}
			}
		}
	}
	return false
}

// path parses an attribute path (#name or name, with optional .nested parts).
func (p *parser) path() ([]string, error) {
	var out []string
	for {
		t := p.next()
		if t == "" || strings.ContainsAny(t[:1], "(),.+-=<>:") {
			return nil, validation("expected attribute name, found %q", t)
		}
		if strings.HasPrefix(t, "#") {
			resolved, ok := p.env.names[t]
			if !ok {
				return nil, validation("expression attribute name %s is not defined", t)
			}
			t = resolved
		} else if isReserved(t) {
			return nil, validation("invalid expression: attribute name is a reserved keyword; reserved keyword: %s", t)
		}
		out = append(out, t)
		if p.peek() == "[" {
			return nil, validation("list index paths are not supported by the fake")
		}
		if !p.accept(".") {
			return out, nil
		}
	}
}

// operand parses a value placeholder, an attribute path or size(path). The bool
// is false when a path points at an attribute that does not exist.
func (p *parser) operand() (types.AttributeValue, bool, error) {
	t := p.peek()
	switch {
	case strings.HasPrefix(t, ":"):
		p.pos++
		v, ok := p.env.values[t]
		if !ok {
			return nil, false, validation("expression attribute value %s is not defined", t)
		}
		return v, true, nil
	case strings.EqualFold(t, "size") && p.pos+1 < len(p.toks) && p.toks[p.pos+1] == "(":
		p.pos += 2
		path, err := p.path()
		if err != nil {
			return nil, false, err
		}
		if err := p.expect(")"); err != nil {
			return nil, false, err
		}
		v, ok := lookup(p.env.item, path)
		if !ok {
			return nil, false, nil
		}
		switch v.(type) {
		case *types.AttributeValueMemberN, *types.AttributeValueMemberBOOL, *types.AttributeValueMemberNULL:
			return nil, false, validation("invalid ConditionExpression: the function is not defined for operand type of %s", path[len(path)-1])
		}
		return &types.AttributeValueMemberN{Value: fmt.Sprint(size(v))}, true, nil
	case p.pos+1 < len(p.toks) && p.toks[p.pos+1] == "(":
		return nil, false, validation("function %q is not supported by the fake", t)
	}
	path, err := p.path()
	if err != nil {
		return nil, false, err
	}
	v, ok := lookup(p.env.item, path)
	return v, ok, nil
}

func size(v types.AttributeValue) int {
	switch x := v.(type) {
	case *types.AttributeValueMemberS:
		return len(x.Value)
	case *types.AttributeValueMemberB:
		return len(x.Value)
	case *types.AttributeValueMemberL:
		return len(x.Value)
	case *types.AttributeValueMemberM:
		return len(x.Value)
	case *types.AttributeValueMemberSS:
		return len(x.Value)
	case *types.AttributeValueMemberNS:
		return len(x.Value)
	case *types.AttributeValueMemberBS:
		return len(x.Value)
	}
	return 0
}

func lookup(item attrs, path []string) (types.AttributeValue, bool) {
	var cur types.AttributeValue
	m := item
	for i, part := range path {
		v, ok := m[part]
		if !ok {
			return nil, false
		}
		cur = v
		if i == len(path)-1 {
			break
		}
		mm, ok := v.(*types.AttributeValueMemberM)
		if !ok {
			return nil, false
		}
		m = mm.Value
	}
	return cur, cur != nil
}

func rat(v types.AttributeValue) (*big.Rat, bool) {
	n, ok := v.(*types.AttributeValueMemberN)
	if !ok {
		return nil, false
	}
	r, ok := new(big.Rat).SetString(n.Value)
	return r, ok
}

func equal(a, b types.AttributeValue) bool {
	switch x := a.(type) {
	case *types.AttributeValueMemberN:
		ra, _ := rat(x)
		rb, ok := rat(b)
		return ok && ra != nil && ra.Cmp(rb) == 0
	case *types.AttributeValueMemberSS, *types.AttributeValueMemberNS, *types.AttributeValueMemberBS:
		if fmt.Sprintf("%T", a) != fmt.Sprintf("%T", b) {
			return false
		}
		return reflect.DeepEqual(setKeys(a), setKeys(b))
	case *types.AttributeValueMemberL:
		y, ok := b.(*types.AttributeValueMemberL)
		if !ok || len(x.Value) != len(y.Value) {
			return false
		}
		for i := range x.Value {
			if !equal(x.Value[i], y.Value[i]) {
				return false
			}
		}
		return true
	case *types.AttributeValueMemberM:
		y, ok := b.(*types.AttributeValueMemberM)
		if !ok || len(x.Value) != len(y.Value) {
			return false
		}
		for k, v := range x.Value {
			w, ok := y.Value[k]
			if !ok || !equal(v, w) {
				return false
			}
		}
		return true
	}
	return reflect.DeepEqual(a, b)
}

// compare orders two values of the same scalar type (S, N or B).
func compare(a, b types.AttributeValue) (int, bool) {
	switch x := a.(type) {
	case *types.AttributeValueMemberN:
		ra, ok1 := rat(x)
		rb, ok2 := rat(b)
		if ok1 && ok2 {
			return ra.Cmp(rb), true
		}
	case *types.AttributeValueMemberS:
		if y, ok := b.(*types.AttributeValueMemberS); ok {
			return strings.Compare(x.Value, y.Value), true
		}
	case *types.AttributeValueMemberB:
		if y, ok := b.(*types.AttributeValueMemberB); ok {
			return bytes.Compare(x.Value, y.Value), true
		}
	}
	return 0, false
}

func cloneValue(v types.AttributeValue) types.AttributeValue {
	switch x := v.(type) {
	case *types.AttributeValueMemberM:
		return &types.AttributeValueMemberM{Value: cloneItem(x.Value)}
	case *types.AttributeValueMemberL:
		l := make([]types.AttributeValue, len(x.Value))
		for i, e := range x.Value {
			l[i] = cloneValue(e)
		}
		return &types.AttributeValueMemberL{Value: l}
	case *types.AttributeValueMemberB:
		return &types.AttributeValueMemberB{Value: bytes.Clone(x.Value)}
	case *types.AttributeValueMemberBS:
		bs := make([][]byte, len(x.Value))
		for i, b := range x.Value {
			bs[i] = bytes.Clone(b)
		}
		return &types.AttributeValueMemberBS{Value: bs}
	case *types.AttributeValueMemberSS:
		return &types.AttributeValueMemberSS{Value: append([]string(nil), x.Value...)}
	case *types.AttributeValueMemberNS:
		return &types.AttributeValueMemberNS{Value: append([]string(nil), x.Value...)}
	default: // S, N, BOOL, NULL are immutable once built
		return v
	}
}

func cloneItem(it attrs) attrs {
	if it == nil {
		return nil
	}
	out := make(attrs, len(it))
	for k, v := range it {
		out[k] = cloneValue(v)
	}
	return out
}

// applyUpdate applies an UpdateExpression (SET, REMOVE, ADD for numbers) to a
// copy of env.item and returns the new item. DELETE is rejected.
func applyUpdate(src string, env *exprEnv) (attrs, error) {
	out := cloneItem(env.item)
	if out == nil {
		out = attrs{}
	}
	p, err := newParser(src, env)
	if err != nil {
		return nil, err
	}
	for p.pos < len(p.toks) {
		clause := strings.ToUpper(p.next())
		for {
			if err := p.updateAction(clause, out); err != nil {
				return nil, err
			}
			if !p.accept(",") {
				break
			}
		}
	}
	return out, nil
}

func (p *parser) updateAction(clause string, out attrs) error {
	switch clause {
	case "SET":
		path, err := p.path()
		if err != nil {
			return err
		}
		if err := p.touch(path); err != nil {
			return err
		}
		if err := p.expect("="); err != nil {
			return err
		}
		v, err := p.setValue()
		if err != nil {
			return err
		}
		return setPath(out, path, v)
	case "REMOVE":
		path, err := p.path()
		if err != nil {
			return err
		}
		if err := p.touch(path); err != nil {
			return err
		}
		m, ok := parentMap(out, path)
		if ok {
			delete(m, path[len(path)-1])
		}
		return nil
	case "ADD":
		path, err := p.path()
		if err != nil {
			return err
		}
		if err := p.touch(path); err != nil {
			return err
		}
		v, ok, err := p.operand()
		if err != nil {
			return err
		}
		add, isNum := rat(v)
		if !ok || !isNum {
			return validation("the fake supports ADD only for numbers")
		}
		cur := new(big.Rat)
		if c, found := lookup(out, path); found {
			if cur, isNum = rat(c); !isNum {
				return validation("ADD on a non-number attribute")
			}
		}
		return setPath(out, path, numValue(new(big.Rat).Add(cur, add)))
	default:
		return validation("update clause %q is not supported by the fake", clause)
	}
}

func numValue(r *big.Rat) types.AttributeValue {
	s := r.FloatString(10)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return &types.AttributeValueMemberN{Value: s}
}

func (p *parser) setValue() (types.AttributeValue, error) {
	left, err := p.setTerm()
	if err != nil {
		return nil, err
	}
	if p.peek() != "+" && p.peek() != "-" {
		return left, nil
	}
	op := p.next()
	right, err := p.setTerm()
	if err != nil {
		return nil, err
	}
	a, ok1 := rat(left)
	b, ok2 := rat(right)
	if !ok1 || !ok2 {
		return nil, validation("arithmetic needs numbers")
	}
	if op == "+" {
		return numValue(new(big.Rat).Add(a, b)), nil
	}
	return numValue(new(big.Rat).Sub(a, b)), nil
}

func (p *parser) setTerm() (types.AttributeValue, error) {
	switch strings.ToLower(p.peek()) {
	case "if_not_exists":
		p.pos++
		if err := p.expect("("); err != nil {
			return nil, err
		}
		path, err := p.path()
		if err != nil {
			return nil, err
		}
		if err := p.expect(","); err != nil {
			return nil, err
		}
		def, err := p.setTerm()
		if err != nil {
			return nil, err
		}
		if err := p.expect(")"); err != nil {
			return nil, err
		}
		if v, ok := lookup(p.env.item, path); ok {
			return v, nil
		}
		return def, nil
	case "list_append":
		p.pos++
		if err := p.expect("("); err != nil {
			return nil, err
		}
		a, err := p.setTerm()
		if err != nil {
			return nil, err
		}
		if err := p.expect(","); err != nil {
			return nil, err
		}
		b, err := p.setTerm()
		if err != nil {
			return nil, err
		}
		if err := p.expect(")"); err != nil {
			return nil, err
		}
		la, ok1 := a.(*types.AttributeValueMemberL)
		lb, ok2 := b.(*types.AttributeValueMemberL)
		if !ok1 || !ok2 {
			return nil, validation("list_append needs lists")
		}
		return &types.AttributeValueMemberL{Value: append(append([]types.AttributeValue{}, la.Value...), lb.Value...)}, nil
	}
	v, ok, err := p.operand()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errMissingSource
	}
	return v, nil
}

func parentMap(it attrs, path []string) (attrs, bool) {
	m := it
	for _, part := range path[:len(path)-1] {
		mm, ok := m[part].(*types.AttributeValueMemberM)
		if !ok {
			return nil, false
		}
		m = mm.Value
	}
	return m, true
}

func setPath(it attrs, path []string, v types.AttributeValue) error {
	m, ok := parentMap(it, path)
	if !ok {
		return validation("the document path provided in the update expression is invalid for update")
	}
	m[path[len(path)-1]] = cloneValue(v)
	return nil
}
