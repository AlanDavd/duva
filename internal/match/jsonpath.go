package match

import (
	"fmt"
	"strconv"
	"strings"
)

// Path points at one value in a JSON document: $, .key, [N]. Wildcards are
// only allowed in ignore paths (see CompileBody), never here.
type Path interface {
	Get(doc any) (any, bool)
	String() string
}

// ParsePath parses a single-value path such as $.items or $.meta.next[0].
func ParsePath(s string) (Path, error) {
	p, err := parsePath(s)
	if err != nil {
		return nil, err
	}
	for _, sg := range p.segs {
		if sg.all {
			return nil, fmt.Errorf("path %q: [*] not allowed here", s)
		}
	}
	return p, nil
}

type path struct {
	src  string
	segs []seg
}

type seg struct {
	key   string
	index int // -1 = not an index segment
	all   bool
}

func (p path) String() string { return p.src }

func parsePath(s string) (path, error) {
	if !strings.HasPrefix(s, "$") {
		return path{}, fmt.Errorf("path %q must start with $", s)
	}
	p := path{src: s}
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
				return path{}, fmt.Errorf("path %q: empty key", s)
			}
			p.segs = append(p.segs, seg{key: key, index: -1})
			rest = rest[end+1:]
		case '[':
			end := strings.IndexByte(rest, ']')
			if end == -1 {
				return path{}, fmt.Errorf("path %q: missing ]", s)
			}
			in := rest[1:end]
			if in == "*" {
				p.segs = append(p.segs, seg{index: -1, all: true})
			} else {
				n, err := strconv.Atoi(in)
				if err != nil || n < 0 {
					return path{}, fmt.Errorf("path %q: bad index %q", s, in)
				}
				p.segs = append(p.segs, seg{index: n})
			}
			rest = rest[end+1:]
		default:
			return path{}, fmt.Errorf("path %q: unexpected %q", s, rest[0])
		}
	}
	return p, nil
}

func (p path) Get(doc any) (any, bool) {
	cur := doc
	for _, s := range p.segs {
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

// delete removes every match of p from doc, in place, and returns the
// possibly-replaced root. Deleting an array element shifts later ones, which
// is safe because ignore paths are applied to both sides of a comparison.
func (p path) delete(doc any) any {
	if len(p.segs) == 0 {
		return nil
	}
	return del(doc, p.segs)
}

func del(cur any, segs []seg) any {
	s, last := segs[0], len(segs) == 1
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
			arr[i] = del(arr[i], segs[1:])
		}
	case s.index >= 0:
		arr, ok := cur.([]any)
		if !ok || s.index >= len(arr) {
			return cur
		}
		if last {
			return append(arr[:s.index:s.index], arr[s.index+1:]...)
		}
		arr[s.index] = del(arr[s.index], segs[1:])
	default:
		m, ok := cur.(map[string]any)
		if !ok {
			return cur
		}
		if last {
			delete(m, s.key)
		} else if v, ok := m[s.key]; ok {
			m[s.key] = del(v, segs[1:])
		}
	}
	return cur
}
