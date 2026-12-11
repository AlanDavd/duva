// Package report turns run results into output for humans and machines.
//
// The interface is New(Options) → Reporter. Secret masking, pass/fail
// counting and fan-out to every output format happen inside, so no format
// can forget to mask. Terminal and JSON are adapters behind the internal
// sink seam; adding JUnit means adding a sink.
package report

import (
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/AlanDavd/duva/internal/runner"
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

// mask returns a copy of f with every secret replaced by ***. The input is
// not modified. A secret is masked however it was printed: raw, URL-encoded
// (query strings), JSON-escaped (bodies), or cut off by a truncated value.
func mask(f runner.FileResult) runner.FileResult {
	forms := secretForms(f.Secrets)
	out := f
	out.Secrets = nil
	if len(forms) == 0 {
		return out
	}
	pairs := make([]string, 0, 2*len(forms))
	for _, s := range forms {
		pairs = append(pairs, s, "***")
	}
	r := strings.NewReplacer(pairs...)
	hide := func(s string) string {
		// match.Show truncates long values with "...": hide a secret's prefix
		// there first, before a shorter secret inside it is replaced.
		if strings.Contains(s, "...") {
			for _, f := range forms {
				for k := len(f) - 1; k >= minSecret; k-- {
					s = strings.ReplaceAll(s, f[:k]+"...", "***...")
				}
			}
		}
		return r.Replace(s)
	}
	out.Tests = make([]runner.TestResult, len(f.Tests))
	for i, tr := range f.Tests {
		tr.Request = hide(tr.Request)
		tr.Failures = make([]string, len(f.Tests[i].Failures))
		for j, msg := range f.Tests[i].Failures {
			tr.Failures[j] = hide(msg)
		}
		out.Tests[i] = tr
	}
	return out
}

// minSecret: shorter values aren't masked (masking "1" would mangle all output).
const minSecret = 4

// secretForms returns every printed form of the secrets, longest first, so a
// secret that contains another is replaced whole.
func secretForms(secrets []string) []string {
	seen := map[string]bool{}
	var forms []string
	for _, s := range secrets {
		if len(s) < minSecret {
			continue
		}
		j, _ := json.Marshal(s)
		for _, f := range []string{s, url.QueryEscape(s), url.PathEscape(s), string(j[1 : len(j)-1])} {
			if !seen[f] {
				seen[f] = true
				forms = append(forms, f)
			}
		}
	}
	sort.Slice(forms, func(a, b int) bool { return len(forms[a]) > len(forms[b]) })
	return forms
}
