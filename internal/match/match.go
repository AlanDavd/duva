// Package match decides whether actual JSON values satisfy expected ones.
//
// The interface is three compilers: CompileBody (a whole JSON value with
// ignore paths and subset/strict rules), CompileText (one string, e.g. a
// header) and ParsePath (a single-value JSONPath). Everything else
// (canonical JSON, exact number comparison, {{ matchers }}, ignore-path
// deletion) is implementation.
package match

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"sort"
	"strconv"
)

// Diff is one mismatch at a JSONPath location.
type Diff struct {
	Path string
	Msg  string
}

func (d Diff) String() string { return d.Path + "  " + d.Msg }

// Body is a compiled expectation for a JSON value.
type Body interface {
	// Match reports how actual differs. Extra object keys in actual are
	// allowed unless strict. Arrays always need the same length and order.
	// actual is not modified.
	Match(actual any, strict bool) []Diff
}

// CompileBody validates and compiles an expected value (any JSON-shaped Go
// value, e.g. decoded YAML) and the JSONPaths to ignore on both sides.
func CompileBody(expected any, ignore []string) (Body, error) {
	exp, err := normalize(expected)
	if err != nil {
		return nil, err
	}
	if err := validateMatchers(exp); err != nil {
		return nil, err
	}
	b := &body{expected: exp}
	for _, s := range ignore {
		p, err := parsePath(s)
		if err != nil {
			return nil, fmt.Errorf("ignore: %w", err)
		}
		b.ignore = append(b.ignore, p)
	}
	return b, nil
}

type body struct {
	expected any // canonical; never mutated
	ignore   []path
}

func (b *body) Match(actual any, strict bool) []Diff {
	exp, act := b.expected, actual
	if len(b.ignore) > 0 {
		// Ignore paths delete in place, so work on copies.
		exp, act = clone(exp), clone(act)
		for _, p := range b.ignore {
			exp, act = p.delete(exp), p.delete(act)
		}
	}
	var diffs []Diff
	compare("$", exp, act, strict, &diffs)
	return diffs
}

// ParseJSON decodes JSON into canonical form: map[string]any, []any, string,
// bool, nil and json.Number (so big integers stay exact).
func ParseJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var out any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return out, nil
}

// Show renders a value as compact JSON, truncated for terminal output.
func Show(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	if len(b) > 80 {
		return string(b[:77]) + "..."
	}
	return string(b)
}

// normalize converts any JSON-shaped value (YAML ints, float64s, ...) into
// canonical form via a JSON round trip.
func normalize(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return ParseJSON(b)
}

// clone deep-copies a canonical value.
func clone(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = clone(e)
		}
		return m
	case []any:
		s := make([]any, len(x))
		for i, e := range x {
			s[i] = clone(e)
		}
		return s
	}
	return v
}

func compare(path string, exp, act any, strict bool, diffs *[]Diff) {
	add := func(msg string) { *diffs = append(*diffs, Diff{path, msg}) }
	switch e := exp.(type) {
	case map[string]any:
		a, ok := act.(map[string]any)
		if !ok {
			add("expected object, got " + Show(act))
			return
		}
		for _, k := range sortedKeys(e) {
			av, ok := a[k]
			if !ok {
				*diffs = append(*diffs, Diff{path + "." + k, "missing key"})
				continue
			}
			compare(path+"."+k, e[k], av, strict, diffs)
		}
		if strict {
			for _, k := range sortedKeys(a) {
				if _, ok := e[k]; !ok {
					*diffs = append(*diffs, Diff{path + "." + k, "unexpected key (strict)"})
				}
			}
		}
	case []any:
		a, ok := act.([]any)
		if !ok {
			add("expected array, got " + Show(act))
			return
		}
		if len(e) != len(a) {
			add(fmt.Sprintf("expected %d items, got %d", len(e), len(a)))
		}
		for i := 0; i < min(len(e), len(a)); i++ {
			compare(path+"["+strconv.Itoa(i)+"]", e[i], a[i], strict, diffs)
		}
	case json.Number:
		a, ok := act.(json.Number)
		if !ok || !numEqual(e, a) {
			add("expected " + Show(exp) + "   got " + Show(act))
		}
	case string:
		if m, _ := parseMatcher(e); m != nil {
			if !m(act) {
				add("expected " + e + "   got " + Show(act))
			}
		} else if exp != act {
			add("expected " + Show(exp) + "   got " + Show(act))
		}
	default: // bool, nil
		if exp != act {
			add("expected " + Show(exp) + "   got " + Show(act))
		}
	}
}

func numEqual(a, b json.Number) bool {
	x, ok1 := new(big.Rat).SetString(string(a))
	y, ok2 := new(big.Rat).SetString(string(b))
	return ok1 && ok2 && x.Cmp(y) == 0
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
