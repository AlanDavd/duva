// Package runner executes contract tests: files in parallel, the tests inside
// a file serially and in order, with retries.
//
// The interface is New(client) → Runner.Run. The runner knows nothing about
// protocols (transport.Client) or about what makes a response correct
// (contract.Verifier); it only schedules, retries and collects results.
package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/AlanDavd/duva/internal/contract"
	"github.com/AlanDavd/duva/internal/transport"
)

type TestResult struct {
	Name     string
	Failures []string // empty = passed
	Request  string   // last request sent, for reproducing a failure
	Duration time.Duration
	Attempts int // > 1 when retries were used
}

type FileResult struct {
	Path    string
	Secrets []string // values reporters must mask
	Tests   []TestResult
}

type Runner interface {
	// Run first checks every request against the client without touching the
	// network; if any is invalid it returns the errors and sends nothing.
	// Otherwise it runs the tests and calls onFile for each file, in input
	// order, as soon as that file and all earlier ones have finished. Test
	// failures are results, not errors.
	Run(ctx context.Context, files []*contract.File, onFile func(FileResult)) error
}

// New returns a Runner that sends requests through client, with up to
// concurrency files in flight.
func New(client transport.Client, concurrency int) Runner {
	return &runner{client: client, concurrency: max(concurrency, 1)}
}

type runner struct {
	client      transport.Client
	concurrency int
}

// retryDelay grows linearly per attempt.
// shortcut: fixed linear backoff, add retry_delay to config if environments need tuning.
var retryDelay = 500 * time.Millisecond

func (r *runner) Run(ctx context.Context, files []*contract.File, onFile func(FileResult)) error {
	var errs []error
	seen := map[string]bool{} // one config problem (e.g. no grpc.address) would repeat per test
	for _, f := range files {
		for _, t := range f.Tests {
			if err := r.client.Check(t.Request); err != nil && !seen[err.Error()] {
				seen[err.Error()] = true
				errs = append(errs, fmt.Errorf("%s: %s: %w", f.Path, t.Name, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}

	done := make([]chan FileResult, len(files))
	sem := make(chan struct{}, r.concurrency)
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
	return nil
}

func (r *runner) runFile(ctx context.Context, f *contract.File) FileResult {
	res := FileResult{Path: f.Path, Secrets: f.Secrets}
	for _, t := range f.Tests {
		start := time.Now()
		var tr TestResult
		for attempt := 1; ; attempt++ {
			tr = r.runTest(ctx, t)
			tr.Attempts = attempt
			if len(tr.Failures) == 0 || attempt > t.Retries || !sleep(ctx, retryDelay*time.Duration(attempt)) {
				break
			}
		}
		tr.Name, tr.Duration = t.Name, time.Since(start)
		res.Tests = append(res.Tests, tr)
	}
	res.Secrets = append(slices.Clip(res.Secrets), r.client.Secrets()...) // e.g. an OAuth2 token echoed in a body
	return res
}

// runTest sends the request (following pagination) until the verifier
// reports failures or has no more pages.
func (r *runner) runTest(ctx context.Context, t *contract.Test) TestResult {
	call, err := r.client.Call(t.Request)
	if err != nil {
		return TestResult{Failures: []string{err.Error()}}
	}
	v := t.Verifier()
	for {
		resp, err := call.Send(ctx)
		if err != nil {
			return TestResult{Failures: []string{err.Error()}, Request: call.String()}
		}
		failures, next, more := v.Check(resp)
		if len(failures) > 0 || !more {
			return TestResult{Failures: failures, Request: call.String()}
		}
		call.SetCursor(next)
	}
}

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
