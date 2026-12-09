// Package match compares an expected JSON value against an actual one.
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

// Normalize returns a deep copy of v in canonical JSON form: map[string]any,
// []any, string, bool, nil and json.Number. Both sides of a comparison go
// through it so YAML ints and JSON floats compare by value.
func Normalize(v any) (any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return Decode(b)
}

// Decode parses JSON keeping numbers as json.Number.
func Decode(b []byte) (any, error) {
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

// Compare reports how actual differs from expected. In subset mode extra
// object keys in actual are allowed; in strict mode they are not. Arrays always
// need the same length and order. Both values must be normalized.
func Compare(expected, actual any, strict bool) []Diff {
	var diffs []Diff
	compare("$", expected, actual, strict, &diffs)
	return diffs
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
