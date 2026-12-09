// Package runner executes contract files: files in parallel, tests inside a
// file serially and in order.
package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"duva/internal/config"
	"duva/internal/contract"
	"duva/internal/match"
	"duva/internal/transport"
)

type TestResult struct {
	Name     string
	Failures []string
	Request  string // last request sent, shown on failure
	Duration time.Duration
	Attempts int // > 1 when retries were used
}

type FileResult struct {
	Path    string
	Secrets []string
	Tests   []TestResult
}

type Runner struct {
	cfg  *config.Config
	http *transport.HTTP
	grpc *transport.GRPC
}

// Select keeps only tests whose file or test tags intersect tags. Files left
// with no tests are dropped. Empty tags selects everything.
func Select(files []*contract.File, tags []string) []*contract.File {
	if len(tags) == 0 {
		return files
	}
	var out []*contract.File
	for _, f := range files {
		var tests []*contract.Test
		for _, t := range f.Tests {
			if slices.ContainsFunc(tags, func(tag string) bool {
				return slices.Contains(f.Tags, tag) || slices.Contains(t.Tags, tag)
			}) {
				tests = append(tests, t)
			}
		}
		if len(tests) > 0 {
			cp := *f
			cp.Tests = tests
			out = append(out, &cp)
		}
	}
	return out
}

// New sets up only the transports the selected tests use and checks every gRPC
// method against the proto files, so config problems surface before any request.
func New(ctx context.Context, cfg *config.Config, files []*contract.File) (*Runner, error) {
	r := &Runner{cfg: cfg}
	var errs []error
	for _, f := range files {
		for _, t := range f.Tests {
			switch {
			case t.HTTP != nil && r.http == nil:
				if cfg.HTTP.BaseURL == "" {
					return nil, errors.New("http tests found but http.base_url is not set in config")
				}
				r.http = transport.NewHTTP(cfg.HTTP.BaseURL, cfg.HTTP.Timeout)
			case t.GRPC != nil && r.grpc == nil:
				if cfg.GRPC.Address == "" {
					return nil, errors.New("grpc tests found but grpc.address is not set in config")
				}
				g, err := transport.NewGRPC(ctx, transport.GRPCOptions{
					Address: cfg.GRPC.Address, TLS: cfg.GRPC.TLS, Timeout: cfg.GRPC.Timeout,
					ProtoPaths: cfg.GRPC.ProtoPaths, ProtoFiles: cfg.GRPC.ProtoFiles,
				})
				if err != nil {
					return nil, err
				}
				r.grpc = g
			}
			if t.GRPC != nil {
				if _, err := r.grpc.Method(t.GRPC.Method); err != nil {
					errs = append(errs, fmt.Errorf("%s: %s: %w", f.Path, t.Name, err))
				}
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func (r *Runner) Close() {
	if r.grpc != nil {
		r.grpc.Close()
	}
}

// Run executes files with up to concurrency files in flight and calls onFile
// for each file in input order, as soon as it and all earlier files finish.
func (r *Runner) Run(ctx context.Context, files []*contract.File, concurrency int, onFile func(FileResult)) {
	done := make([]chan FileResult, len(files))
	sem := make(chan struct{}, max(concurrency, 1))
	var wg sync.WaitGroup
	for i, f := range files {
		done[i] = make(chan FileResult, 1)
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			done[i] <- r.runFile(ctx, f)
		})
	}
	for _, ch := range done {
		onFile(<-ch)
	}
	wg.Wait()
}

func (r *Runner) runFile(ctx context.Context, f *contract.File) FileResult {
	res := FileResult{Path: f.Path, Secrets: f.Secrets}
	strict := r.cfg.Defaults.Strict
	if f.Strict != nil {
		strict = *f.Strict
	}
	for _, t := range f.Tests {
		retries := r.cfg.Defaults.Retries
		if t.Retries != nil {
			retries = *t.Retries
		}
		start := time.Now()
		var tr TestResult
		for attempt := 1; ; attempt++ {
			tr = r.runTest(ctx, t, strict)
			tr.Attempts = attempt
			if len(tr.Failures) == 0 || attempt > retries || !sleep(ctx, retryDelay*time.Duration(attempt)) {
				break
			}
		}
		tr.Name, tr.Duration = t.Name, time.Since(start)
		res.Tests = append(res.Tests, tr)
	}
	return res
}

// retryDelay grows linearly per attempt.
// shortcut: fixed linear backoff, add retry_delay to config if environments need tuning.
var retryDelay = 500 * time.Millisecond

// sleep waits d, returning false if ctx is cancelled first.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (r *Runner) runTest(ctx context.Context, t *contract.Test, strict bool) TestResult {
	if t.Expect.Strict != nil {
		strict = *t.Expect.Strict
	}
	send, setNext, describe, err := r.prepare(t)
	if err != nil {
		return TestResult{Failures: []string{err.Error()}}
	}
	if t.Paginate == nil {
		resp, err := send(ctx)
		if err != nil {
			return TestResult{Failures: []string{err.Error()}, Request: describe()}
		}
		return TestResult{Failures: check(&t.Expect.Assertions, resp, strict), Request: describe()}
	}

	p, all := t.Paginate, t.Expect.AllItems
	var items []any
	var firstBody any
	for page := 1; ; page++ {
		fail := func(msgs ...string) TestResult {
			for i, m := range msgs {
				msgs[i] = fmt.Sprintf("page %d: %s", page, m)
			}
			return TestResult{Failures: msgs, Request: describe()}
		}
		resp, err := send(ctx)
		if err != nil {
			return fail(err.Error())
		}
		next, ok := p.From.Get(resp.Body)
		last := !ok || next == nil || next == ""
		var failures []string
		if all != nil {
			v, ok := all.Items.Get(resp.Body)
			arr, isArr := v.([]any)
			if !ok || !isArr {
				failures = append(failures, fmt.Sprintf("%s  expected array (all_items), got %s", all.Path, match.Show(v)))
			}
			items = append(items, arr...)
			if page == 1 {
				firstBody = resp.Body
			}
		}
		if t.Expect.EachPage != nil {
			failures = check(t.Expect.EachPage, resp, strict)
		}
		if last && t.Expect.LastPage != nil {
			failures = append(failures, check(t.Expect.LastPage, resp, strict)...)
		}
		if len(failures) > 0 {
			return fail(failures...)
		}
		if last {
			if all != nil {
				if f := checkAllItems(all, items, firstBody); len(f) > 0 {
					return TestResult{Failures: f, Request: describe()}
				}
			}
			return TestResult{}
		}
		if page == p.MaxPages {
			return fail(fmt.Sprintf("still paginating after max_pages (%d); next %s = %s", p.MaxPages, p.NextFrom, match.Show(next)))
		}
		setNext(next)
	}
}

type sendFunc func(context.Context) (*transport.Response, error)

// prepare builds a mutable copy of the test's request and returns closures to
// send it, set the pagination token on it, and describe it.
func (r *Runner) prepare(t *contract.Test) (send sendFunc, setNext func(any), describe func() string, err error) {
	target := ""
	if t.Paginate != nil {
		target = t.Paginate.NextTo
	}
	if h := t.HTTP; h != nil {
		call := &transport.HTTPCall{
			Method: h.Method, Path: h.Path, RawBody: h.RawBody,
			Query: clone(h.Query), Headers: clone(h.Headers),
		}
		if h.Body.Kind != 0 {
			if err := h.Body.Decode(&call.Body); err != nil {
				return nil, nil, nil, err
			}
			call.HasBody = true
		}
		send = func(ctx context.Context) (*transport.Response, error) { return r.http.Do(ctx, call) }
		describe = func() string { return call.Describe(r.http.BaseURL) }
		setNext = func(v any) {
			kind, name, _ := strings.Cut(target, ".")
			switch kind {
			case "query":
				call.Query[name] = scalar(v)
			case "header":
				call.Headers[name] = scalar(v)
			case "body":
				call.Body, call.HasBody = setPath(call.Body, name, v), true
			}
		}
		return send, setNext, describe, nil
	}

	g := t.GRPC
	call := &transport.GRPCCall{Method: g.Method, Metadata: clone(g.Metadata)}
	if g.Request.Kind != 0 {
		if err := g.Request.Decode(&call.Request); err != nil {
			return nil, nil, nil, err
		}
	}
	send = func(ctx context.Context) (*transport.Response, error) { return r.grpc.Do(ctx, call) }
	describe = func() string { return call.Describe(r.grpc.Address) }
	setNext = func(v any) {
		_, path, _ := strings.Cut(target, ".")
		call.Request = setPath(call.Request, path, v)
	}
	return send, setNext, describe, nil
}

func clone(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func scalar(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v) // json.Number, bool
}

// setPath sets a dotted path in a JSON-shaped object, creating objects as
// needed, and returns the (possibly new) root.
func setPath(root any, dotted string, v any) any {
	m, ok := root.(map[string]any)
	if !ok {
		m = map[string]any{}
	}
	key, rest, nested := strings.Cut(dotted, ".")
	if nested {
		m[key] = setPath(m[key], rest, v)
	} else {
		m[key] = v
	}
	return m
}
