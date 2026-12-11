package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/AlanDavd/duva/internal/config"
)

// OAuth2 and default headers, through Client: one token fetch shared by
// concurrent calls, defaults merged under the test's own headers, and a
// test's own Authorization header wins over the token.
func TestAuthAndDefaultHeaders(t *testing.T) {
	var fetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		if id != "duva" || secret != "s3cr3t" || r.FormValue("grant_type") != "client_credentials" || r.FormValue("scope") != "a b" {
			w.WriteHeader(401)
			return
		}
		fetches.Add(1)
		w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("GET /whoami", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Got-Auth", r.Header.Get("Authorization"))
		w.Header().Set("Got-Tenant", r.Header.Get("X-Tenant"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := &config.Config{}
	cfg.HTTP.BaseURL, cfg.HTTP.Timeout = srv.URL, 5e9
	cfg.HTTP.Headers = map[string]string{"X-Tenant": "acme"}
	cfg.Auth.OAuth2 = &config.OAuth2{TokenURL: srv.URL + "/token", ClientID: "duva", ClientSecret: "s3cr3t", Scopes: []string{"a", "b"}}
	client := NewClient(cfg)
	defer client.Close()

	send := func(headers map[string]string) *Response {
		call, err := client.Call(Request{HTTP: &HTTPRequest{Method: "GET", Path: "/whoami", Headers: headers}})
		if err != nil {
			t.Fatal(err)
		}
		resp, err := call.Send(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if r := send(nil); r.Headers.Get("Got-Auth") != "Bearer tok" || r.Headers.Get("Got-Tenant") != "acme" {
				t.Errorf("defaults: %v", r.Headers)
			}
		})
	}
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Errorf("token fetched %d times, want 1", n)
	}
	if s := client.Secrets(); len(s) != 1 || s[0] != "tok" {
		t.Errorf("Secrets() = %q, want the token for masking", s)
	}
	r := send(map[string]string{"authorization": "Bearer mine", "x-tenant": "other"})
	if r.Headers.Get("Got-Auth") != "Bearer mine" || r.Headers.Get("Got-Tenant") != "other" {
		t.Errorf("test headers should win: %v", r.Headers)
	}

	cfg.Auth.OAuth2.ClientSecret = "wrong"
	bad := NewClient(cfg)
	defer bad.Close()
	call, _ := bad.Call(Request{HTTP: &HTTPRequest{Method: "GET", Path: "/whoami"}})
	if _, err := call.Send(context.Background()); err == nil {
		t.Error("expected a token error")
	}
}

// Request dumps never show credential header values, whatever the case.
func TestStringRedactsCredentials(t *testing.T) {
	cfg := &config.Config{}
	cfg.HTTP.BaseURL = "http://x"
	client := NewClient(cfg)
	call, err := client.Call(Request{HTTP: &HTTPRequest{Method: "GET", Path: "/", Headers: map[string]string{
		"authorization": "Bearer abc123", "Cookie": "session=abc123", "X-API-Key": "abc123", "X-Trace": "keep-me",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	s := call.String()
	if strings.Contains(s, "abc123") || !strings.Contains(s, "authorization: Bearer ***") || !strings.Contains(s, "X-Trace: keep-me") {
		t.Errorf("dump:\n%s", s)
	}
}
