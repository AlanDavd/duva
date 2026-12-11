package contract

import (
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/AlanDavd/duva/internal/match"
	"github.com/AlanDavd/duva/internal/transport"
)

// expectation is a compiled `expect` block: either one set of assertions,
// or pagination rules.
type expectation struct {
	strict bool        // resolved: duva.yaml → file → expect.strict
	single *assertions // set when the test doesn't paginate
	paged  *pagination // set when it does
}

type pagination struct {
	nextFrom   match.Path
	maxPages   int
	each, last *assertions
	all        *allItems
}

type assertions struct {
	status     int
	code       string
	message    *string
	headers    []header // HTTP headers or gRPC metadata, sorted by name
	body       match.Body
	data       match.Body // graphql: compiled as {data: ...}
	errors     match.Body // graphql: compiled as {errors: ...}
	strict     *bool      // overrides the test's strictness for this block
	schema     *jsonschema.Schema
	maxLatency time.Duration
	maxItems   *maxItems
}

type header struct {
	name string
	want match.Text
}

type maxItems struct {
	path  match.Path
	count int
}

type allItems struct {
	items                     match.Path
	count                     *int
	countFrom, unique, sorted match.Path
	order                     string // asc | desc
}

// verifier holds the state of one run: the page number and, for all_items,
// the items seen so far.
type verifier struct {
	e         *expectation
	page      int
	items     []any
	firstBody any
}

func (v *verifier) Check(resp *transport.Response) ([]string, any, bool) {
	e := v.e
	if e.paged == nil {
		return e.single.check(resp, e.strict), nil, false
	}

	p := e.paged
	v.page++
	next, ok := p.nextFrom.Get(resp.Body)
	more := ok && next != nil && next != ""

	var failures []string
	if p.all != nil {
		val, ok := p.all.items.Get(resp.Body)
		arr, isArr := val.([]any)
		if !ok || !isArr {
			failures = append(failures, fmt.Sprintf("%s  expected array (all_items), got %s", p.all.items, match.Show(val)))
		}
		v.items = append(v.items, arr...)
		if v.page == 1 {
			v.firstBody = resp.Body
		}
	}
	if p.each != nil {
		failures = append(failures, p.each.check(resp, e.strict)...)
	}
	if !more && p.last != nil {
		failures = append(failures, p.last.check(resp, e.strict)...)
	}
	if more && len(failures) == 0 && v.page == p.maxPages {
		failures = append(failures, fmt.Sprintf("still paginating after max_pages (%d); next %s = %s", p.maxPages, p.nextFrom, match.Show(next)))
	}
	if len(failures) > 0 {
		for i, f := range failures {
			failures[i] = fmt.Sprintf("page %d: %s", v.page, f)
		}
		return failures, nil, false
	}
	if !more && p.all != nil {
		// Cross-page checks run only once every page has passed.
		return p.all.check(v.items, v.firstBody), nil, false
	}
	return nil, next, more
}

func (a *assertions) check(resp *transport.Response, strict bool) []string {
	var out []string
	fail := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	if a.maxLatency > 0 && resp.Duration > a.maxLatency {
		fail("latency  expected ≤ %s   got %s", a.maxLatency, resp.Duration.Round(time.Millisecond))
	}
	if a.status != 0 && a.status != resp.Status {
		fail("status  expected %d   got %d", a.status, resp.Status)
	}
	if a.code != "" && a.code != resp.Code {
		fail("code  expected %s   got %s (%q)", a.code, resp.Code, resp.Message)
	}
	if a.message != nil && *a.message != resp.Message {
		fail("message  expected %q   got %q", *a.message, resp.Message)
	}
	for _, h := range a.headers {
		vals := resp.Headers.Values(h.name)
		if len(vals) == 0 {
			fail("header %s  missing", h.name)
		} else if got := strings.Join(vals, ", "); !h.want.Match(got) {
			fail("header %s  expected %q   got %q", h.name, h.want, got)
		}
	}
	if a.strict != nil {
		strict = *a.strict
	}
	if a.body != nil {
		for _, d := range a.body.Match(resp.Body, strict) {
			out = append(out, d.String())
		}
	}
	if a.data != nil {
		got := map[string]any{}
		if v, ok := resp.Body.(map[string]any)["data"]; ok {
			got["data"] = v
		}
		for _, d := range a.data.Match(got, strict) {
			out = append(out, d.String())
		}
	}
	if a.errors != nil {
		// GraphQL omits "errors" when there are none: treat that as [].
		got := map[string]any{"errors": []any{}}
		if v, ok := resp.Body.(map[string]any)["errors"]; ok {
			got["errors"] = v
		}
		for _, d := range a.errors.Match(got, strict) {
			out = append(out, d.String())
		}
	}
	if a.schema != nil {
		if err := a.schema.Validate(resp.Body); err != nil {
			fail("schema  %s", strings.ReplaceAll(err.Error(), "\n", "\n  "))
		}
	}
	if mi := a.maxItems; mi != nil {
		v, ok := mi.path.Get(resp.Body)
		arr, isArr := v.([]any)
		switch {
		case !ok:
			fail("%s  missing (max_items)", mi.path)
		case !isArr:
			fail("%s  expected array (max_items), got %s", mi.path, match.Show(v))
		case len(arr) > mi.count:
			fail("%s  expected at most %d items, got %d", mi.path, mi.count, len(arr))
		}
	}
	return out
}

func (a *allItems) check(items []any, firstBody any) []string {
	var out []string
	fail := func(format string, args ...any) { out = append(out, "all items: "+fmt.Sprintf(format, args...)) }

	if a.count != nil && len(items) != *a.count {
		fail("count  expected %d   got %d", *a.count, len(items))
	}
	if a.countFrom != nil {
		v, _ := a.countFrom.Get(firstBody)
		n, ok := v.(json.Number)
		if want, err := n.Int64(); !ok || err != nil {
			fail("count_from %s  expected an integer on the first page, got %s", a.countFrom, match.Show(v))
		} else if int64(len(items)) != want {
			fail("count  expected %d (%s)   got %d", want, a.countFrom, len(items))
		}
	}
	if a.unique != nil {
		seen := map[string]int{}
		for i, it := range items {
			v, ok := a.unique.Get(it)
			if !ok {
				fail("item %d  missing %s", i, a.unique)
				continue
			}
			key, _ := json.Marshal(v)
			if j, dup := seen[string(key)]; dup {
				fail("duplicate %s = %s  (items %d and %d)", a.unique, key, j, i)
			} else {
				seen[string(key)] = i
			}
		}
	}
	if a.sorted != nil {
		for i := 1; i < len(items); i++ {
			prev, ok1 := a.sorted.Get(items[i-1])
			cur, ok2 := a.sorted.Get(items[i])
			if !ok1 || !ok2 {
				fail("items %d-%d  missing %s", i-1, i, a.sorted)
				break
			}
			c, ok := order(prev, cur)
			if !ok {
				fail("items %d-%d  %s values %s and %s are not comparable", i-1, i, a.sorted, match.Show(prev), match.Show(cur))
				break
			}
			if (a.order == "asc" && c > 0) || (a.order == "desc" && c < 0) {
				fail("items %d-%d  not %s by %s: %s then %s", i-1, i, a.order, a.sorted, match.Show(prev), match.Show(cur))
				break // the first violation is enough to locate the bug
			}
		}
	}
	return out
}

// order compares two numbers or two strings (RFC 3339 timestamps sort as strings).
func order(a, b any) (int, bool) {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return 0, false
		}
		rx, ok1 := new(big.Rat).SetString(string(x))
		ry, ok2 := new(big.Rat).SetString(string(y))
		if !ok1 || !ok2 {
			return 0, false
		}
		return rx.Cmp(ry), true
	case string:
		y, ok := b.(string)
		return strings.Compare(x, y), ok
	}
	return 0, false
}
