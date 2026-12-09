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
