package match

import (
	"reflect"
	"testing"
)

func mustBody(t *testing.T, expected any, ignore ...string) Body {
	t.Helper()
	b, err := CompileBody(expected, ignore)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func diffs(ds []Diff) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.String())
	}
	return out
}

func TestBodyMatch(t *testing.T) {
	act, err := ParseJSON([]byte(`{"id": 42, "price": 1.0, "name": "Ada", "extra": true, "tags": ["a","b"], "big": 9007199254740993}`))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		expected any
		strict   bool
		want     []string
	}{
		{"subset ok", map[string]any{"id": 42, "price": 1, "name": "Ada"}, false, nil},
		{"big int exact", map[string]any{"big": 9007199254740993}, false, nil},
		{"big int off by one", map[string]any{"big": 9007199254740992}, false,
			[]string{"$.big  expected 9007199254740992   got 9007199254740993"}},
		{"type matters", map[string]any{"id": "42"}, false, []string{`$.id  expected "42"   got 42`}},
		{"missing key", map[string]any{"nope": nil}, false, []string{"$.nope  missing key"}},
		{"strict extra keys", map[string]any{"id": 42, "price": 1, "name": "Ada", "tags": []any{"a", "b"}, "big": 9007199254740993}, true,
			[]string{"$.extra  unexpected key (strict)"}},
		{"array order", map[string]any{"tags": []any{"b", "a"}}, false,
			[]string{`$.tags[0]  expected "b"   got "a"`, `$.tags[1]  expected "a"   got "b"`}},
		{"array length", map[string]any{"tags": []any{"a"}}, false, []string{"$.tags  expected 1 items, got 2"}},
	}
	for _, c := range cases {
		if got := diffs(mustBody(t, c.expected).Match(act, c.strict)); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIgnorePaths(t *testing.T) {
	doc := `{"meta":{"rid":"x","v":1},"items":[{"id":1,"ts":"a"},{"id":2,"ts":"b"}]}`
	act, _ := ParseJSON([]byte(doc))
	cases := map[string]any{ // ignore path -> expected body that must then match strictly
		"$.meta.rid":    map[string]any{"meta": map[string]any{"v": 1}, "items": []any{map[string]any{"id": 1, "ts": "a"}, map[string]any{"id": 2, "ts": "b"}}},
		"$.items[*].ts": map[string]any{"meta": map[string]any{"rid": "x", "v": 1}, "items": []any{map[string]any{"id": 1}, map[string]any{"id": 2}}},
		// index ignores drop that element on both sides
		"$.items[0]": map[string]any{"meta": map[string]any{"rid": "x", "v": 1}, "items": []any{map[string]any{"id": 9}, map[string]any{"id": 2, "ts": "b"}}},
		"$.items[*]": map[string]any{"meta": map[string]any{"rid": "x", "v": 1}, "items": []any{}},
	}
	for ignore, expected := range cases {
		if d := mustBody(t, expected, ignore).Match(act, true); d != nil {
			t.Errorf("ignore %s: %v", ignore, diffs(d))
		}
	}
	if fresh, _ := ParseJSON([]byte(doc)); Show(act) != Show(fresh) { // Match must not mutate actual
		t.Errorf("actual was modified: %s", Show(act))
	}
	for _, bad := range []string{"items", "$.", "$[x]", "$[1"} {
		if _, err := CompileBody(1, []string{bad}); err == nil {
			t.Errorf("ignore %q should fail", bad)
		}
	}
}

func TestParsePath(t *testing.T) {
	doc, _ := ParseJSON([]byte(`{"items":[{"id":1},{"id":2}]}`))
	p, err := ParsePath("$.items[1].id")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := p.Get(doc); !ok || Show(v) != "2" || p.String() != "$.items[1].id" {
		t.Errorf("get: %v %v", v, ok)
	}
	if _, err := ParsePath("$.items[*].id"); err == nil {
		t.Error("wildcard should be rejected")
	}
}

func TestMatchers(t *testing.T) {
	act, _ := ParseJSON([]byte(`{"id":"0b7e2a3c-9f4d-4c1e-8a2b-3d5e6f708192","n":3,"f":1.5,"ok":true,"at":"2026-12-09T10:00:00.123Z","email":"a@b.io","nul":null}`))
	pass := map[string]any{
		"id": "{{ uuid }}", "n": "{{int}}", "f": "{{ number }}", "ok": "{{ bool }}",
		"at": "{{ datetime }}", "email": "{{ regex: ^[^@]+@[^@]+$ }}", "nul": "{{ any }}",
	}
	if d := mustBody(t, pass).Match(act, false); d != nil {
		t.Errorf("expected pass, got %v", d)
	}
	fail := map[string]any{
		"id": "{{ int }}", "f": "{{ int }}", "n": "{{ string }}", "ok": "{{ number }}",
		"email": "{{ datetime }}", "at": "{{ regex: ^1999 }}", "nul": "{{ string }}", "missing": "{{ any }}",
	}
	if d := mustBody(t, fail).Match(act, false); len(d) != len(fail) {
		t.Errorf("expected %d diffs, got %v", len(fail), d)
	}
	if _, err := CompileBody(map[string]any{"a": []any{"{{ uuidd }}"}}, nil); err == nil {
		t.Error("unknown matcher should fail to compile")
	}
	if _, err := CompileText("{{ regex: ([ }}"); err == nil {
		t.Error("bad regex should fail to compile")
	}
	re, _ := CompileText("{{ regex: ^application/json }}")
	exact, _ := CompileText("x")
	if !re.Match("application/json; charset=utf-8") || exact.Match("y") || !exact.Match("x") {
		t.Error("Text.Match")
	}
}
