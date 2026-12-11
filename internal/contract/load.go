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

	"github.com/AlanDavd/duva/internal/config"
	"github.com/AlanDavd/duva/internal/match"
	"github.com/AlanDavd/duva/internal/transport"
)

// The YAML schema. Bodies are yaml.Node so "absent" and "null" differ.

type fileSpec struct {
	Tags   []string   `yaml:"tags"`
	Strict *bool      `yaml:"strict"`
	Tests  []testSpec `yaml:"tests"`
}

type testSpec struct {
	Name      string         `yaml:"name"`
	Tags      []string       `yaml:"tags"`
	HTTP      *httpSpec      `yaml:"http"`
	GRPC      *grpcSpec      `yaml:"grpc"`
	GraphQL   *graphqlSpec   `yaml:"graphql"`
	WebSocket *websocketSpec `yaml:"websocket"`
	Paginate  *paginateSpec  `yaml:"paginate"`
	Retries   *int           `yaml:"retries"`
	Expect    expectSpec     `yaml:"expect"`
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

// graphqlSpec is sent as an HTTP POST with a JSON body
// {query, variables, operationName}.
type graphqlSpec struct {
	Path      string            `yaml:"path"` // default /graphql
	Query     string            `yaml:"query"`
	QueryFile string            `yaml:"query_file"` // relative to the contract file
	Variables yaml.Node         `yaml:"variables"`
	Operation string            `yaml:"operation"`
	Headers   map[string]string `yaml:"headers"`
}

type websocketSpec struct {
	Path    string            `yaml:"path"`
	Query   map[string]string `yaml:"query"`
	Headers map[string]string `yaml:"headers"`
	Send    yaml.Node         `yaml:"send"`    // list of messages
	Receive int               `yaml:"receive"` // stop after this many (0 = until close or wait)
	Wait    time.Duration     `yaml:"wait"`    // how long to wait for messages (default http.timeout)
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
	Data       yaml.Node         `yaml:"data"`   // graphql: matches $.data
	Errors     yaml.Node         `yaml:"errors"` // graphql: matches $.errors ([] when absent)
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
		len(a.Metadata) == 0 && a.Body.Kind == 0 && a.Data.Kind == 0 && a.Errors.Kind == 0 &&
		a.Schema == "" && a.MaxItems == nil &&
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
	if t.Request, err = s.request(dir); err != nil {
		return nil, err
	}
	if s.Expect.Assertions.Strict != nil {
		strict = *s.Expect.Assertions.Strict
	}
	t.expect, err = s.expectation(dir, strict)
	return t, err
}

// kind is the test's protocol block. Exactly one must be set.
func (s *testSpec) kind() (string, error) {
	var kinds []string
	for k, set := range map[string]bool{"http": s.HTTP != nil, "grpc": s.GRPC != nil, "graphql": s.GraphQL != nil, "websocket": s.WebSocket != nil} {
		if set {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) != 1 {
		return "", errors.New("exactly one of http, grpc, graphql or websocket is required")
	}
	return kinds[0], nil
}

func (s *testSpec) request(dir string) (transport.Request, error) {
	var r transport.Request
	kind, err := s.kind()
	if err != nil {
		return r, err
	}
	switch kind {
	case "graphql":
		return s.graphqlRequest(dir)
	case "websocket":
		return s.websocketRequest()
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

func (s *testSpec) graphqlRequest(dir string) (transport.Request, error) {
	var r transport.Request
	g := s.GraphQL
	if (g.Query == "") == (g.QueryFile == "") {
		return r, errors.New("graphql needs exactly one of query or query_file")
	}
	query := g.Query
	if g.QueryFile != "" {
		p := g.QueryFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return r, fmt.Errorf("graphql.query_file: %w", err)
		}
		query = string(b)
	}
	body := map[string]any{"query": query}
	if g.Variables.Kind != 0 {
		v, err := decode(&g.Variables)
		if err != nil {
			return r, fmt.Errorf("graphql.variables: %w", err)
		}
		if _, ok := v.(map[string]any); !ok {
			return r, errors.New("graphql.variables must be a map")
		}
		body["variables"] = v
	}
	if g.Operation != "" {
		body["operationName"] = g.Operation
	}
	path := g.Path
	if path == "" {
		path = "/graphql"
	}
	if s.Paginate != nil {
		if s.Paginate.NextTo == "" {
			return r, errors.New("paginate.next_to is required")
		}
		r.CursorTo = s.Paginate.NextTo // e.g. body.variables.after
	}
	r.HTTP = &transport.HTTPRequest{Method: "POST", Path: path, Headers: g.Headers, Body: body, HasBody: true}
	return r, nil
}

func (s *testSpec) websocketRequest() (transport.Request, error) {
	var r transport.Request
	w := s.WebSocket
	if w.Path == "" {
		return r, errors.New("websocket.path is required")
	}
	if w.Receive < 0 || w.Wait < 0 {
		return r, errors.New("websocket.receive and wait must be positive")
	}
	if s.Paginate != nil {
		return r, errors.New("paginate doesn't apply to websocket tests")
	}
	r.WebSocket = &transport.WebSocketRequest{Path: w.Path, Query: w.Query, Headers: w.Headers, Receive: w.Receive, Wait: w.Wait}
	if w.Send.Kind != 0 {
		v, err := decode(&w.Send)
		if err != nil {
			return r, fmt.Errorf("websocket.send: %w", err)
		}
		list, ok := v.([]any)
		if !ok {
			return r, errors.New("websocket.send must be a list of messages")
		}
		r.WebSocket.Send = list
	}
	return r, nil
}

func (s *testSpec) expectation(dir string, strict bool) (*expectation, error) {
	e := &expectation{strict: strict}
	ex := &s.Expect
	kind, _ := s.kind() // validated by request()
	if s.Paginate == nil {
		if ex.EachPage != nil || ex.LastPage != nil || ex.AllItems != nil {
			return nil, errors.New("each_page / last_page / all_items need a paginate block")
		}
		if ex.Assertions.empty() {
			return nil, errors.New("expect is empty: a test must assert something")
		}
		var err error
		e.single, err = ex.Assertions.compile(dir, kind)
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
		if *x.dst, err = x.spec.compile(dir, kind); err != nil {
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

func (a *assertionsSpec) compile(dir, kind string) (*assertions, error) {
	if kind == "grpc" {
		if a.Status != 0 || len(a.Headers) > 0 {
			return nil, errors.New("grpc tests use code/message/metadata, not status/headers")
		}
		if a.Code != "" && !transport.ValidCode(a.Code) {
			return nil, fmt.Errorf("unknown grpc code %q", a.Code)
		}
	} else if a.Code != "" || a.Message != nil || len(a.Metadata) > 0 {
		return nil, fmt.Errorf("%s tests use status/headers, not code/message/metadata", kind)
	}
	if kind != "graphql" && (a.Data.Kind != 0 || a.Errors.Kind != 0) {
		return nil, errors.New("data and errors are graphql assertions; use body")
	}
	if a.MaxLatency < 0 {
		return nil, errors.New("max_latency must be positive")
	}
	if len(a.Ignore) > 0 && a.Body.Kind == 0 && a.Data.Kind == 0 && a.Errors.Kind == 0 {
		return nil, errors.New("ignore needs a body, data or errors to apply to")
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

	// data and errors are bodies wrapped in their top-level key, so diff
	// paths and ignore paths read $.data.user.name, as in the real response.
	for _, b := range []struct {
		node *yaml.Node
		name string
		dst  *match.Body
	}{{&a.Body, "body", &out.body}, {&a.Data, "data", &out.data}, {&a.Errors, "errors", &out.errors}} {
		if b.node.Kind == 0 {
			continue
		}
		v, err := decode(b.node)
		if err != nil {
			return nil, fmt.Errorf("expect.%s: %w", b.name, err)
		}
		if b.name != "body" {
			v = map[string]any{b.name: v}
		}
		if *b.dst, err = match.CompileBody(v, a.Ignore); err != nil {
			// An unquoted {{ uuid }} is a YAML map with a map key, which JSON can't hold.
			return nil, fmt.Errorf("expect.%s: %w (matchers must be quoted: \"{{ uuid }}\")", b.name, err)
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
