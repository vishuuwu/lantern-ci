package preflight

import (
	"sort"
	"strings"

	"github.com/rhysd/actionlint"
)

// maxMatrixCombos bounds matrix expansion; GitHub itself allows 256.
const maxMatrixCombos = 256

// target is one runner selection a job can end up with.
type target struct {
	labels []string // as written, deduplicated
	group  string
	// unresolved explains why the selection could not be evaluated.
	unresolved string
}

func (t target) key() string {
	if t.unresolved != "" {
		return "?" + t.unresolved
	}
	ls := make([]string, len(t.labels))
	for i, l := range t.labels {
		ls[i] = strings.ToLower(l)
	}
	sort.Strings(ls)
	return strings.ToLower(t.group) + "|" + strings.Join(ls, ",")
}

func addTarget(ts []target, t target) []target {
	for _, e := range ts {
		if e.key() == t.key() {
			return ts
		}
	}
	return append(ts, t)
}

// matrixCombos expands a job's strategy.matrix into the combinations GitHub
// would run. It returns nil when the job has no matrix. Combinations that
// cannot be known statically are unknown values.
func matrixCombos(st *actionlint.Strategy, sc scope) []value {
	if st == nil || st.Matrix == nil {
		return nil
	}
	m := st.Matrix
	if m.Expression != nil {
		// matrix: ${{ fromJSON(...) }}; usable only if it evaluates statically.
		var out []value
		for _, v := range evalTemplate(m.Expression.Value, sc) {
			if v.k == kObj {
				out = append(out, expandMatrixObject(v)...)
			} else {
				out = append(out, vUnknown("matrix from "+exprWhy(v, m.Expression.Value)))
			}
		}
		return out
	}

	keys := make([]string, 0, len(m.Rows))
	for k := range m.Rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make(map[string][]value, len(keys))
	for _, k := range keys {
		row := m.Rows[k]
		if row.Expression != nil {
			for _, v := range evalTemplate(row.Expression.Value, sc) {
				if v.k == kArr {
					rows[k] = append(rows[k], v.arr...)
				} else {
					rows[k] = append(rows[k], vUnknown("matrix."+k+" from "+exprWhy(v, row.Expression.Value)))
				}
			}
			continue
		}
		for _, y := range row.Values {
			rows[k] = append(rows[k], fromYAMLValue(y))
		}
	}

	var include, exclude []map[string]value
	var dynamic []value
	collect := func(cs *actionlint.MatrixCombinations, into *[]map[string]value, what string) {
		if cs == nil {
			return
		}
		if cs.Expression != nil {
			dynamic = append(dynamic, vUnknown("matrix."+what+" from "+cs.Expression.Value))
			return
		}
		for _, c := range cs.Combinations {
			if c.Expression != nil {
				dynamic = append(dynamic, vUnknown("matrix."+what+" from "+c.Expression.Value))
				continue
			}
			a := make(map[string]value, len(c.Assigns))
			for k, as := range c.Assigns {
				a[strings.ToLower(k)] = fromYAMLValue(as.Value)
			}
			*into = append(*into, a)
		}
	}
	collect(m.Include, &include, "include")
	collect(m.Exclude, &exclude, "exclude")

	combos := expandRows(keys, rows)
	combos = applyExclude(combos, exclude)
	combos = applyInclude(combos, include, rows)

	out := make([]value, 0, len(combos)+len(dynamic))
	for _, c := range combos {
		out = append(out, vObj(c))
	}
	return append(out, dynamic...)
}

func exprWhy(v value, src string) string {
	if v.k == kUnknown && v.why != "" {
		return v.why
	}
	return src
}

// expandMatrixObject expands a matrix given as one evaluated object.
func expandMatrixObject(v value) []value {
	var keys []string
	rows := map[string][]value{}
	var include, exclude []map[string]value
	toMaps := func(x value) []map[string]value {
		var out []map[string]value
		if x.k == kArr {
			for _, e := range x.arr {
				if e.k == kObj {
					out = append(out, e.obj)
				}
			}
		}
		return out
	}
	for k, x := range v.obj {
		switch k {
		case "include":
			include = toMaps(x)
		case "exclude":
			exclude = toMaps(x)
		default:
			keys = append(keys, k)
			if x.k == kArr {
				rows[k] = x.arr
			} else {
				rows[k] = []value{x}
			}
		}
	}
	sort.Strings(keys)
	combos := applyInclude(applyExclude(expandRows(keys, rows), exclude), include, rows)
	out := make([]value, len(combos))
	for i, c := range combos {
		out[i] = vObj(c)
	}
	return out
}

func expandRows(keys []string, rows map[string][]value) []map[string]value {
	if len(keys) == 0 {
		return nil
	}
	combos := []map[string]value{{}}
	for _, k := range keys {
		var next []map[string]value
		for _, c := range combos {
			for _, v := range rows[k] {
				n := make(map[string]value, len(c)+1)
				for ck, cv := range c {
					n[ck] = cv
				}
				n[k] = v
				next = append(next, n)
				if len(next) >= maxMatrixCombos {
					break
				}
			}
		}
		combos = next
	}
	return combos
}

// matches reports whether every key of partial is present in c with an
// equal value.
func matches(c, partial map[string]value) bool {
	for k, v := range partial {
		cv, ok := c[k]
		if !ok || cv.key() != v.key() {
			return false
		}
	}
	return true
}

func applyExclude(combos, exclude []map[string]value) []map[string]value {
	if len(exclude) == 0 {
		return combos
	}
	var out []map[string]value
	for _, c := range combos {
		drop := false
		for _, e := range exclude {
			if matches(c, e) {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, c)
		}
	}
	return out
}

// applyInclude follows GitHub's rules: an include entry is merged into every
// original combination it does not contradict on an original matrix key;
// an entry that merges into none becomes a new combination.
func applyInclude(combos, include []map[string]value, rows map[string][]value) []map[string]value {
	for _, inc := range include {
		merged := false
		for _, c := range combos {
			ok := true
			for k, v := range inc {
				if _, original := rows[k]; original {
					if cv, has := c[k]; has && cv.key() != v.key() {
						ok = false
						break
					}
				}
			}
			if !ok {
				continue
			}
			for k, v := range inc {
				if _, original := rows[k]; !original {
					c[k] = v
				}
			}
			merged = true
		}
		if !merged && len(combos) < maxMatrixCombos {
			n := make(map[string]value, len(inc))
			for k, v := range inc {
				n[k] = v
			}
			combos = append(combos, n)
		}
	}
	return combos
}

// resolveRunsOn evaluates a job's runs-on in one scope.
func resolveRunsOn(r *actionlint.Runner, sc scope) []target {
	if r == nil {
		return []target{{unresolved: "the job has no runs-on"}}
	}
	var groups valueSet
	if r.Group != nil {
		groups = evalTemplate(r.Group.Value, sc)
	} else {
		groups = valueSet{vStr("")}
	}

	var out []target
	for _, g := range groups {
		if g.k == kUnknown {
			out = addTarget(out, target{unresolved: g.why})
			continue
		}
		group, _ := g.str()
		if r.LabelsExpr != nil {
			for _, v := range evalTemplate(r.LabelsExpr.Value, sc) {
				out = addTarget(out, targetFromValue(v, group))
			}
			continue
		}
		// A list: each element can itself be a template.
		elems := make([]valueSet, len(r.Labels))
		for i, l := range r.Labels {
			elems[i] = evalTemplate(l.Value, sc)
		}
		if len(elems) == 0 && group == "" {
			out = addTarget(out, target{unresolved: "runs-on has no labels"})
			continue
		}
		for _, combo := range product(elems) {
			t := target{group: group}
			for _, v := range combo {
				sub := targetFromValue(v, "")
				if sub.unresolved != "" {
					t = target{unresolved: sub.unresolved}
					break
				}
				t.labels = appendLabels(t.labels, sub.labels...)
			}
			out = addTarget(out, t)
		}
	}
	return out
}

// targetFromValue converts an evaluated runs-on value: a label, a list of
// labels, or a {group, labels} object.
func targetFromValue(v value, group string) target {
	switch v.k {
	case kUnknown:
		return target{unresolved: v.why}
	case kStr:
		if strings.TrimSpace(v.s) == "" {
			return target{unresolved: "runs-on evaluates to an empty label"}
		}
		return target{labels: []string{v.s}, group: group}
	case kArr:
		t := target{group: group}
		for _, e := range v.arr {
			if e.k == kUnknown {
				return target{unresolved: e.why}
			}
			s, _ := e.str()
			t.labels = appendLabels(t.labels, s)
		}
		return t
	case kObj:
		t := target{group: group}
		if g, ok := v.obj["group"]; ok {
			if g.k == kUnknown {
				return target{unresolved: g.why}
			}
			t.group, _ = g.str()
		}
		if ls, ok := v.obj["labels"]; ok {
			sub := targetFromValue(ls, "")
			if sub.unresolved != "" {
				return sub
			}
			t.labels = sub.labels
		}
		return t
	default:
		s, _ := v.str()
		return target{labels: []string{s}, group: group}
	}
}

func appendLabels(dst []string, ls ...string) []string {
	for _, l := range ls {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		dup := false
		for _, d := range dst {
			if strings.EqualFold(d, l) {
				dup = true
				break
			}
		}
		if !dup {
			dst = append(dst, l)
		}
	}
	return dst
}
