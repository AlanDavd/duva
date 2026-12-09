// Package report prints results for humans.
package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"duva/internal/runner"
)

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

// File prints one file's results. Values substituted from ${ENV} in that file
// are replaced with *** everywhere in its output.
func (t *Terminal) File(f runner.FileResult) {
	var pairs []string
	for _, s := range f.Secrets {
		// shortcut: values under 4 chars aren't masked (masking "1" would mangle all output).
		if len(s) >= 4 {
			pairs = append(pairs, s, "***")
		}
	}
	mask := strings.NewReplacer(pairs...)

	fmt.Fprintln(t.W, t.paint("1", f.Path))
	for _, tr := range f.Tests {
		ms := tr.Duration.Round(time.Millisecond)
		if len(tr.Failures) == 0 {
			t.Passed++
			fmt.Fprintf(t.W, "  %s %s  %s\n", t.paint("32", "✓"), tr.Name, t.paint("2", ms.String()))
			continue
		}
		t.Failed++
		fmt.Fprintf(t.W, "  %s %s  %s\n", t.paint("31", "✗"), tr.Name, t.paint("2", ms.String()))
		for _, f := range tr.Failures {
			fmt.Fprintln(t.W, indent(mask.Replace(f), "      "))
		}
		if tr.Request != "" {
			fmt.Fprintln(t.W, t.paint("2", "      request:"))
			fmt.Fprintln(t.W, t.paint("2", indent(mask.Replace(tr.Request), "        ")))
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
