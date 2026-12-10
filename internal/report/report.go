// Package report turns run results into output for humans and machines.
//
// The interface is New(Options) → Reporter. Secret masking, pass/fail
// counting and fan-out to every output format happen inside, so no format
// can forget to mask. Terminal and JSON are adapters behind the internal
// sink seam; adding JUnit means adding a sink.
package report

import (
	"io"
	"slices"
	"strings"
	"time"

	"duva/internal/runner"
)

type Reporter interface {
	// File records one file's results. Call it in file order.
	File(runner.FileResult)
	// Finish prints the summary and writes file-based reports.
	Finish(elapsed time.Duration) (Summary, error)
}

type Summary struct {
	Tests, Passed, Failed int
}

type Options struct {
	Secrets  []string  // masked in every file, on top of each file's own (config ${ENV} values)
	Terminal io.Writer // human output
	Color    bool      // ANSI colours on Terminal
	JSONPath string    // also write a JSON report here; "-" = stdout; "" = none
}

func New(o Options) Reporter {
	r := &reporter{secrets: o.Secrets, sinks: []sink{&terminal{w: o.Terminal, color: o.Color}}}
	if o.JSONPath != "" {
		r.sinks = append(r.sinks, &jsonReport{path: o.JSONPath})
	}
	return r
}

// sink is the internal seam: one adapter per output format. Results reach
// sinks already masked.
type sink interface {
	file(runner.FileResult)
	finish(Summary, time.Duration) error
}

type reporter struct {
	secrets []string
	sinks   []sink
	summary Summary
}

func (r *reporter) File(f runner.FileResult) {
	f.Secrets = append(slices.Clip(f.Secrets), r.secrets...)
	f = mask(f)
	for _, t := range f.Tests {
		r.summary.Tests++
		if len(t.Failures) == 0 {
			r.summary.Passed++
		} else {
			r.summary.Failed++
		}
	}
	for _, s := range r.sinks {
		s.file(f)
	}
}

func (r *reporter) Finish(elapsed time.Duration) (Summary, error) {
	for _, s := range r.sinks {
		if err := s.finish(r.summary, elapsed); err != nil {
			return r.summary, err
		}
	}
	return r.summary, nil
}

// mask returns a copy of f with every value substituted from ${ENV} in that
// file replaced by ***. The input is not modified.
func mask(f runner.FileResult) runner.FileResult {
	var pairs []string
	for _, s := range f.Secrets {
		// shortcut: values under 4 chars aren't masked (masking "1" would mangle all output).
		if len(s) >= 4 {
			pairs = append(pairs, s, "***")
		}
	}
	out := f
	out.Secrets = nil
	if len(pairs) == 0 {
		return out
	}
	r := strings.NewReplacer(pairs...)
	out.Tests = make([]runner.TestResult, len(f.Tests))
	for i, tr := range f.Tests {
		tr.Request = r.Replace(tr.Request)
		tr.Failures = make([]string, len(f.Tests[i].Failures))
		for j, msg := range f.Tests[i].Failures {
			tr.Failures[j] = r.Replace(msg)
		}
		out.Tests[i] = tr
	}
	return out
}
