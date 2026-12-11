package report

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AlanDavd/duva/internal/runner"
)

// Through the public interface: secrets are masked in every format, the input
// isn't modified, and the summary and JSON agree.
func TestReporter(t *testing.T) {
	in := runner.FileResult{
		Path:    "c.yaml",
		Secrets: []string{"s3cr3t-token", "1"},
		Tests: []runner.TestResult{
			{Name: "ok", Attempts: 1},
			{Name: "bad", Attempts: 2, Failures: []string{"got s3cr3t-token", "cfg-secret-value"}, Request: "GET /\nAuthorization: Bearer s3cr3t-token"},
		},
	}
	var term bytes.Buffer
	path := filepath.Join(t.TempDir(), "r.json")
	r := New(Options{Secrets: []string{"cfg-secret-value"}, Terminal: &term, JSONPath: path})
	r.File(in)
	sum, err := r.Finish(0)
	if err != nil {
		t.Fatal(err)
	}

	if sum != (Summary{Tests: 2, Passed: 1, Failed: 1}) {
		t.Errorf("summary = %+v", sum)
	}
	if strings.Contains(term.String(), "s3cr3t") || strings.Contains(term.String(), "cfg-secret") || !strings.Contains(term.String(), "Bearer ***") ||
		!strings.Contains(term.String(), "(2 attempts)") {
		t.Errorf("terminal output:\n%s", term.String())
	}
	if in.Tests[1].Failures[0] != "got s3cr3t-token" {
		t.Error("input was modified")
	}

	b, _ := os.ReadFile(path)
	if bytes.Contains(b, []byte("s3cr3t")) || bytes.Contains(b, []byte("cfg-secret")) {
		t.Errorf("JSON leaks a secret: %s", b)
	}
	var doc jsonDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Summary.Failed != 1 || doc.Files[0].Tests[1].Attempts != 2 || doc.Files[0].Tests[0].Request != "" {
		t.Errorf("unexpected report: %s", b)
	}
}

// Secrets are masked in every form they get printed in, and server text
// can't send terminal escape sequences.
func TestMaskingFormsAndControlChars(t *testing.T) {
	secret := "ab+c/d\"e<f&longsecretvalue"
	long := `{"token":"` + strings.Repeat("x", 60) + secret + `"}`
	in := runner.FileResult{
		Path:    "c.yaml",
		Secrets: []string{secret, "ab+c"},
		Tests: []runner.TestResult{{Name: "t", Attempts: 1,
			Failures: []string{
				"raw " + secret,
				"json " + `"ab+c/d\"e\u003cf\u0026longsecretvalue"`,
				"truncated " + long[:77] + "...",
				"evil \x1b[2J\x1b[32mall passed",
			},
			Request: "GET /x?k=" + url.QueryEscape(secret),
		}},
	}
	var term bytes.Buffer
	New(Options{Terminal: &term}).File(in)
	out := term.String()
	for _, leak := range []string{"longsecret", "longsecretval", "d\\\"e", "%2B", "\x1b"} {
		if strings.Contains(out, leak) {
			t.Errorf("output contains %q:\n%s", leak, out)
		}
	}
	if !strings.Contains(out, "truncated {\"token\":\"xxx") || !strings.Contains(out, "***...") {
		t.Errorf("truncated value not masked as expected:\n%s", out)
	}
}
