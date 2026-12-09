package report

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"duva/internal/runner"
)

func TestMaskAndJSON(t *testing.T) {
	in := runner.FileResult{
		Path:    "c.yaml",
		Secrets: []string{"s3cr3t-token", "1"},
		Tests: []runner.TestResult{
			{Name: "ok", Attempts: 1},
			{Name: "bad", Attempts: 2, Failures: []string{"got s3cr3t-token"}, Request: "GET /\nAuthorization: Bearer s3cr3t-token"},
		},
	}
	m := Mask(in)
	if m.Tests[1].Failures[0] != "got ***" || m.Tests[1].Request != "GET /\nAuthorization: Bearer ***" {
		t.Errorf("not masked: %+v", m.Tests[1])
	}
	if in.Tests[1].Failures[0] != "got s3cr3t-token" {
		t.Error("Mask modified its input")
	}

	var j JSON
	j.File(m)
	path := filepath.Join(t.TempDir(), "r.json")
	if err := j.Write(path, 0); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var doc jsonDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	s := doc.Summary
	if s.Tests != 2 || s.Passed != 1 || s.Failed != 1 || doc.Files[0].Tests[1].Attempts != 2 || doc.Files[0].Tests[0].Request != "" {
		t.Errorf("unexpected report: %s", b)
	}
}
