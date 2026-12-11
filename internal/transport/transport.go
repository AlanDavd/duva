// Package transport sends contract requests over the wire and returns a
// protocol-neutral Response.
//
// The interface is NewClient → Client → Call. Callers never see which
// protocol serves a request: HTTP and gRPC are adapters behind the internal
// protocol seam, set up lazily the first time a request needs them.
package transport

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AlanDavd/duva/internal/config"
)

// Request is everything needed to send one contract request. Exactly one of
// HTTP, GRPC or WebSocket is set. (GraphQL is an HTTP request.)
type Request struct {
	HTTP      *HTTPRequest
	GRPC      *GRPCRequest
	WebSocket *WebSocketRequest
	// CursorTo is where Call.SetCursor puts a pagination token:
	// query.<name> | header.<name> | body.<a.b> for HTTP, request.<a.b> for gRPC.
	// Empty when the test doesn't paginate.
	CursorTo string
}

type HTTPRequest struct {
	Method, Path string
	Query        map[string]string
	Headers      map[string]string
	Body         any // JSON-shaped; sent as JSON when HasBody
	HasBody      bool
	RawBody      *string // sent as-is
}

type GRPCRequest struct {
	Method   string // package.Service/Method
	Metadata map[string]string
	Message  any // JSON-shaped, protojson field names; nil = empty message; a list for client-streaming methods
}

// WebSocketRequest connects to http.base_url (as ws:// or wss://) + Path,
// sends each message as a text frame (strings as-is, anything else as JSON),
// then collects messages until Receive are in (0 = no limit), the server
// closes, or Wait passes (0 = http.timeout).
type WebSocketRequest struct {
	Path    string
	Query   map[string]string
	Headers map[string]string
	Send    []any
	Receive int
	Wait    time.Duration
}

// Response is what every protocol returns.
type Response struct {
	Status   int         // HTTP status
	Code     string      // gRPC code name, e.g. NOT_FOUND
	Message  string      // gRPC status message
	Headers  http.Header // HTTP headers, or gRPC header+trailer metadata
	Body     any         // canonical JSON; a string if the body isn't JSON; nil if empty; the list of messages for gRPC server streams and websockets
	Duration time.Duration
}

// Client sends requests. It is safe for concurrent use.
type Client interface {
	// Check validates a request: the protocol is configured, the gRPC method
	// exists and the request fits its streaming kind, CursorTo is valid. Only
	// gRPC reflection touches the network, once, on the first gRPC request.
	Check(req Request) error
	// Call prepares a request for sending. The Call owns a private copy, so
	// SetCursor never changes req.
	Call(req Request) (Call, error)
	// Secrets returns credentials obtained while running (OAuth2 access
	// tokens), so reports can mask them if a server echoes one back.
	Secrets() []string
	Close() error
}

// Call is one prepared request. Not safe for concurrent use.
type Call interface {
	Send(ctx context.Context) (*Response, error)
	// SetCursor puts a pagination token at the request's CursorTo.
	SetCursor(token any)
	// String describes the request for failure output. Credential headers
	// (Authorization, Cookie, API keys) are redacted.
	String() string
}

// NewClient returns a Client for the protocols configured in cfg. Nothing is
// compiled or dialed until a request needs it.
func NewClient(cfg *config.Config) Client {
	auth := newTokenSource(cfg) // shared: one token for both protocols
	return &client{
		auth: auth,
		http: lazy{init: func() (protocol, error) { return newHTTP(cfg, auth) }},
		grpc: lazy{init: func() (protocol, error) { return newGRPC(cfg, auth) }},
		ws:   lazy{init: func() (protocol, error) { return newWS(cfg, auth) }},
	}
}

// protocol is the internal seam; httpProto, grpcProto and wsProto are its adapters.
type protocol interface {
	check(Request) error
	call(Request) Call
	close() error
}

type client struct {
	auth           *tokenSource
	http, grpc, ws lazy
}

type lazy struct {
	once sync.Once
	init func() (protocol, error)
	p    protocol
	err  error
}

func (l *lazy) get() (protocol, error) {
	l.once.Do(func() { l.p, l.err = l.init() })
	return l.p, l.err
}

func (c *client) pick(req Request) (protocol, error) {
	n := 0
	for _, set := range []bool{req.HTTP != nil, req.GRPC != nil, req.WebSocket != nil} {
		if set {
			n++
		}
	}
	switch {
	case n != 1:
		return nil, errors.New("request needs exactly one of http, grpc or websocket")
	case req.HTTP != nil:
		return c.http.get()
	case req.GRPC != nil:
		return c.grpc.get()
	}
	return c.ws.get()
}

func (c *client) Check(req Request) error {
	p, err := c.pick(req)
	if err != nil {
		return err
	}
	return p.check(req)
}

func (c *client) Call(req Request) (Call, error) {
	p, err := c.pick(req)
	if err != nil {
		return nil, err
	}
	if err := p.check(req); err != nil {
		return nil, err
	}
	return p.call(req), nil
}

func (c *client) Secrets() []string { return c.auth.issued() }

func (c *client) Close() error {
	var errs []error
	for _, l := range []*lazy{&c.http, &c.grpc, &c.ws} {
		if l.p != nil {
			errs = append(errs, l.p.close())
		}
	}
	return errors.Join(errs...)
}

// ValidCode reports whether name is a canonical gRPC status code name.
func ValidCode(name string) bool {
	for _, n := range codeNames {
		if n == name {
			return true
		}
	}
	return false
}

// codeNames is indexed by gRPC code number.
var codeNames = []string{
	"OK", "CANCELLED", "UNKNOWN", "INVALID_ARGUMENT", "DEADLINE_EXCEEDED",
	"NOT_FOUND", "ALREADY_EXISTS", "PERMISSION_DENIED", "RESOURCE_EXHAUSTED",
	"FAILED_PRECONDITION", "ABORTED", "OUT_OF_RANGE", "UNIMPLEMENTED",
	"INTERNAL", "UNAVAILABLE", "DATA_LOSS", "UNAUTHENTICATED",
}

// cursorTarget splits "query.cursor" into ("query", "cursor") and checks the
// kind is one this protocol supports.
func cursorTarget(to string, kinds ...string) (kind, name string, err error) {
	kind, name, _ = strings.Cut(to, ".")
	for _, k := range kinds {
		if k == kind && name != "" {
			return kind, name, nil
		}
	}
	return "", "", errors.New("paginate.next_to " + quote(to) + " must be " + strings.Join(kinds, ".<x> | ") + ".<x>")
}

func quote(s string) string { return `"` + s + `"` }

// sensitive lists header and metadata names whose values are credentials.
var sensitive = map[string]bool{
	"authorization": true, "proxy-authorization": true, "cookie": true,
	"x-api-key": true, "api-key": true, "apikey": true, "x-auth-token": true,
	"x-access-token": true, "x-csrf-token": true,
}

// redact hides a credential header's value for output, keeping the auth
// scheme ("Bearer ***") so the dump still shows what kind of auth was sent.
func redact(name, value string) string {
	if !sensitive[strings.ToLower(name)] || value == "" {
		return value
	}
	if scheme, _, ok := strings.Cut(value, " "); ok {
		return scheme + " ***"
	}
	return "***"
}

// setPath sets a dotted path in a JSON object, creating objects as needed,
// and returns the (possibly new) root.
func setPath(root any, dotted string, v any) any {
	m, ok := root.(map[string]any)
	if !ok {
		m = map[string]any{}
	}
	key, rest, nested := strings.Cut(dotted, ".")
	if nested {
		m[key] = setPath(m[key], rest, v)
	} else {
		m[key] = v
	}
	return m
}

// cloneJSON deep-copies a JSON-shaped value so a Call can mutate it.
func cloneJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = cloneJSON(e)
		}
		return m
	case []any:
		s := make([]any, len(x))
		for i, e := range x {
			s[i] = cloneJSON(e)
		}
		return s
	}
	return v
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
