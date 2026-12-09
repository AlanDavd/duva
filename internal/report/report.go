// Package report prints results for humans (Terminal) and machines (JSON).
package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"duva/internal/runner"
)

// Mask returns a copy of f with every value substituted from ${ENV} in that
// file replaced by ***. Every reporter gets masked results.
func Mask(f runner.FileResult) runner.FileResult {
	var pairs []string
	for _, s := range f.Secrets {
		// shortcut: values under 4 chars aren't masked (masking "1" would mangle all output).
		if len(s) >= 4 {
			pairs = append(pairs, s, "***")
		}
	}
	if len(pairs) == 0 {
		return f
	}
	mask := strings.NewReplacer(pairs...)
	out := f
	out.Secrets = nil
	out.Tests = make([]runner.TestResult, len(f.Tests))
	for i, tr := range f.Tests {
		tr.Request = mask.Replace(tr.Request)
		tr.Failures = make([]string, len(f.Tests[i].Failures))
		for j, msg := range f.Tests[i].Failures {
			tr.Failures[j] = mask.Replace(msg)
		}
		out.Tests[i] = tr
	}
	return out
}

type Terminal struct {
	W              io.Writer
	Color          bool
	Passed, Failed int
}

func (t *Terminal) paint(code, s string) string {
	if !t.Color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

// File prints one file's results. f must already be masked.
func (t *Terminal) File(f runner.FileResult) {
	fmt.Fprintln(t.W, t.paint("1", f.Path))
	for _, tr := range f.Tests {
		took := tr.Duration.Round(time.Millisecond).String()
		if tr.Duration < time.Millisecond {
			took = "<1ms"
		}
		meta := t.paint("2", took)
		if len(tr.Failures) == 0 {
			t.Passed++
			if tr.Attempts > 1 {
				meta += " " + t.paint("33", fmt.Sprintf("(flaky: passed on attempt %d)", tr.Attempts))
			}
			fmt.Fprintf(t.W, "  %s %s  %s\n", t.paint("32", "✓"), tr.Name, meta)
			continue
		}
		t.Failed++
		if tr.Attempts > 1 {
			meta += " " + t.paint("2", fmt.Sprintf("(%d attempts)", tr.Attempts))
		}
		fmt.Fprintf(t.W, "  %s %s  %s\n", t.paint("31", "✗"), tr.Name, meta)
		for _, f := range tr.Failures {
			fmt.Fprintln(t.W, indent(f, "      "))
		}
		if tr.Request != "" {
			fmt.Fprintln(t.W, t.paint("2", "      request:"))
			fmt.Fprintln(t.W, t.paint("2", indent(tr.Request, "        ")))
		}
	}
}

func (t *Terminal) Summary(elapsed time.Duration) {
	failed := fmt.Sprintf("%d failed", t.Failed)
	if t.Failed > 0 {
		failed = t.paint("31", failed)
	}
	fmt.Fprintf(t.W, "\n%d tests, %s, %s  (%s)\n",
		t.Passed+t.Failed, t.paint("32", fmt.Sprintf("%d passed", t.Passed)), failed,
		elapsed.Round(10*time.Millisecond))
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}
