package report

import (
	"encoding/json"
	"os"
	"time"

	"duva/internal/runner"
)

// JSON collects results and writes them as one document at the end of a run.
type JSON struct {
	files []jsonFile
}

type jsonDoc struct {
	Summary struct {
		Tests      int   `json:"tests"`
		Passed     int   `json:"passed"`
		Failed     int   `json:"failed"`
		DurationMS int64 `json:"duration_ms"`
	} `json:"summary"`
	Files []jsonFile `json:"files"`
}

type jsonFile struct {
	Path  string     `json:"path"`
	Tests []jsonTest `json:"tests"`
}

type jsonTest struct {
	Name       string   `json:"name"`
	Passed     bool     `json:"passed"`
	DurationMS int64    `json:"duration_ms"`
	Attempts   int      `json:"attempts"`
	Failures   []string `json:"failures"`
	Request    string   `json:"request,omitempty"` // only on failure
}

// File records one file's results. f must already be masked.
func (j *JSON) File(f runner.FileResult) {
	jf := jsonFile{Path: f.Path, Tests: []jsonTest{}}
	for _, tr := range f.Tests {
		jt := jsonTest{
			Name: tr.Name, Passed: len(tr.Failures) == 0, DurationMS: tr.Duration.Milliseconds(),
			Attempts: tr.Attempts, Failures: tr.Failures,
		}
		if jt.Failures == nil {
			jt.Failures = []string{}
		}
		if !jt.Passed {
			jt.Request = tr.Request
		}
		jf.Tests = append(jf.Tests, jt)
	}
	j.files = append(j.files, jf)
}

// Write saves the report to path ("-" = stdout).
func (j *JSON) Write(path string, elapsed time.Duration) error {
	doc := jsonDoc{Files: j.files}
	for _, f := range j.files {
		for _, t := range f.Tests {
			doc.Summary.Tests++
			if t.Passed {
				doc.Summary.Passed++
			} else {
				doc.Summary.Failed++
			}
		}
	}
	doc.Summary.DurationMS = elapsed.Milliseconds()
	if doc.Files == nil {
		doc.Files = []jsonFile{}
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if path == "-" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
