package match

import (
	"fmt"
	"strconv"
	"strings"
)

// Path is a parsed JSONPath subset: $, .key, [N], [*].
type Path []seg

type seg struct {
	key   string
	index int // -1 = not an index segment
	all   bool
}

func ParsePath(s string) (Path, error) {
	if !strings.HasPrefix(s, "$") {
		return nil, fmt.Errorf("path %q must start with $", s)
	}
	var p Path
	rest := s[1:]
	for rest != "" {
		switch rest[0] {
		case '.':
			end := strings.IndexAny(rest[1:], ".[")
			if end == -1 {
				end = len(rest) - 1
			}
			key := rest[1 : end+1]
			if key == "" {
				return nil, fmt.Errorf("path %q: empty key", s)
			}
			p = append(p, seg{key: key, index: -1})
			rest = rest[end+1:]
		case '[':
			end := strings.IndexByte(rest, ']')
			if end == -1 {
				return nil, fmt.Errorf("path %q: missing ]", s)
			}
			in := rest[1:end]
			if in == "*" {
				p = append(p, seg{index: -1, all: true})
			} else {
				n, err := strconv.Atoi(in)
				if err != nil || n < 0 {
					return nil, fmt.Errorf("path %q: bad index %q", s, in)
				}
				p = append(p, seg{index: n})
			}
			rest = rest[end+1:]
		default:
			return nil, fmt.Errorf("path %q: unexpected %q", s, rest[0])
		}
	}
	return p, nil
}

func (p Path) HasWildcard() bool {
	for _, s := range p {
		if s.all {
			return true
		}
	}
	return false
}

// Get returns the value at a wildcard-free path.
func (p Path) Get(doc any) (any, bool) {
	cur := doc
	for _, s := range p {
		switch {
		case s.index >= 0:
			arr, ok := cur.([]any)
			if !ok || s.index >= len(arr) {
				return nil, false
			}
			cur = arr[s.index]
		default:
			m, ok := cur.(map[string]any)
			if !ok {
				return nil, false
			}
			if cur, ok = m[s.key]; !ok {
				return nil, false
			}
		}
	}
	return cur, true
}

// Delete removes every match of p from doc, in place. Deleting an array
// element removes it (shifting later ones), so apply it to both sides of a
// comparison to keep them aligned. Returns the possibly-replaced root.
func (p Path) Delete(doc any) any {
	if len(p) == 0 {
		return nil
	}
	return del(doc, p)
}

func del(cur any, p Path) any {
	s, last := p[0], len(p) == 1
	switch {
	case s.all:
		arr, ok := cur.([]any)
		if !ok {
			return cur
		}
		if last {
			return []any{}
		}
		for i := range arr {
			arr[i] = del(arr[i], p[1:])
		}
	case s.index >= 0:
		arr, ok := cur.([]any)
		if !ok || s.index >= len(arr) {
			return cur
		}
		if last {
			return append(arr[:s.index:s.index], arr[s.index+1:]...)
		}
		arr[s.index] = del(arr[s.index], p[1:])
	default:
		m, ok := cur.(map[string]any)
		if !ok {
			return cur
		}
		if last {
			delete(m, s.key)
		} else if v, ok := m[s.key]; ok {
			m[s.key] = del(v, p[1:])
		}
	}
	return cur
}
