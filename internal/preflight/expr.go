package preflight

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/rhysd/actionlint"
)

// This file is a deliberately small evaluator for GitHub Actions expressions,
// enough to resolve runs-on. Instead of one value, evaluation yields the set
// of values an expression can take: contexts preflight cannot know (github.*,
// needs.*, inputs of a dispatch) become "unknown" values, and a logical
// operator over an unknown operand yields both branches. So
//
//	github.event.pull_request.head.repo.fork && 'ubuntu-latest' || 'lantern'
//
// evaluates to {'ubuntu-latest', 'lantern'}.

// maxValues caps the size of a value set so pathological expressions and
// matrices stay cheap; overflow collapses into one unknown value.
const maxValues = 64

const overflowReason = "too many combinations to evaluate"

type kind int

const (
	kNull kind = iota
	kBool
	kNum
	kStr
	kArr
	kObj
	kUnknown
)

// truth is a three-valued truthiness.
type truth int

const (
	truthUnknown truth = iota
	truthTrue
	truthFalse
)

type value struct {
	k   kind
	b   bool
	n   float64
	s   string
	arr []value
	obj map[string]value // keys lower-cased: property access is case-insensitive
	// open objects answer missing properties with unknown instead of null
	// (repository variables: the value may be an org or environment variable).
	open bool

	// For kUnknown: what we could not evaluate, and any known truthiness.
	why string
	t   truth
}

func vStr(s string) value               { return value{k: kStr, s: s} }
func vBool(b bool) value                { return value{k: kBool, b: b} }
func vUnknown(why string) value         { return value{k: kUnknown, why: why} }
func vObj(m map[string]value) value     { return value{k: kObj, obj: m} }
func vOpenObj(m map[string]value) value { return value{k: kObj, obj: m, open: true} }

func (v value) truthiness() truth {
	switch v.k {
	case kNull:
		return truthFalse
	case kBool:
		return boolTruth(v.b)
	case kNum:
		return boolTruth(v.n != 0 && !math.IsNaN(v.n))
	case kStr:
		return boolTruth(v.s != "")
	case kArr, kObj:
		return truthTrue
	default:
		return v.t
	}
}

func boolTruth(b bool) truth {
	if b {
		return truthTrue
	}
	return truthFalse
}

// withTruth returns an unknown value narrowed to a truthiness, e.g. the
// left operand of && on the path where it was falsy.
func (v value) withTruth(t truth) value {
	if v.k == kUnknown {
		v.t = t
	}
	return v
}

// str converts to a string the way GitHub does when interpolating.
func (v value) str() (string, bool) {
	switch v.k {
	case kNull:
		return "", true
	case kBool:
		return strconv.FormatBool(v.b), true
	case kNum:
		return strconv.FormatFloat(v.n, 'f', -1, 64), true
	case kStr:
		return v.s, true
	case kArr:
		return "Array", true
	case kObj:
		return "Object", true
	default:
		return "", false
	}
}

// key is a canonical encoding used to deduplicate value sets.
func (v value) key() string {
	switch v.k {
	case kNull:
		return "n"
	case kBool:
		return "b" + strconv.FormatBool(v.b)
	case kNum:
		return "d" + strconv.FormatFloat(v.n, 'g', -1, 64)
	case kStr:
		return "s" + strconv.Quote(v.s)
	case kArr:
		parts := make([]string, len(v.arr))
		for i, e := range v.arr {
			parts[i] = e.key()
		}
		return "[" + strings.Join(parts, ",") + "]"
	case kObj:
		keys := make([]string, 0, len(v.obj))
		for k := range v.obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = strconv.Quote(k) + ":" + v.obj[k].key()
		}
		return "{" + strings.Join(parts, ",") + "}"
	default:
		return fmt.Sprintf("?%d:%s", v.t, v.why)
	}
}

func fromJSONValue(x any) value {
	switch x := x.(type) {
	case nil:
		return value{k: kNull}
	case bool:
		return vBool(x)
	case float64:
		return value{k: kNum, n: x}
	case string:
		return vStr(x)
	case []any:
		arr := make([]value, len(x))
		for i, e := range x {
			arr[i] = fromJSONValue(e)
		}
		return value{k: kArr, arr: arr}
	case map[string]any:
		m := make(map[string]value, len(x))
		for k, e := range x {
			m[strings.ToLower(k)] = fromJSONValue(e)
		}
		return vObj(m)
	default:
		return vUnknown("unsupported JSON value")
	}
}

func fromYAMLValue(y actionlint.RawYAMLValue) value {
	switch y := y.(type) {
	case *actionlint.RawYAMLString:
		return vStr(y.Value)
	case *actionlint.RawYAMLArray:
		arr := make([]value, len(y.Elems))
		for i, e := range y.Elems {
			arr[i] = fromYAMLValue(e)
		}
		return value{k: kArr, arr: arr}
	case *actionlint.RawYAMLObject:
		m := make(map[string]value, len(y.Props))
		for k, e := range y.Props {
			m[strings.ToLower(k)] = fromYAMLValue(e)
		}
		return vObj(m)
	default:
		return vUnknown("unsupported YAML value")
	}
}

// valueSet is an ordered, deduplicated set of values.
type valueSet []value

func (s valueSet) add(vs ...value) valueSet {
	for _, v := range vs {
		k := v.key()
		dup := false
		for _, e := range s {
			if e.key() == k {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		if len(s) >= maxValues {
			// Collapse the overflow into a single unknown in the last slot.
			s[len(s)-1] = vUnknown(overflowReason)
			continue
		}
		s = append(s, v)
	}
	return s
}

// scope is what an expression may reference.
type scope struct {
	// vars is the vars context; nil means repository variables are unknown.
	vars *value
	// matrix is the current matrix combination; nil means no matrix.
	matrix *value
	// inputs of a called reusable workflow; nil means unknown.
	inputs *value
}

func (sc scope) root(name string) value {
	switch name {
	case "vars":
		if sc.vars != nil {
			return *sc.vars
		}
	case "matrix":
		if sc.matrix != nil {
			return *sc.matrix
		}
	case "inputs":
		if sc.inputs != nil {
			return *sc.inputs
		}
	}
	return vUnknown(name)
}

// evalExpr evaluates the expression inside ${{ }}.
func evalExpr(src string, sc scope) valueSet {
	node, err := actionlint.NewExprParser().Parse(actionlint.NewExprLexer(src + "}}"))
	if err != nil {
		return valueSet{vUnknown("unparsable expression: " + err.Message)}
	}
	return eval(node, sc)
}

func eval(n actionlint.ExprNode, sc scope) valueSet {
	switch n := n.(type) {
	case *actionlint.NullNode:
		return valueSet{{k: kNull}}
	case *actionlint.BoolNode:
		return valueSet{vBool(n.Value)}
	case *actionlint.IntNode:
		return valueSet{{k: kNum, n: float64(n.Value)}}
	case *actionlint.FloatNode:
		return valueSet{{k: kNum, n: n.Value}}
	case *actionlint.StringNode:
		return valueSet{vStr(n.Value)}
	case *actionlint.VariableNode:
		return valueSet{sc.root(n.Name)}
	case *actionlint.ObjectDerefNode:
		var out valueSet
		for _, r := range eval(n.Receiver, sc) {
			out = out.add(deref(r, n.Property))
		}
		return out
	case *actionlint.IndexAccessNode:
		var out valueSet
		for _, r := range eval(n.Operand, sc) {
			for _, i := range eval(n.Index, sc) {
				out = out.add(index(r, i))
			}
		}
		return out
	case *actionlint.ArrayDerefNode:
		return valueSet{vUnknown("object filter (.*)")}
	case *actionlint.NotOpNode:
		var out valueSet
		for _, v := range eval(n.Operand, sc) {
			switch v.truthiness() {
			case truthTrue:
				out = out.add(vBool(false))
			case truthFalse:
				out = out.add(vBool(true))
			default:
				out = out.add(vUnknown("!" + v.why))
			}
		}
		return out
	case *actionlint.LogicalOpNode:
		return evalLogical(n, sc)
	case *actionlint.CompareOpNode:
		var out valueSet
		for _, l := range eval(n.Left, sc) {
			for _, r := range eval(n.Right, sc) {
				out = out.add(compare(n.Kind, l, r))
			}
		}
		return out
	case *actionlint.FuncCallNode:
		return evalCall(n, sc)
	default:
		return valueSet{vUnknown("unsupported expression")}
	}
}

func evalLogical(n *actionlint.LogicalOpNode, sc scope) valueSet {
	var out valueSet
	var right valueSet
	rhs := func() valueSet {
		if right == nil {
			right = eval(n.Right, sc)
		}
		return right
	}
	for _, l := range eval(n.Left, sc) {
		t := l.truthiness()
		if n.Kind == actionlint.LogicalOpNodeKindAnd {
			// a && b is a when a is falsy, else b.
			if t != truthFalse {
				out = out.add(rhs()...)
			}
			if t != truthTrue {
				out = out.add(l.withTruth(truthFalse))
			}
		} else {
			// a || b is a when a is truthy, else b.
			if t != truthFalse {
				out = out.add(l.withTruth(truthTrue))
			}
			if t != truthTrue {
				out = out.add(rhs()...)
			}
		}
	}
	return out
}

func deref(r value, prop string) value {
	switch r.k {
	case kObj:
		if v, ok := r.obj[prop]; ok {
			return v
		}
		if r.open {
			if r.why != "" {
				return vUnknown(r.why + "." + prop)
			}
			return vUnknown(prop)
		}
		return value{k: kNull}
	case kUnknown:
		return vUnknown(r.why + "." + prop)
	default:
		return value{k: kNull}
	}
}

func index(r, i value) value {
	if r.k == kUnknown {
		return vUnknown(r.why + "[...]")
	}
	if i.k == kUnknown {
		return vUnknown(i.why)
	}
	switch r.k {
	case kArr:
		if i.k == kNum && i.n >= 0 && int(i.n) < len(r.arr) {
			return r.arr[int(i.n)]
		}
	case kObj:
		if s, ok := i.str(); ok {
			return deref(r, strings.ToLower(s))
		}
	}
	return value{k: kNull}
}

func toNumber(v value) float64 {
	switch v.k {
	case kNull:
		return 0
	case kBool:
		if v.b {
			return 1
		}
		return 0
	case kNum:
		return v.n
	case kStr:
		s := strings.TrimSpace(v.s)
		if s == "" {
			return 0
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return math.NaN()
		}
		return f
	default:
		return math.NaN()
	}
}

// compare implements GitHub's loose comparison: strings compare
// case-insensitively, mixed primitive types coerce to numbers.
func compare(op actionlint.CompareOpNodeKind, l, r value) value {
	if l.k == kUnknown || r.k == kUnknown {
		why := l.why
		if why == "" {
			why = r.why
		}
		return vUnknown(why)
	}
	if l.k == kStr && r.k == kStr {
		a, b := strings.ToLower(l.s), strings.ToLower(r.s)
		switch op {
		case actionlint.CompareOpNodeKindEq:
			return vBool(a == b)
		case actionlint.CompareOpNodeKindNotEq:
			return vBool(a != b)
		case actionlint.CompareOpNodeKindLess:
			return vBool(a < b)
		case actionlint.CompareOpNodeKindLessEq:
			return vBool(a <= b)
		case actionlint.CompareOpNodeKindGreater:
			return vBool(a > b)
		case actionlint.CompareOpNodeKindGreaterEq:
			return vBool(a >= b)
		}
	}
	if l.k == kArr || l.k == kObj || r.k == kArr || r.k == kObj {
		// Objects and arrays are equal only by identity; we treat equal
		// encodings as identical, which is good enough for runs-on.
		eq := l.key() == r.key()
		switch op {
		case actionlint.CompareOpNodeKindEq:
			return vBool(eq)
		case actionlint.CompareOpNodeKindNotEq:
			return vBool(!eq)
		}
		return vBool(false)
	}
	a, b := toNumber(l), toNumber(r)
	switch op {
	case actionlint.CompareOpNodeKindEq:
		return vBool(a == b)
	case actionlint.CompareOpNodeKindNotEq:
		return vBool(a != b)
	case actionlint.CompareOpNodeKindLess:
		return vBool(a < b)
	case actionlint.CompareOpNodeKindLessEq:
		return vBool(a <= b)
	case actionlint.CompareOpNodeKindGreater:
		return vBool(a > b)
	case actionlint.CompareOpNodeKindGreaterEq:
		return vBool(a >= b)
	}
	return vUnknown("comparison")
}

func evalCall(n *actionlint.FuncCallNode, sc scope) valueSet {
	args := make([]valueSet, len(n.Args))
	for i, a := range n.Args {
		args[i] = eval(a, sc)
	}
	var out valueSet
	for _, combo := range product(args) {
		out = out.add(call(n.Callee, combo))
	}
	if out == nil {
		out = valueSet{vUnknown(n.Callee + "()")}
	}
	return out
}

// product enumerates every combination of one value per argument.
func product(sets []valueSet) [][]value {
	combos := [][]value{{}}
	for _, s := range sets {
		var next [][]value
		for _, c := range combos {
			for _, v := range s {
				nc := append(append([]value(nil), c...), v)
				next = append(next, nc)
				if len(next) >= maxValues {
					break
				}
			}
		}
		combos = next
	}
	return combos
}

func call(name string, args []value) value {
	for _, a := range args {
		if a.k == kUnknown {
			return vUnknown(name + "(" + a.why + ")")
		}
	}
	fn := strings.ToLower(name)
	switch fn {
	case "fromjson":
		if len(args) != 1 {
			break
		}
		s, _ := args[0].str()
		var x any
		if err := json.Unmarshal([]byte(s), &x); err != nil {
			return vUnknown("fromJSON of invalid JSON " + strconv.Quote(s))
		}
		return fromJSONValue(x)
	case "tojson":
		if len(args) == 1 {
			b, err := json.Marshal(toGo(args[0]))
			if err == nil {
				return vStr(string(b))
			}
		}
	case "format":
		if len(args) >= 1 {
			return formatCall(args)
		}
	case "contains", "startswith", "endswith":
		if len(args) != 2 {
			break
		}
		if fn == "contains" && args[0].k == kArr {
			needle := args[1]
			for _, e := range args[0].arr {
				if compare(actionlint.CompareOpNodeKindEq, e, needle).b {
					return vBool(true)
				}
			}
			return vBool(false)
		}
		a, _ := args[0].str()
		b, _ := args[1].str()
		a, b = strings.ToLower(a), strings.ToLower(b)
		switch fn {
		case "contains":
			return vBool(strings.Contains(a, b))
		case "startswith":
			return vBool(strings.HasPrefix(a, b))
		default:
			return vBool(strings.HasSuffix(a, b))
		}
	case "join":
		if len(args) < 1 || len(args) > 2 {
			break
		}
		sep := ","
		if len(args) == 2 {
			sep, _ = args[1].str()
		}
		if args[0].k != kArr {
			s, _ := args[0].str()
			return vStr(s)
		}
		parts := make([]string, len(args[0].arr))
		for i, e := range args[0].arr {
			parts[i], _ = e.str()
		}
		return vStr(strings.Join(parts, sep))
	}
	return vUnknown(name + "()")
}

func formatCall(args []value) value {
	f, _ := args[0].str()
	var b strings.Builder
	for i := 0; i < len(f); i++ {
		switch {
		case strings.HasPrefix(f[i:], "{{"):
			b.WriteByte('{')
			i++
		case strings.HasPrefix(f[i:], "}}"):
			b.WriteByte('}')
			i++
		case f[i] == '{':
			end := strings.IndexByte(f[i:], '}')
			if end < 0 {
				return vUnknown("format() with invalid format string")
			}
			n, err := strconv.Atoi(f[i+1 : i+end])
			if err != nil || n+1 >= len(args) {
				return vUnknown("format() with invalid placeholder")
			}
			s, _ := args[n+1].str()
			b.WriteString(s)
			i += end
		default:
			b.WriteByte(f[i])
		}
	}
	return vStr(b.String())
}

func toGo(v value) any {
	switch v.k {
	case kBool:
		return v.b
	case kNum:
		return v.n
	case kStr:
		return v.s
	case kArr:
		out := make([]any, len(v.arr))
		for i, e := range v.arr {
			out[i] = toGo(e)
		}
		return out
	case kObj:
		out := make(map[string]any, len(v.obj))
		for k, e := range v.obj {
			out[k] = toGo(e)
		}
		return out
	default:
		return nil
	}
}

// evalTemplate evaluates a YAML string that may contain ${{ }} placeholders.
// A string that is exactly one placeholder keeps the expression's type
// (so runs-on: ${{ fromJSON(...) }} can yield an array); otherwise the
// pieces are interpolated as strings.
func evalTemplate(s string, sc scope) valueSet {
	type piece struct {
		lit  string
		expr valueSet
	}
	var pieces []piece
	rest := s
	for {
		i := strings.Index(rest, "${{")
		if i < 0 {
			pieces = append(pieces, piece{lit: rest})
			break
		}
		pieces = append(pieces, piece{lit: rest[:i]})
		src := rest[i+3:]
		lexer := actionlint.NewExprLexer(src)
		node, err := actionlint.NewExprParser().Parse(lexer)
		if err != nil {
			return valueSet{vUnknown("unparsable expression in " + strconv.Quote(s))}
		}
		pieces = append(pieces, piece{expr: eval(node, sc)})
		off := lexer.Offset()
		if off > len(src) {
			off = len(src)
		}
		rest = src[off:]
	}

	var exprs []valueSet
	onlyExpr := true
	for _, p := range pieces {
		if p.expr != nil {
			exprs = append(exprs, p.expr)
		} else if strings.TrimSpace(p.lit) != "" {
			onlyExpr = false
		}
	}
	if len(exprs) == 0 {
		return valueSet{vStr(s)}
	}
	if onlyExpr && len(exprs) == 1 {
		return exprs[0]
	}
	var out valueSet
	for _, combo := range product(exprs) {
		var b strings.Builder
		ei := 0
		var unknown *value
		for _, p := range pieces {
			if p.expr == nil {
				b.WriteString(p.lit)
				continue
			}
			v := combo[ei]
			ei++
			str, ok := v.str()
			if !ok {
				unknown = &v
				break
			}
			b.WriteString(str)
		}
		if unknown != nil {
			out = out.add(vUnknown(unknown.why))
			continue
		}
		out = out.add(vStr(b.String()))
	}
	return out
}
