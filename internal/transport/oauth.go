package transport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AlanDavd/duva/internal/config"
)

// tokenSource fetches an OAuth2 client-credentials token once and reuses it
// until shortly before it expires. Safe for concurrent use.
type tokenSource struct {
	cfg    config.OAuth2
	client *http.Client

	mu     sync.Mutex
	tok    string
	exp    time.Time
	tokens []string // every token issued, for masking
}

// issued returns every access token fetched so far. Safe on a nil receiver.
func (t *tokenSource) issued() []string {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Clone(t.tokens)
}

// expiryMargin refreshes a token this long before the provider says it expires.
const expiryMargin = 30 * time.Second

func newTokenSource(cfg *config.Config) *tokenSource {
	if cfg.Auth.OAuth2 == nil {
		return nil
	}
	return &tokenSource{cfg: *cfg.Auth.OAuth2, client: &http.Client{Timeout: 30 * time.Second}}
}

// authorization returns the "Bearer <token>" header value. Concurrent callers
// wait for a single fetch.
func (t *tokenSource) authorization(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.tok != "" && time.Now().Before(t.exp) {
		return "Bearer " + t.tok, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	if len(t.cfg.Scopes) > 0 {
		form.Set("scope", strings.Join(t.cfg.Scopes, " "))
	}
	if t.cfg.Audience != "" {
		form.Set("audience", t.cfg.Audience)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", fmt.Errorf("oauth2: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	// shortcut: client_secret_basic only (the RFC 6749 default); add
	// client_secret_post if a provider rejects it.
	req.SetBasicAuth(url.QueryEscape(t.cfg.ClientID), url.QueryEscape(t.cfg.ClientSecret))
	resp, err := t.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth2 token request: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("oauth2 token request: %s: %s", resp.Status, truncate(string(body), 200))
	}
	var tr struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tr); err != nil || tr.AccessToken == "" {
		return "", fmt.Errorf("oauth2 token response has no access_token")
	}
	t.tok, t.exp = tr.AccessToken, time.Now().Add(24*time.Hour)
	t.tokens = append(t.tokens, tr.AccessToken)
	if tr.ExpiresIn > 0 {
		t.exp = time.Now().Add(time.Duration(tr.ExpiresIn)*time.Second - expiryMargin)
	}
	return "Bearer " + t.tok, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// withDefaults returns own plus every default whose key own doesn't already
// have (keys compared case-insensitively).
func withDefaults(own, defaults map[string]string) map[string]string {
	out := cloneMap(own)
outer:
	for k, v := range defaults {
		for have := range out {
			if strings.EqualFold(have, k) {
				continue outer
			}
		}
		out[k] = v
	}
	return out
}

func hasKey(m map[string]string, key string) bool {
	for k := range m {
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}
