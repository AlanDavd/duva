// Package contract parses and validates contract files. Everything that can be
// checked without the network is checked here, so a bad file fails with exit 2
// before any request is sent.
package contract

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"duva/internal/config"
	"duva/internal/match"
)

type File struct {
	Path    string   `yaml:"-"`
	Secrets []string `yaml:"-"` // values substituted from ${ENV}, masked in reports
	Tags    []string `yaml:"tags"`
	Strict  *bool    `yaml:"strict"`
	Tests   []*Test  `yaml:"tests"`
}

type Test struct {
	Name     string       `yaml:"name"`
	Tags     []string     `yaml:"tags"`
	HTTP     *HTTPRequest `yaml:"http"`
	GRPC     *GRPCRequest `yaml:"grpc"`
	Paginate *Paginate    `yaml:"paginate"`
	Retries  *int         `yaml:"retries"` // overrides duva.yaml defaults.retries
	Expect   Expect       `yaml:"expect"`
}

type HTTPRequest struct {
	Method  string            `yaml:"method"`
	Path    string            `yaml:"path"`
	Query   map[string]string `yaml:"query"`
	Headers map[string]string `yaml:"headers"`
	Body    yaml.Node         `yaml:"body"` // Node, not any: tells "absent" from "null"
	RawBody *string           `yaml:"raw_body"`
}

type GRPCRequest struct {
	Method   string            `yaml:"method"` // pkg.Service/Method
	Metadata map[string]string `yaml:"metadata"`
	Request  yaml.Node         `yaml:"request"`
}

type Paginate struct {
	NextFrom string `yaml:"next_from"`
	NextTo   string `yaml:"next_to"`
	MaxPages int    `yaml:"max_pages"`

	From match.Path `yaml:"-"`
}

type Expect struct {
	Assertions `yaml:",inline"`
	EachPage   *Assertions `yaml:"each_page"`
	LastPage   *Assertions `yaml:"last_page"`
	AllItems   *AllItems   `yaml:"all_items"`
}

// AllItems checks the items of every page combined (needs paginate).
type AllItems struct {
	Path      string `yaml:"path"`       // items array in each page, e.g. $.items
	Count     *int   `yaml:"count"`      // exact total
	CountFrom string `yaml:"count_from"` // total must equal this field of the first page
	UniqueBy  string `yaml:"unique_by"`  // path inside an item; no duplicates across pages
	SortedBy  string `yaml:"sorted_by"`  // path inside an item; items ordered across pages
	Order     string `yaml:"order"`      // asc (default) | desc

	Items, CountFromPath, Unique, Sorted match.Path `yaml:"-"`
}

type Assertions struct {
	Status   int               `yaml:"status"`
	Code     string            `yaml:"code"`
	Message  *string           `yaml:"message"`
	Headers  map[string]string `yaml:"headers"`
	Metadata map[string]string `yaml:"metadata"`
	Body     yaml.Node         `yaml:"body"`
	Schema   string            `yaml:"schema"`
	Ignore   []string          `yaml:"ignore"`
	Strict   *bool             `yaml:"strict"`
	// MaxLatency fails the test when the response takes longer.
	MaxLatency time.Duration `yaml:"max_latency"`
	MaxItems   *struct {
		Path  string `yaml:"path"`
		Count int    `yaml:"count"`
	} `yaml:"max_items"`

	// Filled by validation.
	HasBody      bool               `yaml:"-"`
	ExpectedBody any                `yaml:"-"` // normalized; copy before mutating
	Compiled     *jsonschema.Schema `yaml:"-"`
	IgnorePaths  []match.Path       `yaml:"-"`
	MaxItemsPath match.Path         `yaml:"-"`
}

func (a *Assertions) empty() bool {
	return a.Status == 0 && a.Code == "" && a.Message == nil && len(a.Headers) == 0 &&
		len(a.Metadata) == 0 && a.Body.Kind == 0 && a.Schema == "" && a.MaxItems == nil && a.MaxLatency == 0
}

const (
	DefaultMaxPages = 100
	MaxRetries      = 10
)

// Load parses and validates one contract file.
func Load(path string) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &File{Path: path}
	if f.Secrets, err = config.Decode(data, f); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(f.Tests) == 0 {
		return nil, fmt.Errorf("%s: no tests", path)
	}
	var errs []error
	for i, t := range f.Tests {
		if err := t.validate(filepath.Dir(path)); err != nil {
			name := t.Name
			if name == "" {
				name = fmt.Sprintf("tests[%d]", i)
			}
			errs = append(errs, fmt.Errorf("%s: %s: %w", path, name, err))
		}
	}
	return f, errors.Join(errs...)
}

func (t *Test) validate(dir string) error {
	if t.Name == "" {
		return errors.New("name is required")
	}
	if (t.HTTP == nil) == (t.GRPC == nil) {
		return errors.New("exactly one of http or grpc is required")
	}
	if t.HTTP != nil {
		if t.HTTP.Method == "" || t.HTTP.Path == "" {
			return errors.New("http.method and http.path are required")
		}
		t.HTTP.Method = strings.ToUpper(t.HTTP.Method)
		if t.HTTP.Body.Kind != 0 && t.HTTP.RawBody != nil {
			return errors.New("use http.body or http.raw_body, not both")
		}
	}
	if t.GRPC != nil {
		if svc, m, ok := strings.Cut(t.GRPC.Method, "/"); !ok || svc == "" || m == "" {
			return fmt.Errorf("grpc.method %q must be package.Service/Method", t.GRPC.Method)
		}
	}

	if t.Retries != nil && (*t.Retries < 0 || *t.Retries > MaxRetries) {
		return fmt.Errorf("retries must be between 0 and %d", MaxRetries)
	}
	if t.Paginate != nil {
		p := t.Paginate
		var err error
		if p.From, err = parsePlainPath(p.NextFrom, "paginate.next_from"); err != nil {
			return err
		}
		prefixes := []string{"query.", "header.", "body."}
		if t.GRPC != nil {
			prefixes = []string{"request."}
		}
		if !hasAnyPrefix(p.NextTo, prefixes) {
			return fmt.Errorf("paginate.next_to %q must start with one of %v", p.NextTo, prefixes)
		}
		if p.MaxPages == 0 {
			p.MaxPages = DefaultMaxPages
		}
		if !t.Expect.Assertions.empty() || len(t.Expect.Ignore) > 0 {
			return errors.New("with paginate, put assertions under expect.each_page / expect.last_page")
		}
		if t.Expect.EachPage == nil && t.Expect.LastPage == nil && t.Expect.AllItems == nil {
			return errors.New("expect.each_page, last_page or all_items is required with paginate")
		}
		if ai := t.Expect.AllItems; ai != nil {
			if err := ai.validate(); err != nil {
				return err
			}
		}
	} else if t.Expect.EachPage != nil || t.Expect.LastPage != nil || t.Expect.AllItems != nil {
		return errors.New("each_page / last_page / all_items need a paginate block")
	}

	for _, a := range []*Assertions{&t.Expect.Assertions, t.Expect.EachPage, t.Expect.LastPage} {
		if a == nil || (t.Paginate != nil && a == &t.Expect.Assertions) {
			continue
		}
		if err := a.validate(dir, t.GRPC != nil); err != nil {
			return err
		}
	}
	if t.Paginate == nil && t.Expect.Assertions.empty() {
		return errors.New("expect is empty: a test must assert something")
	}
	return nil
}

func (a *Assertions) validate(dir string, grpc bool) error {
	if grpc {
		if a.Status != 0 || len(a.Headers) > 0 {
			return errors.New("grpc tests use code/message/metadata, not status/headers")
		}
		if a.Code != "" {
			if _, ok := CodeByName[a.Code]; !ok {
				return fmt.Errorf("unknown grpc code %q", a.Code)
			}
		}
	} else if a.Code != "" || a.Message != nil || len(a.Metadata) > 0 {
		return errors.New("http tests use status/headers, not code/message/metadata")
	}

	if a.MaxLatency < 0 {
		return errors.New("max_latency must be positive")
	}
	if a.Body.Kind != 0 {
		var v any
		if err := a.Body.Decode(&v); err != nil {
			return fmt.Errorf("expect.body: %w", err)
		}
		n, err := match.Normalize(v)
		if err != nil {
			// An unquoted {{ uuid }} is a YAML map with a map key, which JSON can't hold.
			return fmt.Errorf("expect.body: %w (matchers must be quoted: \"{{ uuid }}\")", err)
		}
		if err := match.ValidateMatchers(n); err != nil {
			return fmt.Errorf("expect.body: %w", err)
		}
		a.HasBody, a.ExpectedBody = true, n
	}
	for _, hdrs := range []map[string]string{a.Headers, a.Metadata} {
		for _, v := range hdrs {
			if err := match.ValidateMatchers(v); err != nil {
				return fmt.Errorf("headers: %w", err)
			}
		}
	}
	for _, s := range a.Ignore {
		p, err := match.ParsePath(s)
		if err != nil {
			return fmt.Errorf("ignore: %w", err)
		}
		a.IgnorePaths = append(a.IgnorePaths, p)
	}
	if a.Schema != "" {
		path := a.Schema
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		abs, err := filepath.Abs(path)
		if err != nil {
			return err
		}
		if a.Compiled, err = jsonschema.NewCompiler().Compile(abs); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}
	if a.MaxItems != nil {
		var err error
		if a.MaxItemsPath, err = parsePlainPath(a.MaxItems.Path, "max_items.path"); err != nil {
			return err
		}
	}
	return nil
}

func (ai *AllItems) validate() error {
	var err error
	if ai.Items, err = parsePlainPath(ai.Path, "all_items.path"); err != nil {
		return err
	}
	if ai.Count == nil && ai.CountFrom == "" && ai.UniqueBy == "" && ai.SortedBy == "" {
		return errors.New("all_items needs at least one of count, count_from, unique_by, sorted_by")
	}
	for _, f := range []struct {
		src  string
		dst  *match.Path
		name string
	}{
		{ai.CountFrom, &ai.CountFromPath, "count_from"},
		{ai.UniqueBy, &ai.Unique, "unique_by"},
		{ai.SortedBy, &ai.Sorted, "sorted_by"},
	} {
		if f.src == "" {
			continue
		}
		if *f.dst, err = parsePlainPath(f.src, "all_items."+f.name); err != nil {
			return err
		}
	}
	switch ai.Order {
	case "":
		ai.Order = "asc"
	case "asc", "desc":
	default:
		return fmt.Errorf("all_items.order must be asc or desc, got %q", ai.Order)
	}
	return nil
}

// parsePlainPath parses a path that must point at a single value.
func parsePlainPath(s, field string) (match.Path, error) {
	p, err := match.ParsePath(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	if p.HasWildcard() {
		return nil, fmt.Errorf("%s: [*] not allowed here", field)
	}
	return p, nil
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) && len(s) > len(p) {
			return true
		}
	}
	return false
}

// CodeByName maps canonical gRPC code names (as written in contracts) to codes.
var CodeByName = map[string]uint32{
	"OK": 0, "CANCELLED": 1, "UNKNOWN": 2, "INVALID_ARGUMENT": 3, "DEADLINE_EXCEEDED": 4,
	"NOT_FOUND": 5, "ALREADY_EXISTS": 6, "PERMISSION_DENIED": 7, "RESOURCE_EXHAUSTED": 8,
	"FAILED_PRECONDITION": 9, "ABORTED": 10, "OUT_OF_RANGE": 11, "UNIMPLEMENTED": 12,
	"INTERNAL": 13, "UNAVAILABLE": 14, "DATA_LOSS": 15, "UNAUTHENTICATED": 16,
}
