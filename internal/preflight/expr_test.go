package preflight

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func render(vs valueSet) []string {
	out := make([]string, len(vs))
	for i, v := range vs {
		if v.k == kUnknown {
			out[i] = "?" + v.why
			continue
		}
		if v.k == kArr {
			parts := make([]string, len(v.arr))
			for j, e := range v.arr {
				parts[j], _ = e.str()
			}
			out[i] = "[" + strings.Join(parts, ",") + "]"
			continue
		}
		out[i], _ = v.str()
	}
	return out
}

func TestEvalTemplate(t *testing.T) {
	vars := vOpenObj(map[string]value{"size": vStr("large"), "empty": vStr("")})
	vars.why = "vars"
	matrix := vObj(map[string]value{"n": {k: kNum, n: 2}, "list": {k: kArr, arr: []value{vStr("a"), vStr("b")}}})
	sc := scope{vars: &vars, matrix: &matrix}

	tests := []struct {
		in   string
		want []string
	}{
		{"plain", []string{"plain"}},
		{"runner-${{ vars.SIZE }}", []string{"runner-large"}},
		{"${{ vars.EMPTY || 'fallback' }}", []string{"fallback"}},
		{"${{ vars.missing }}", []string{"?vars.missing"}},
		{"x-${{ vars.missing }}", []string{"?vars.missing"}},
		{"${{ matrix.n > 1 && 'big' || 'small' }}", []string{"big"}},
		{"${{ matrix.n == '2' }}", []string{"true"}},
		{"${{ !vars.EMPTY }}", []string{"true"}},
		{"${{ matrix.list[1] }}", []string{"b"}},
		{"${{ matrix['n'] }}", []string{"2"}},
		{"${{ contains(matrix.list, 'A') }}", []string{"true"}},
		{"${{ startsWith(vars.size, 'LAR') }}", []string{"true"}},
		{"${{ join(matrix.list, '+') }}", []string{"a+b"}},
		{"${{ toJSON(matrix.list) }}", []string{`["a","b"]`}},
		{"${{ fromJSON('[1, \"x\"]') }}", []string{"[1,x]"}},
		{"${{ fromJSON('nope') }}", []string{`?fromJSON of invalid JSON "nope"`}},
		{"${{ github.actor == 'bot' && 'a' || 'b' }}", []string{"a", "b"}},
		{"${{ hashFiles('x') }}", []string{"?hashFiles()"}},
		{"${{ 'a' ", []string{`?unparsable expression in "${{ 'a' "`}},
		{"${{ '}}' }}", []string{"}}"}},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			require.Equal(t, tt.want, render(evalTemplate(tt.in, sc)))
		})
	}
}

func TestValueSetOverflowCollapses(t *testing.T) {
	var s valueSet
	for i := 0; i < maxValues+10; i++ {
		s = s.add(vStr(strings.Repeat("x", i+1)))
	}
	require.Len(t, s, maxValues)
	require.Equal(t, kUnknown, s[maxValues-1].k)
	require.Equal(t, overflowReason, s[maxValues-1].why)
}
