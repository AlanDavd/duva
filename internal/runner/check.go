package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"slices"
	"strings"
	"time"

	"duva/internal/contract"
	"duva/internal/match"
	"duva/internal/transport"
)

// check evaluates one set of assertions against a response and returns
// human-readable failures (empty = pass).
func check(a *contract.Assertions, resp *transport.Response, strict bool) []string {
	var out []string
	fail := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

	if a.MaxLatency > 0 && resp.Duration > a.MaxLatency {
		fail("latency  expected ≤ %s   got %s", a.MaxLatency, resp.Duration.Round(time.Millisecond))
	}
	if a.Status != 0 && a.Status != resp.Status {
		fail("status  expected %d   got %d", a.Status, resp.Status)
	}
	if a.Code != "" && a.Code != resp.Code {
		fail("code  expected %s   got %s (%q)", a.Code, resp.Code, resp.Message)
	}
	if a.Message != nil && *a.Message != resp.Message {
		fail("message  expected %q   got %q", *a.Message, resp.Message)
	}
	for _, hdrs := range []map[string]string{a.Headers, a.Metadata} {
		for _, k := range slices.Sorted(maps.Keys(hdrs)) {
			vals := resp.Headers.Values(k)
			if len(vals) == 0 {
				fail("header %s  missing", k)
			} else if got := strings.Join(vals, ", "); !match.StringMatches(hdrs[k], got) {
				fail("header %s  expected %q   got %q", k, hdrs[k], got)
			}
		}
	}

	if a.HasBody {
		if a.Strict != nil {
			strict = *a.Strict
		}
		// Copies: ignore paths mutate, and the same expected body is reused per page.
		exp, err1 := match.Normalize(a.ExpectedBody)
		act, err2 := match.Normalize(resp.Body)
		if err := errors.Join(err1, err2); err != nil {
			fail("body  %v", err)
		} else {
			for _, p := range a.IgnorePaths {
				exp, act = p.Delete(exp), p.Delete(act)
			}
			for _, d := range match.Compare(exp, act, strict) {
				out = append(out, d.String())
			}
		}
	}
	if a.Compiled != nil {
		if err := a.Compiled.Validate(resp.Body); err != nil {
			fail("schema  %s", strings.ReplaceAll(err.Error(), "\n", "\n  "))
		}
	}
	if mi := a.MaxItems; mi != nil {
		v, ok := a.MaxItemsPath.Get(resp.Body)
		arr, isArr := v.([]any)
		switch {
		case !ok:
			fail("%s  missing (max_items)", mi.Path)
		case !isArr:
			fail("%s  expected array (max_items), got %s", mi.Path, match.Show(v))
		case len(arr) > mi.Count:
			fail("%s  expected at most %d items, got %d", mi.Path, mi.Count, len(arr))
		}
	}
	return out
}

// checkAllItems runs the cross-page checks on the items of every page combined.
func checkAllItems(a *contract.AllItems, items []any, firstBody any) []string {
	var out []string
	fail := func(format string, args ...any) { out = append(out, "all items: "+fmt.Sprintf(format, args...)) }

	if a.Count != nil && len(items) != *a.Count {
		fail("count  expected %d   got %d", *a.Count, len(items))
	}
	if a.CountFromPath != nil {
		v, _ := a.CountFromPath.Get(firstBody)
		n, ok := v.(json.Number)
		if want, err := n.Int64(); !ok || err != nil {
			fail("count_from %s  expected an integer on the first page, got %s", a.CountFrom, match.Show(v))
		} else if int64(len(items)) != want {
			fail("count  expected %d (%s)   got %d", want, a.CountFrom, len(items))
		}
	}
	if a.Unique != nil {
		seen := map[string]int{}
		for i, it := range items {
			v, ok := a.Unique.Get(it)
			if !ok {
				fail("item %d  missing %s", i, a.UniqueBy)
				continue
			}
			key, _ := json.Marshal(v)
			if j, dup := seen[string(key)]; dup {
				fail("duplicate %s = %s  (items %d and %d)", a.UniqueBy, key, j, i)
			} else {
				seen[string(key)] = i
			}
		}
	}
	if a.Sorted != nil {
		for i := 1; i < len(items); i++ {
			prev, ok1 := a.Sorted.Get(items[i-1])
			cur, ok2 := a.Sorted.Get(items[i])
			if !ok1 || !ok2 {
				fail("items %d-%d  missing %s", i-1, i, a.SortedBy)
				break
			}
			c, ok := order(prev, cur)
			if !ok {
				fail("items %d-%d  %s values %s and %s are not comparable", i-1, i, a.SortedBy, match.Show(prev), match.Show(cur))
				break
			}
			if (a.Order == "asc" && c > 0) || (a.Order == "desc" && c < 0) {
				fail("items %d-%d  not %s by %s: %s then %s", i-1, i, a.Order, a.SortedBy, match.Show(prev), match.Show(cur))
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
