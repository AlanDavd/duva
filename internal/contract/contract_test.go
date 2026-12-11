package contract

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/AlanDavd/duva/internal/match"
	"github.com/AlanDavd/duva/internal/transport"
)

func load(t *testing.T, body string, d Defaults) (*File, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(p, d)
}

func TestLoadRejectsBadContracts(t *testing.T) {
	for name, body := range map[string]string{
		"typo":       "tests: [{name: x, http: {method: GET, path: /}, expect: {stauts: 200}}]",
		"noname":     "tests: [{http: {method: GET, path: /}, expect: {status: 200}}]",
		"both":       "tests: [{name: x, http: {method: GET, path: /}, grpc: {method: a.B/C}, expect: {status: 200}}]",
		"empty":      "tests: [{name: x, http: {method: GET, path: /}}]",
		"code":       "tests: [{name: x, grpc: {method: a.B/C}, expect: {code: NotFound}}]",
		"page":       "tests: [{name: x, http: {method: GET, path: /}, expect: {each_page: {status: 200}}}]",
		"env":        "tests: [{name: x, http: {method: GET, path: '/${DUVA_SURELY_UNSET}'}, expect: {status: 200}}]",
		"grpchttp":   "tests: [{name: x, grpc: {method: a.B/C}, expect: {status: 200}}]",
		"allnopage":  "tests: [{name: x, http: {method: GET, path: /}, expect: {status: 200, all_items: {path: $.a, count: 1}}}]",
		"allempty":   "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: $.n, next_to: query.c}, expect: {all_items: {path: $.a}}}]",
		"allorder":   "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: $.n, next_to: query.c}, expect: {all_items: {path: $.a, sorted_by: $.id, order: up}}}]",
		"pagetop":    "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: $.n, next_to: query.c}, expect: {status: 200, each_page: {status: 200}}}]",
		"unquoted":   "tests: [{name: x, http: {method: GET, path: /}, expect: {body: {id: {{ uuid }}}}}]",
		"badmatcher": "tests: [{name: x, http: {method: GET, path: /}, expect: {body: {id: '{{ uuidd }}'}}}]",
		"badheader":  "tests: [{name: x, http: {method: GET, path: /}, expect: {headers: {X: '{{ regex: ( }}'}}}]",
		"retries":    "tests: [{name: x, retries: 99, http: {method: GET, path: /}, expect: {status: 200}}]",
		"latency":    "tests: [{name: x, http: {method: GET, path: /}, expect: {max_latency: fast}}]",
		"wildcardpg": "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: '$.a[*]', next_to: query.c}, expect: {each_page: {status: 200}}}]",
		"noschema":   "tests: [{name: x, http: {method: GET, path: /}, expect: {schema: ./missing.json}}]",
		"gqlnoquery": "tests: [{name: x, graphql: {variables: {a: 1}}, expect: {status: 200}}]",
		"gqlboth":    "tests: [{name: x, graphql: {query: '{a}', query_file: q.graphql}, expect: {status: 200}}]",
		"gqlvars":    "tests: [{name: x, graphql: {query: '{a}', variables: [1]}, expect: {status: 200}}]",
		"gqlfile":    "tests: [{name: x, graphql: {query_file: ./missing.graphql}, expect: {status: 200}}]",
		"gqlcode":    "tests: [{name: x, graphql: {query: '{a}'}, expect: {code: OK}}]",
		"datahttp":   "tests: [{name: x, http: {method: GET, path: /}, expect: {data: {a: 1}}}]",
		"wsnopath":   "tests: [{name: x, websocket: {send: [a]}, expect: {status: 101}}]",
		"wssend":     "tests: [{name: x, websocket: {path: /ws, send: {a: 1}}, expect: {status: 101}}]",
		"wspage":     "tests: [{name: x, websocket: {path: /ws}, paginate: {next_from: $.n, next_to: body.c}, expect: {each_page: {status: 101}}}]",
		"twoproto":   "tests: [{name: x, http: {method: GET, path: /}, websocket: {path: /ws}, expect: {status: 200}}]",
	} {
		if _, err := load(t, body, Defaults{}); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestDefaultsTagsAndSelect(t *testing.T) {
	f, err := load(t, `
tags: [users]
strict: true
tests:
  - {name: a, tags: [smoke], http: {method: get, path: /}, expect: {status: 200}}
  - {name: b, retries: 0, http: {method: GET, path: /}, expect: {status: 200, body: {id: 1}}}
`, Defaults{Retries: 3})
	if err != nil {
		t.Fatal(err)
	}
	a, b := f.Tests[0], f.Tests[1]
	if !reflect.DeepEqual(a.Tags, []string{"users", "smoke"}) || a.Retries != 3 || b.Retries != 0 || a.Request.HTTP.Method != "GET" {
		t.Errorf("a=%+v b=%+v", a, b)
	}
	// file-level strict applies: an extra key fails
	failures, _, _ := b.Verifier().Check(&transport.Response{Status: 200, Body: parse(t, `{"id":1,"x":2}`)})
	if len(failures) != 1 || !strings.Contains(failures[0], "unexpected key (strict)") {
		t.Errorf("failures = %q", failures)
	}
	if sel := Select([]*File{f}, []string{"smoke"}); len(sel) != 1 || len(sel[0].Tests) != 1 || len(f.Tests) != 2 {
		t.Error("Select(smoke) should keep only test a and leave f unchanged")
	}
}

// The Verifier drives pagination without any network: feed it pages and it
// says whether to continue, with which cursor, and what failed.
func TestVerifierPagination(t *testing.T) {
	f, err := load(t, `
tests:
  - name: list
    http: {method: GET, path: /users}
    paginate: {next_from: $.next, next_to: query.cursor, max_pages: 3}
    expect:
      each_page: {status: 200, max_items: {path: $.items, count: 2}}
      last_page: {body: {next: null}}
      all_items: {path: $.items, count_from: $.total, unique_by: $.id, sorted_by: $.id}
`, Defaults{})
	if err != nil {
		t.Fatal(err)
	}
	test := f.Tests[0]
	if test.Request.CursorTo != "query.cursor" {
		t.Errorf("CursorTo = %q", test.Request.CursorTo)
	}
	page := func(body string) *transport.Response {
		return &transport.Response{Status: 200, Body: parse(t, body)}
	}

	v := test.Verifier()
	if f, next, more := v.Check(page(`{"items":[{"id":1},{"id":2}],"next":"c2","total":3}`)); f != nil || !more || next != "c2" {
		t.Fatalf("page 1: %q %v %v", f, next, more)
	}
	if f, _, more := v.Check(page(`{"items":[{"id":3}],"next":null,"total":3}`)); f != nil || more {
		t.Fatalf("page 2: %q %v", f, more)
	}

	v = test.Verifier() // fresh state per run
	v.Check(page(`{"items":[{"id":1},{"id":2}],"next":"c2","total":5}`))
	f2, _, _ := v.Check(page(`{"items":[{"id":2}],"next":null,"total":5}`))
	want := []string{
		"all items: count  expected 5 ($.total)   got 3",
		"all items: duplicate $.id = 2  (items 1 and 2)",
	}
	if !reflect.DeepEqual(f2, want) {
		t.Errorf("all_items failures = %q", f2)
	}

	v = test.Verifier()
	v.Check(page(`{"items":[],"next":"a","total":0}`))
	v.Check(page(`{"items":[],"next":"b","total":0}`))
	if f, _, more := v.Check(page(`{"items":[],"next":"c","total":0}`)); more || len(f) != 1 || !strings.HasPrefix(f[0], "page 3: still paginating") {
		t.Errorf("max_pages: %q %v", f, more)
	}
}

func parse(t *testing.T, s string) any {
	t.Helper()
	v, err := match.ParseJSON([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}
