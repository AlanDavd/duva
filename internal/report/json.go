package report

import (
	"encoding/json"
	"os"
	"time"

	"github.com/AlanDavd/duva/internal/runner"
)

// jsonReport collects results and writes one document when the run finishes.
type jsonReport struct {
	path  string // "-" = stdout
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

func (j *jsonReport) file(f runner.FileResult) {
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

func (j *jsonReport) finish(s Summary, elapsed time.Duration) error {
	doc := jsonDoc{Files: j.files}
	if doc.Files == nil {
		doc.Files = []jsonFile{}
	}
	doc.Summary.Tests, doc.Summary.Passed, doc.Summary.Failed = s.Tests, s.Passed, s.Failed
	doc.Summary.DurationMS = elapsed.Milliseconds()
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if j.path == "-" {
		_, err = os.Stdout.Write(b)
		return err
	}
	return os.WriteFile(j.path, b, 0o644)
}
