// Package transport sends requests over a protocol and returns a protocol-neutral
// Response. Matching and pagination only ever see Response.
package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"duva/internal/match"
)

type Response struct {
	Status   int         // HTTP status
	Code     string      // gRPC code name, e.g. NOT_FOUND
	Message  string      // gRPC status message
	Headers  http.Header // HTTP headers, or gRPC header+trailer metadata
	Body     any         // normalized JSON; raw string if not JSON; nil if empty
	Duration time.Duration
}

type HTTPCall struct {
	Method, Path string
	Query        map[string]string
	Headers      map[string]string
	Body         any // sent as JSON when HasBody
	HasBody      bool
	RawBody      *string
}

// Describe renders the request for failure output.
func (c *HTTPCall) Describe(baseURL string) string {
	u, _ := c.url(baseURL)
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s", c.Method, u)
	for _, k := range sorted(c.Headers) {
		fmt.Fprintf(&b, "\n%s: %s", k, c.Headers[k])
	}
	switch {
	case c.HasBody:
		body, _ := json.Marshal(c.Body)
		fmt.Fprintf(&b, "\n%s", body)
	case c.RawBody != nil:
		fmt.Fprintf(&b, "\n%s", *c.RawBody)
	}
	return b.String()
}

func (c *HTTPCall) url(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(c.Path, "/"))
	if err != nil {
		return "", err
	}
	q := u.Query()
	for k, v := range c.Query {
		q.Set(k, v)
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

type HTTP struct {
	BaseURL string
	client  *http.Client
}

func NewHTTP(baseURL string, timeout time.Duration) *HTTP {
	return &HTTP{BaseURL: baseURL, client: &http.Client{
		Timeout: timeout,
		// Redirects are part of the contract: assert the 3xx, don't follow it.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// maxBody caps how much of a response is read.
// shortcut: 32MB cap, raise or stream if contracts need bigger payloads.
const maxBody = 32 << 20

func (h *HTTP) Do(ctx context.Context, c *HTTPCall) (*Response, error) {
	u, err := c.url(h.BaseURL)
	if err != nil {
		return nil, err
	}
	var body io.Reader
	switch {
	case c.HasBody:
		b, err := json.Marshal(c.Body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	case c.RawBody != nil:
		body = strings.NewReader(*c.RawBody)
	}
	req, err := http.NewRequestWithContext(ctx, c.Method, u, body)
	if err != nil {
		return nil, err
	}
	if c.HasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range c.Headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
		}
		req.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := h.client.Do(req)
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
	if v, err := match.Decode(raw); err == nil {
		return v
	}
	return string(raw)
}

func sorted[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
