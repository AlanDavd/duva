package runner

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"duva/internal/contract"
	"duva/internal/match"
	"duva/internal/transport"
)

// check evaluates one set of assertions against a response and returns
// human-readable failures (empty = pass).
func check(a *contract.Assertions, resp *transport.Response, strict bool) []string {
	var out []string
	fail := func(format string, args ...any) { out = append(out, fmt.Sprintf(format, args...)) }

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
			} else if got := strings.Join(vals, ", "); got != hdrs[k] {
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
