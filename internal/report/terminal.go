package report

import (
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"

	"github.com/AlanDavd/duva/internal/runner"
)

type terminal struct {
	w     io.Writer
	color bool
}

func (t *terminal) paint(code, s string) string {
	if !t.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (t *terminal) file(f runner.FileResult) {
	fmt.Fprintln(t.w, t.paint("1", printable(f.Path)))
	for _, tr := range f.Tests {
		took := tr.Duration.Round(time.Millisecond).String()
		if tr.Duration < time.Millisecond {
			took = "<1ms"
		}
		meta := t.paint("2", took)
		if len(tr.Failures) == 0 {
			if tr.Attempts > 1 {
				meta += " " + t.paint("33", fmt.Sprintf("(flaky: passed on attempt %d)", tr.Attempts))
			}
			fmt.Fprintf(t.w, "  %s %s  %s\n", t.paint("32", "✓"), tr.Name, meta)
			continue
		}
		if tr.Attempts > 1 {
			meta += " " + t.paint("2", fmt.Sprintf("(%d attempts)", tr.Attempts))
		}
		fmt.Fprintf(t.w, "  %s %s  %s\n", t.paint("31", "✗"), tr.Name, meta)
		for _, f := range tr.Failures {
			fmt.Fprintln(t.w, indent(printable(f), "      "))
		}
		if tr.Request != "" {
			fmt.Fprintln(t.w, t.paint("2", "      request:"))
			fmt.Fprintln(t.w, t.paint("2", indent(printable(tr.Request), "        ")))
		}
	}
}

func (t *terminal) finish(s Summary, elapsed time.Duration) error {
	failed := fmt.Sprintf("%d failed", s.Failed)
	if s.Failed > 0 {
		failed = t.paint("31", failed)
	}
	_, err := fmt.Fprintf(t.w, "\n%d tests, %s, %s  (%s)\n",
		s.Tests, t.paint("32", fmt.Sprintf("%d passed", s.Passed)), failed,
		elapsed.Round(10*time.Millisecond))
	return err
}

// printable escapes control characters (except newline and tab) so text from
// the server, such as an error body, can't send terminal escape sequences.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return '\uFFFD'
	}, s)
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(s, "\n", "\n"+prefix)
}
