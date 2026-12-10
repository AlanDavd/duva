package match

import (
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
)

// A matcher is an expected string of the form "{{ name }}" or
// "{{ regex: pattern }}" that checks a value's type or shape instead of
// requiring an exact value.

var (
	matcherRE = regexp.MustCompile(`^\{\{\s*(.*?)\s*\}\}$`)
	uuidRE    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

type matcher func(any) bool

// parseMatcher returns (nil, nil) when s is not a matcher at all.
func parseMatcher(s string) (matcher, error) {
	m := matcherRE.FindStringSubmatch(s)
	if m == nil {
		return nil, nil
	}
	spec := m[1]
	if pat, ok := strings.CutPrefix(spec, "regex:"); ok {
		re, err := regexp.Compile(strings.TrimSpace(pat))
		if err != nil {
			return nil, fmt.Errorf("{{ %s }}: %w", spec, err)
		}
		return func(v any) bool { s, ok := v.(string); return ok && re.MatchString(s) }, nil
	}
	switch spec {
	case "any":
		return func(any) bool { return true }, nil
	case "string":
		return func(v any) bool { _, ok := v.(string); return ok }, nil
	case "bool":
		return func(v any) bool { _, ok := v.(bool); return ok }, nil
	case "number":
		return func(v any) bool { _, ok := v.(json.Number); return ok }, nil
	case "int":
		return func(v any) bool {
			n, ok := v.(json.Number)
			if !ok {
				return false
			}
			r, ok := new(big.Rat).SetString(string(n))
			return ok && r.IsInt()
		}, nil
	case "uuid":
		return func(v any) bool { s, ok := v.(string); return ok && uuidRE.MatchString(s) }, nil
	case "datetime":
		return func(v any) bool {
			s, ok := v.(string)
			if !ok {
				return false
			}
			_, err := time.Parse(time.RFC3339Nano, s)
			return err == nil
		}, nil
	}
	return nil, fmt.Errorf("unknown matcher {{ %s }} (use any, string, bool, number, int, uuid, datetime, regex: ...)", spec)
}

// validateMatchers checks every matcher in an expected value so that typos
// like {{ uuidd }} fail at load time instead of at run time.
func validateMatchers(v any) error {
	switch x := v.(type) {
	case string:
		_, err := parseMatcher(x)
		return err
	case map[string]any:
		for _, e := range x {
			if err := validateMatchers(e); err != nil {
				return err
			}
		}
	case []any:
		for _, e := range x {
			if err := validateMatchers(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// Text is a compiled expectation for one string, such as a header value:
// an exact value or a {{ matcher }}.
type Text interface {
	Match(actual string) bool
	String() string
}

func CompileText(expected string) (Text, error) {
	m, err := parseMatcher(expected)
	if err != nil {
		return nil, err
	}
	if m == nil {
		m = func(v any) bool { return v == expected }
	}
	return text{expected, m}, nil
}

type text struct {
	src string
	m   matcher
}

func (t text) Match(actual string) bool { return t.m(actual) }
func (t text) String() string           { return t.src }
