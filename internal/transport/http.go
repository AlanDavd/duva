package transport

import (
	"bytes"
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

	"github.com/AlanDavd/duva/internal/config"
	"github.com/AlanDavd/duva/internal/match"
)

// maxBody caps how much of a response is read.
// shortcut: 32MB cap, raise or stream if contracts need bigger payloads.
const maxBody = 32 << 20

type httpProto struct {
	baseURL string
	client  *http.Client
	headers map[string]string
	auth    *tokenSource
}

func newHTTP(cfg *config.Config, auth *tokenSource) (protocol, error) {
	if cfg.HTTP.BaseURL == "" {
		return nil, errors.New("http tests found but http.base_url is not set in config")
	}
	return &httpProto{baseURL: cfg.HTTP.BaseURL, headers: cfg.HTTP.Headers, auth: auth, client: &http.Client{
		Timeout: cfg.HTTP.Timeout,
		// Redirects are part of the contract: assert the 3xx, don't follow it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (p *httpProto) check(req Request) error {
	if req.CursorTo != "" {
		if _, _, err := cursorTarget(req.CursorTo, "query", "header", "body"); err != nil {
			return err
		}
	}
	return nil
}

func (p *httpProto) call(req Request) Call {
	r := *req.HTTP
	r.Query, r.Headers, r.Body = cloneMap(r.Query), withDefaults(r.Headers, p.headers), cloneJSON(r.Body)
	return &httpCall{p: p, req: r, cursorTo: req.CursorTo}
}

func (p *httpProto) close() error { return nil }

type httpCall struct {
	p        *httpProto
	req      HTTPRequest
	cursorTo string
}

func (c *httpCall) SetCursor(token any) {
	kind, name, _ := cursorTarget(c.cursorTo, "query", "header", "body") // validated by check
	switch kind {
	case "query":
		c.req.Query[name] = scalar(token)
	case "header":
		c.req.Headers[name] = scalar(token)
	case "body":
		c.req.Body, c.req.HasBody = setPath(c.req.Body, name, token), true
	}
}

func (c *httpCall) url() (string, error) {
	u, err := url.Parse(strings.TrimRight(c.p.baseURL, "/") + "/" + strings.TrimLeft(c.req.Path, "/"))
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range c.req.Query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func (c *httpCall) String() string {
	u, _ := c.url()
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", c.req.Method, u)
	for _, k := range slices.Sorted(maps.Keys(c.req.Headers)) {
		fmt.Fprintf(&b, "\n%s: %s", k, redact(k, c.req.Headers[k]))
	}
	switch {
	case c.req.HasBody:
		body, _ := json.Marshal(c.req.Body)
		fmt.Fprintf(&b, "\n%s", body)
	case c.req.RawBody != nil:
		fmt.Fprintf(&b, "\n%s", *c.req.RawBody)
	}
	return b.String()
}

func (c *httpCall) Send(ctx context.Context) (*Response, error) {
	u, err := c.url()
	if err != nil {
		return nil, err
	}
	var body io.Reader
	switch {
	case c.req.HasBody:
		b, err := json.Marshal(c.req.Body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	case c.req.RawBody != nil:
		body = strings.NewReader(*c.req.RawBody)
	}
	req, err := http.NewRequestWithContext(ctx, c.req.Method, u, body)
	if err != nil {
		return nil, err
	}
	if c.req.HasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.req.Headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		}
		req.Header.Set(k, v)
	}
	if c.p.auth != nil && !hasKey(c.req.Headers, "Authorization") {
		v, err := c.p.auth.authorization(ctx)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", v)
	}

	start := time.Now()
	resp, err := c.p.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("reading response: %w", err)
	}
	elapsed := time.Since(start) // includes the body: latency is the full response
	return &Response{
		Status:   resp.StatusCode,
		Headers:  resp.Header,
		Body:     parseBody(raw),
		Duration: elapsed,
	}, nil
}

func parseBody(raw []byte) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if v, err := match.ParseJSON(raw); err == nil {
		return v
	}
	return string(raw)
}

func scalar(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v) // json.Number, bool
}
