package transport

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/AlanDavd/duva/internal/config"
)

const (
	maxWSMessage  = 4 << 20 // per message, like gRPC's default
	maxWSMessages = 10_000  // per test, like maxStreamMessages
)

// wsProto connects to http.base_url with ws:// or wss:// and shares the HTTP
// timeout, default headers and OAuth2 token.
type wsProto struct {
	baseURL string
	timeout time.Duration
	headers map[string]string
	auth    *tokenSource
}

func newWS(cfg *config.Config, auth *tokenSource) (protocol, error) {
	u, err := url.Parse(cfg.HTTP.BaseURL)
	if cfg.HTTP.BaseURL == "" || err != nil {
		return nil, errors.New("websocket tests found but http.base_url is not set in config")
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	}
	return &wsProto{baseURL: u.String(), timeout: cfg.HTTP.Timeout, headers: cfg.HTTP.Headers, auth: auth}, nil
}

func (p *wsProto) check(req Request) error {
	if req.CursorTo != "" {
		return errors.New("paginate doesn't apply to websocket tests")
	}
	return nil
}

func (p *wsProto) call(req Request) Call {
	r := *req.WebSocket
	r.Query, r.Headers, r.Send = cloneMap(r.Query), withDefaults(r.Headers, p.headers), slices.Clone(r.Send)
	if r.Wait == 0 {
		r.Wait = p.timeout
	}
	return &wsCall{p: p, req: r}
}

func (p *wsProto) close() error { return nil }

type wsCall struct {
	p   *wsProto
	req WebSocketRequest
}

func (c *wsCall) SetCursor(any) {} // rejected by check

func (c *wsCall) url() string {
	u, err := url.Parse(strings.TrimRight(c.p.baseURL, "/") + "/" + strings.TrimLeft(c.req.Path, "/"))
	if err != nil {
		return c.p.baseURL + c.req.Path
	}
	q := u.Query()
	for k, v := range c.req.Query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func (c *wsCall) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "WEBSOCKET %s", c.url())
	for _, k := range slices.Sorted(maps.Keys(c.req.Headers)) {
		fmt.Fprintf(&b, "\n%s: %s", k, redact(k, c.req.Headers[k]))
	}
	for _, m := range c.req.Send {
		fmt.Fprintf(&b, "\n> %s", frame(m))
	}
	return b.String()
}

// frame is the text sent for one message: strings as-is, anything else as JSON.
func frame(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Send connects, sends every message as a text frame, then reads until it
// has req.Receive messages (if set), the server closes, or req.Wait passes.
// Body is the list of messages received. If the handshake is refused, Status,
// Headers and Body describe the HTTP response instead.
func (c *wsCall) Send(ctx context.Context) (*Response, error) {
	h := http.Header{}
	for k, v := range c.req.Headers {
		h.Set(k, v)
	}
	if c.p.auth != nil && !hasKey(c.req.Headers, "Authorization") {
		v, err := c.p.auth.authorization(ctx)
		if err != nil {
			return nil, err
		}
		h.Set("Authorization", v)
	}
	start := time.Now()
	dialCtx, cancel := context.WithTimeout(ctx, c.p.timeout)
	defer cancel()
	conn, resp, err := websocket.Dial(dialCtx, c.url(), &websocket.DialOptions{
		HTTPHeader: h,
		// Redirects are part of the contract, as for HTTP.
		HTTPClient: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	})
	if err != nil {
		if resp == nil {
			return nil, err
		}
		body, _ := io.ReadAll(resp.Body) // the library keeps the first 1KB
		return &Response{Status: resp.StatusCode, Headers: resp.Header, Body: parseBody(body), Duration: time.Since(start)}, nil
	}
	defer conn.CloseNow()
	conn.SetReadLimit(maxWSMessage)

	for _, m := range c.req.Send {
		if err := conn.Write(dialCtx, websocket.MessageText, []byte(frame(m))); err != nil {
			return nil, fmt.Errorf("sending: %w", err)
		}
	}
	received := []any{}
	readCtx, stop := context.WithTimeout(ctx, c.req.Wait)
	defer stop()
	for c.req.Receive == 0 || len(received) < c.req.Receive {
		_, data, err := conn.Read(readCtx)
		if err != nil {
			if websocket.CloseStatus(err) != -1 || readCtx.Err() != nil && ctx.Err() == nil {
				break // the server closed the connection, or the wait is over
			}
			return nil, fmt.Errorf("reading: %w", err)
		}
		if len(received) == maxWSMessages {
			return nil, fmt.Errorf("received more than %d messages; set websocket.receive", maxWSMessages)
		}
		received = append(received, parseBody(data))
	}
	out := &Response{Status: resp.StatusCode, Headers: resp.Header, Body: received, Duration: time.Since(start)}
	conn.Close(websocket.StatusNormalClosure, "")
	return out, nil
}
