// Package contract turns contract files into tests that can be run.
//
// The interface is Load/LoadAll → File → Test. A Test is data (name, tags,
// retries, the request to send) plus a Verifier that decides whether the
// responses honour the contract. Everything about YAML, schemas, matchers,
// strictness rules and pagination checks is implementation.
//
// Everything that can be checked without the network is checked at load time,
// so a bad file fails before any request is sent.
package contract

import (
	"errors"
	"slices"

	"github.com/AlanDavd/duva/internal/transport"
)

// Defaults come from duva.yaml and apply unless a file or test overrides them.
type Defaults struct {
	Strict  bool
	Retries int
}

type File struct {
	Path    string
	Secrets []string // values substituted from ${ENV}; reporters mask them
	Tests   []*Test
}

type Test struct {
	Name    string
	Tags    []string // the file's tags plus the test's own
	Retries int      // extra attempts after a failure
	Request transport.Request

	expect *expectation
}

// Verifier checks the responses of one run of a test. Use a new Verifier for
// every run, retries included.
type Verifier interface {
	// Check evaluates the next response. A non-empty failures means the test
	// failed: stop. Otherwise more reports whether the test paginates on, with
	// next being the cursor to send (see transport.Call.SetCursor).
	Check(resp *transport.Response) (failures []string, next any, more bool)
}

func (t *Test) Verifier() Verifier { return &verifier{e: t.expect} }

// LoadAll loads every file and reports all errors at once.
func LoadAll(paths []string, d Defaults) ([]*File, error) {
	var files []*File
	var errs []error
	for _, p := range paths {
		f, err := Load(p, d)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		files = append(files, f)
	}
	return files, errors.Join(errs...)
}

// Select keeps the tests tagged with any of tags (file or test tags). Files
// left without tests are dropped. No tags selects everything.
func Select(files []*File, tags []string) []*File {
	if len(tags) == 0 {
		return files
	}
	var out []*File
	for _, f := range files {
		var tests []*Test
		for _, t := range f.Tests {
			if slices.ContainsFunc(tags, func(tag string) bool { return slices.Contains(t.Tags, tag) }) {
				tests = append(tests, t)
			}
		}
		if len(tests) > 0 {
			cp := *f
			cp.Tests = tests
			out = append(out, &cp)
		}
	}
	return out
}
