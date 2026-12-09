package match

import (
	"reflect"
	"testing"
)

func mustNorm(t *testing.T, v any) any {
	t.Helper()
	n, err := Normalize(v)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestCompare(t *testing.T) {
	actual := `{"id": 42, "price": 1.0, "name": "Ada", "extra": true, "tags": ["a","b"], "big": 9007199254740993}`
	act, err := Decode([]byte(actual))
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
		var got []string
		for _, d := range Compare(mustNorm(t, c.expected), act, c.strict) {
			got = append(got, d.String())
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestMatchers(t *testing.T) {
	act, _ := Decode([]byte(`{"id":"0b7e2a3c-9f4d-4c1e-8a2b-3d5e6f708192","n":3,"f":1.5,"ok":true,"at":"2026-12-09T10:00:00.123Z","email":"a@b.io","nul":null}`))
	pass := map[string]any{
		"id": "{{ uuid }}", "n": "{{int}}", "f": "{{ number }}", "ok": "{{ bool }}",
		"at": "{{ datetime }}", "email": "{{ regex: ^[^@]+@[^@]+$ }}", "nul": "{{ any }}",
	}
	if d := Compare(mustNorm(t, pass), act, false); d != nil {
		t.Errorf("expected pass, got %v", d)
	}
	fail := map[string]any{
		"id": "{{ int }}", "f": "{{ int }}", "n": "{{ string }}", "ok": "{{ number }}",
		"email": "{{ datetime }}", "at": "{{ regex: ^1999 }}", "nul": "{{ string }}", "missing": "{{ any }}",
	}
	if d := Compare(mustNorm(t, fail), act, false); len(d) != len(fail) {
		t.Errorf("expected %d diffs, got %v", len(fail), d)
	}
	if err := ValidateMatchers(map[string]any{"a": []any{"{{ uuidd }}"}}); err == nil {
		t.Error("unknown matcher should fail validation")
	}
	if err := ValidateMatchers("{{ regex: ([ }}"); err == nil {
		t.Error("bad regex should fail validation")
	}
	if !StringMatches("{{ regex: ^application/json }}", "application/json; charset=utf-8") || StringMatches("x", "y") {
		t.Error("StringMatches")
	}
}

func TestPathDeleteAndGet(t *testing.T) {
	doc := func() any {
		d, _ := Decode([]byte(`{"meta":{"rid":"x","v":1},"items":[{"id":1,"ts":"a"},{"id":2,"ts":"b"}]}`))
		return d
	}
	for path, want := range map[string]string{
		"$.meta.rid":    `{"items":[{"id":1,"ts":"a"},{"id":2,"ts":"b"}],"meta":{"v":1}}`,
		"$.items[*].ts": `{"items":[{"id":1},{"id":2}],"meta":{"rid":"x","v":1}}`,
		"$.items[0]":    `{"items":[{"id":2,"ts":"b"}],"meta":{"rid":"x","v":1}}`,
		"$.items[*]":    `{"items":[],"meta":{"rid":"x","v":1}}`,
		"$.does.not[3]": `{"items":[{"id":1,"ts":"a"},{"id":2,"ts":"b"}],"meta":{"rid":"x","v":1}}`,
	} {
		p, err := ParsePath(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := Show(p.Delete(doc())); got != want {
			t.Errorf("delete %s: got %s want %s", path, got, want)
		}
	}
	p, _ := ParsePath("$.items[1].id")
	if v, ok := p.Get(doc()); !ok || Show(v) != "2" {
		t.Errorf("get: %v %v", v, ok)
	}
	for _, bad := range []string{"items", "$.", "$[x]", "$[1"} {
		if _, err := ParsePath(bad); err == nil {
			t.Errorf("ParsePath(%q) should fail", bad)
		}
	}
}
