package contract

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"gopkg.in/yaml.v3"

	"duva/internal/config"
	"duva/internal/match"
	"duva/internal/transport"
)

// The YAML schema. Bodies are yaml.Node so "absent" and "null" differ.

type fileSpec struct {
	Tags   []string   `yaml:"tags"`
	Strict *bool      `yaml:"strict"`
	Tests  []testSpec `yaml:"tests"`
}

type testSpec struct {
	Name     string        `yaml:"name"`
	Tags     []string      `yaml:"tags"`
	HTTP     *httpSpec     `yaml:"http"`
	GRPC     *grpcSpec     `yaml:"grpc"`
	Paginate *paginateSpec `yaml:"paginate"`
	Retries  *int          `yaml:"retries"`
	Expect   expectSpec    `yaml:"expect"`
}

type httpSpec struct {
	Method  string            `yaml:"method"`
	Path    string            `yaml:"path"`
	Query   map[string]string `yaml:"query"`
	Headers map[string]string `yaml:"headers"`
	Body    yaml.Node         `yaml:"body"`
	RawBody *string           `yaml:"raw_body"`
}

type grpcSpec struct {
	Method   string            `yaml:"method"`
	Metadata map[string]string `yaml:"metadata"`
	Request  yaml.Node         `yaml:"request"`
}

type paginateSpec struct {
	NextFrom string `yaml:"next_from"`
	NextTo   string `yaml:"next_to"`
	MaxPages int    `yaml:"max_pages"`
}

type expectSpec struct {
	Assertions assertionsSpec  `yaml:",inline"`
	EachPage   *assertionsSpec `yaml:"each_page"`
	LastPage   *assertionsSpec `yaml:"last_page"`
	AllItems   *allItemsSpec   `yaml:"all_items"`
}

type assertionsSpec struct {
	Status     int               `yaml:"status"`
	Code       string            `yaml:"code"`
	Message    *string           `yaml:"message"`
	Headers    map[string]string `yaml:"headers"`
	Metadata   map[string]string `yaml:"metadata"`
	Body       yaml.Node         `yaml:"body"`
	Schema     string            `yaml:"schema"`
	Ignore     []string          `yaml:"ignore"`
	Strict     *bool             `yaml:"strict"`
	MaxLatency time.Duration     `yaml:"max_latency"`
	MaxItems   *struct {
		Path  string `yaml:"path"`
		Count int    `yaml:"count"`
	} `yaml:"max_items"`
}

func (a *assertionsSpec) empty() bool {
	return a.Status == 0 && a.Code == "" && a.Message == nil && len(a.Headers) == 0 &&
		len(a.Metadata) == 0 && a.Body.Kind == 0 && a.Schema == "" && a.MaxItems == nil &&
		a.MaxLatency == 0 && len(a.Ignore) == 0
}

type allItemsSpec struct {
	Path      string `yaml:"path"`
	Count     *int   `yaml:"count"`
	CountFrom string `yaml:"count_from"`
	UniqueBy  string `yaml:"unique_by"`
	SortedBy  string `yaml:"sorted_by"`
	Order     string `yaml:"order"`
}

const (
	defaultMaxPages = 100
	maxRetries      = 10
)

// Load parses and compiles one contract file.
func Load(path string, d Defaults) (*File, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var spec fileSpec
	secrets, err := config.Decode(data, &spec)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(spec.Tests) == 0 {
		return nil, fmt.Errorf("%s: no tests", path)
	}
	strict := d.Strict
	if spec.Strict != nil {
		strict = *spec.Strict
	}
	f := &File{Path: path, Secrets: secrets}
	var errs []error
	for i := range spec.Tests {
		ts := &spec.Tests[i]
		t, err := ts.compile(filepath.Dir(path), strict, d.Retries, spec.Tags)
		if err != nil {
			name := ts.Name
			if name == "" {
				name = fmt.Sprintf("tests[%d]", i)
			}
			errs = append(errs, fmt.Errorf("%s: %s: %w", path, name, err))
			continue
		}
		f.Tests = append(f.Tests, t)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return f, nil
}

func (s *testSpec) compile(dir string, strict bool, retries int, fileTags []string) (*Test, error) {
	if s.Name == "" {
		return nil, errors.New("name is required")
	}
	t := &Test{Name: s.Name, Tags: append(append([]string{}, fileTags...), s.Tags...), Retries: retries}
	if s.Retries != nil {
		if *s.Retries < 0 || *s.Retries > maxRetries {
			return nil, fmt.Errorf("retries must be between 0 and %d", maxRetries)
		}
		t.Retries = *s.Retries
	}

	var err error
	if t.Request, err = s.request(); err != nil {
		return nil, err
	}
	if s.Expect.Assertions.Strict != nil {
		strict = *s.Expect.Assertions.Strict
	}
	t.expect, err = s.expectation(dir, strict)
	return t, err
}

func (s *testSpec) request() (transport.Request, error) {
	var r transport.Request
	if (s.HTTP == nil) == (s.GRPC == nil) {
		return r, errors.New("exactly one of http or grpc is required")
	}
	if s.Paginate != nil {
		if s.Paginate.NextTo == "" {
			return r, errors.New("paginate.next_to is required")
		}
		r.CursorTo = s.Paginate.NextTo // the transport validates where it points
	}
	if h := s.HTTP; h != nil {
		if h.Method == "" || h.Path == "" {
			return r, errors.New("http.method and http.path are required")
		}
		if h.Body.Kind != 0 && h.RawBody != nil {
			return r, errors.New("use http.body or http.raw_body, not both")
		}
		r.HTTP = &transport.HTTPRequest{
			Method: strings.ToUpper(h.Method), Path: h.Path, Query: h.Query, Headers: h.Headers, RawBody: h.RawBody,
		}
		if h.Body.Kind != 0 {
			body, err := decode(&h.Body)
			if err != nil {
				return r, fmt.Errorf("http.body: %w", err)
			}
			r.HTTP.Body, r.HTTP.HasBody = body, true
		}
		return r, nil
	}
	g := s.GRPC
	if g.Method == "" {
		return r, errors.New("grpc.method is required")
	}
	r.GRPC = &transport.GRPCRequest{Method: g.Method, Metadata: g.Metadata}
	if g.Request.Kind != 0 {
		msg, err := decode(&g.Request)
		if err != nil {
			return r, fmt.Errorf("grpc.request: %w", err)
		}
		r.GRPC.Message = msg
	}
	return r, nil
}

func (s *testSpec) expectation(dir string, strict bool) (*expectation, error) {
	e := &expectation{strict: strict}
	ex, grpc := &s.Expect, s.GRPC != nil
	if s.Paginate == nil {
		if ex.EachPage != nil || ex.LastPage != nil || ex.AllItems != nil {
			return nil, errors.New("each_page / last_page / all_items need a paginate block")
		}
		if ex.Assertions.empty() {
			return nil, errors.New("expect is empty: a test must assert something")
		}
		var err error
		e.single, err = ex.Assertions.compile(dir, grpc)
		return e, err
	}

	if !ex.Assertions.empty() {
		return nil, errors.New("with paginate, put assertions under expect.each_page / last_page / all_items")
	}
	if ex.EachPage == nil && ex.LastPage == nil && ex.AllItems == nil {
		return nil, errors.New("expect.each_page, last_page or all_items is required with paginate")
	}
	p := &pagination{maxPages: s.Paginate.MaxPages}
	if p.maxPages == 0 {
		p.maxPages = defaultMaxPages
	}
	var err error
	if p.nextFrom, err = parsePath(s.Paginate.NextFrom, "paginate.next_from"); err != nil {
		return nil, err
	}
	for _, x := range []struct {
		spec *assertionsSpec
		dst  **assertions
	}{{ex.EachPage, &p.each}, {ex.LastPage, &p.last}} {
		if x.spec == nil {
			continue
		}
		if *x.dst, err = x.spec.compile(dir, grpc); err != nil {
			return nil, err
		}
	}
	if ex.AllItems != nil {
		if p.all, err = ex.AllItems.compile(); err != nil {
			return nil, err
		}
	}
	e.paged = p
	return e, nil
}

func (a *assertionsSpec) compile(dir string, grpc bool) (*assertions, error) {
	if grpc {
		if a.Status != 0 || len(a.Headers) > 0 {
			return nil, errors.New("grpc tests use code/message/metadata, not status/headers")
		}
		if a.Code != "" && !transport.ValidCode(a.Code) {
			return nil, fmt.Errorf("unknown grpc code %q", a.Code)
		}
	} else if a.Code != "" || a.Message != nil || len(a.Metadata) > 0 {
		return nil, errors.New("http tests use status/headers, not code/message/metadata")
	}
	if a.MaxLatency < 0 {
		return nil, errors.New("max_latency must be positive")
	}
	if len(a.Ignore) > 0 && a.Body.Kind == 0 {
		return nil, errors.New("ignore needs a body to apply to")
	}

	out := &assertions{status: a.Status, code: a.Code, message: a.Message, strict: a.Strict, maxLatency: a.MaxLatency}
	for _, hdrs := range []map[string]string{a.Headers, a.Metadata} {
		for name, v := range hdrs {
			want, err := match.CompileText(v)
			if err != nil {
				return nil, fmt.Errorf("header %s: %w", name, err)
			}
			out.headers = append(out.headers, header{name, want})
		}
	}
	slices.SortFunc(out.headers, func(x, y header) int { return strings.Compare(x.name, y.name) })

	if a.Body.Kind != 0 {
		v, err := decode(&a.Body)
		if err != nil {
			return nil, fmt.Errorf("expect.body: %w", err)
		}
		if out.body, err = match.CompileBody(v, a.Ignore); err != nil {
			// An unquoted {{ uuid }} is a YAML map with a map key, which JSON can't hold.
			return nil, fmt.Errorf("expect.body: %w (matchers must be quoted: \"{{ uuid }}\")", err)
		}
	}
	if a.Schema != "" {
		p := a.Schema
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			return nil, err
		}
		if out.schema, err = jsonschema.NewCompiler().Compile(abs); err != nil {
			return nil, fmt.Errorf("schema: %w", err)
		}
	}
	if mi := a.MaxItems; mi != nil {
		p, err := parsePath(mi.Path, "max_items.path")
		if err != nil {
			return nil, err
		}
		out.maxItems = &maxItems{p, mi.Count}
	}
	return out, nil
}

func (s *allItemsSpec) compile() (*allItems, error) {
	if s.Count == nil && s.CountFrom == "" && s.UniqueBy == "" && s.SortedBy == "" {
		return nil, errors.New("all_items needs at least one of count, count_from, unique_by, sorted_by")
	}
	a := &allItems{count: s.Count, order: s.Order}
	var err error
	if a.items, err = parsePath(s.Path, "all_items.path"); err != nil {
		return nil, err
	}
	for _, f := range []struct {
		src, name string
		dst       *match.Path
	}{
		{s.CountFrom, "count_from", &a.countFrom},
		{s.UniqueBy, "unique_by", &a.unique},
		{s.SortedBy, "sorted_by", &a.sorted},
	} {
		if f.src == "" {
			continue
		}
		if *f.dst, err = parsePath(f.src, "all_items."+f.name); err != nil {
			return nil, err
		}
	}
	switch a.order {
	case "":
		a.order = "asc"
	case "asc", "desc":
	default:
		return nil, fmt.Errorf("all_items.order must be asc or desc, got %q", s.Order)
	}
	return a, nil
}

func parsePath(s, field string) (match.Path, error) {
	p, err := match.ParsePath(s)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", field, err)
	}
	return p, nil
}

// decode turns a YAML node into canonical JSON (json.Number keeps big ints exact).
func decode(n *yaml.Node) (any, error) {
	var v any
	if err := n.Decode(&v); err != nil {
		return nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return match.ParseJSON(b)
}
