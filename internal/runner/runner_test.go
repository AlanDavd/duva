package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bufbuild/protocompile"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"duva/internal/config"
	"duva/internal/contract"
)

// End-to-end: real HTTP + gRPC servers, contracts loaded from YAML, and each
// test's pass/fail checked. Tests named "FAIL ..." must fail.
func TestEndToEnd(t *testing.T) {
	httpURL := startHTTP(t)
	grpcAddr := startGRPC(t)

	dir := t.TempDir()
	t.Setenv("TEST_TOKEN", "s3cr3t-token")
	write(t, dir, "user.schema.json", `{"type":"object","required":["id","name"],"properties":{"id":{"type":"integer"}}}`)
	write(t, dir, "http.yaml", `
tags: [http]
tests:
  - name: get user subset
    http: {method: get, path: /users/42, headers: {Authorization: "Bearer ${TEST_TOKEN}"}}
    expect:
      status: 200
      headers: {content-type: application/json, X-Version: "1"}
      body: {id: 42, name: Ada}
      schema: ./user.schema.json
  - name: strict with ignore
    http: {method: GET, path: /users/42}
    expect: {status: 200, strict: true, body: {id: 42.0, name: Ada}, ignore: [$.updated_at]}
  - name: FAIL strict extra key
    http: {method: GET, path: /users/42}
    expect: {status: 200, strict: true, body: {id: 42, name: Ada}}
  - name: FAIL wrong status
    http: {method: GET, path: /users/999}
    expect: {status: 200}
  - name: error body shape
    http: {method: GET, path: /users/999}
    expect: {status: 404, body: {error: {code: NOT_FOUND}}}
  - name: post echoes json body
    http: {method: POST, path: /echo, body: {name: Grace, tags: [a, b]}}
    expect: {status: 201, body: {name: Grace, tags: [a, b]}}
  - name: redirect is not followed
    http: {method: GET, path: /old}
    expect: {status: 302, headers: {Location: /new}}
  - name: pagination
    http: {method: GET, path: /users, query: {page_size: "2"}}
    paginate: {next_from: $.next_cursor, next_to: query.cursor}
    expect:
      each_page: {status: 200, max_items: {path: $.items, count: 2}}
      last_page: {body: {next_cursor: null, items: [{id: 5}]}}
  - name: FAIL pagination max_pages
    http: {method: GET, path: /users}
    paginate: {next_from: $.next_cursor, next_to: query.cursor, max_pages: 2}
    expect: {each_page: {status: 200}}
`)
	write(t, dir, "v2.yaml", `
tags: [v2]
tests:
  - name: matchers in body and headers
    http: {method: POST, path: /echo, body: {id: 0b7e2a3c-9f4d-4c1e-8a2b-3d5e6f708192, at: "2026-12-09T10:00:00Z", n: 7}}
    expect:
      status: 201
      headers: {Content-Type: "{{ regex: ^text/plain }}"}
      body: {id: "{{ uuid }}", at: "{{ datetime }}", n: "{{ int }}"}
  - name: FAIL matcher mismatch
    http: {method: GET, path: /users/42}
    expect: {status: 200, body: {name: "{{ int }}"}}
  - name: within latency budget
    http: {method: GET, path: /slow}
    expect: {status: 200, max_latency: 5s}
  - name: FAIL over latency budget
    http: {method: GET, path: /slow}
    expect: {status: 200, max_latency: 1ms}
  - name: retries recover a flaky endpoint
    retries: 2
    http: {method: GET, path: /flaky/a}
    expect: {status: 200}
  - name: FAIL not enough retries
    retries: 1
    http: {method: GET, path: /flaky/b}
    expect: {status: 200}
  - name: all items across pages
    http: {method: GET, path: /users}
    paginate: {next_from: $.next_cursor, next_to: query.cursor}
    expect:
      all_items: {path: $.items, count: 5, count_from: $.total, unique_by: $.id, sorted_by: $.id}
  - name: FAIL duplicates, unsorted and wrong total
    http: {method: GET, path: /users, query: {broken: "1"}}
    paginate: {next_from: $.next_cursor, next_to: query.cursor}
    expect:
      all_items: {path: $.items, count_from: $.total, unique_by: $.id, sorted_by: $.id, order: asc}
`)
	write(t, dir, "grpc.yaml", `
tags: [grpc]
tests:
  - name: grpc get
    grpc: {method: test.v1.Users/Get, request: {id: 42}, metadata: {authorization: "Bearer ${TEST_TOKEN}"}}
    expect: {code: OK, metadata: {x-api-version: "1"}, body: {id: "42", name: Ada, age: 0}}
  - name: grpc not found
    grpc: {method: test.v1.Users/Get, request: {id: 0}}
    expect: {code: NOT_FOUND, message: user not found}
  - name: grpc pagination
    grpc: {method: test.v1.Users/List}
    paginate: {next_from: $.nextPageToken, next_to: request.pageToken}
    expect:
      each_page: {code: OK, max_items: {path: $.users, count: 1}}
      last_page: {body: {users: [{name: Grace}]}}
`)

	cfg := &config.Config{}
	cfg.HTTP.BaseURL, cfg.HTTP.Timeout = httpURL, 5e9
	cfg.GRPC.Address, cfg.GRPC.Timeout = grpcAddr, 5e9
	cfg.GRPC.ProtoPaths, cfg.GRPC.ProtoFiles = []string{"testdata"}, []string{"users.proto"}

	var files []*contract.File
	retryDelay = time.Millisecond
	for _, name := range []string{"http.yaml", "grpc.yaml", "v2.yaml"} {
		f, err := contract.Load(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	r, err := New(context.Background(), cfg, files)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	ran := 0
	r.Run(context.Background(), files, 2, func(fr FileResult) {
		for _, tr := range fr.Tests {
			ran++
			t.Logf("%s (attempts %d): %q", tr.Name, tr.Attempts, tr.Failures)
			wantFail := strings.HasPrefix(tr.Name, "FAIL")
			if gotFail := len(tr.Failures) > 0; gotFail != wantFail {
				t.Errorf("%s: failures=%q", tr.Name, tr.Failures)
			}
		}
	})
	if ran != 20 {
		t.Errorf("ran %d tests, want 20", ran)
	}

	if got := len(Select(files, []string{"grpc"})); got != 1 {
		t.Errorf("Select(grpc) = %d files, want 1", got)
	}
}

func TestContractValidation(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"typo":       "tests: [{name: x, http: {method: GET, path: /}, expect: {stauts: 200}}]",
		"both":       "tests: [{name: x, http: {method: GET, path: /}, grpc: {method: a.B/C}, expect: {status: 200}}]",
		"empty":      "tests: [{name: x, http: {method: GET, path: /}}]",
		"code":       "tests: [{name: x, grpc: {method: a.B/C}, expect: {code: NotFound}}]",
		"page":       "tests: [{name: x, http: {method: GET, path: /}, expect: {each_page: {status: 200}}}]",
		"env":        "tests: [{name: x, http: {method: GET, path: '/${DUVA_SURELY_UNSET}'}, expect: {status: 200}}]",
		"grpchttp":   "tests: [{name: x, grpc: {method: a.B/C}, expect: {status: 200}}]",
		"allnopage":  "tests: [{name: x, http: {method: GET, path: /}, expect: {status: 200, all_items: {path: $.a, count: 1}}}]",
		"allempty":   "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: $.n, next_to: query.c}, expect: {all_items: {path: $.a}}}]",
		"allorder":   "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: $.n, next_to: query.c}, expect: {all_items: {path: $.a, sorted_by: $.id, order: up}}}]",
		"unquoted":   "tests: [{name: x, http: {method: GET, path: /}, expect: {body: {id: {{ uuid }}}}}]",
		"badmatcher": "tests: [{name: x, http: {method: GET, path: /}, expect: {body: {id: '{{ uuidd }}'}}}]",
		"badheader":  "tests: [{name: x, http: {method: GET, path: /}, expect: {headers: {X: '{{ regex: ( }}'}}}]",
		"retries":    "tests: [{name: x, retries: 99, http: {method: GET, path: /}, expect: {status: 200}}]",
		"latency":    "tests: [{name: x, http: {method: GET, path: /}, expect: {max_latency: fast}}]",
		"wildcardpg": "tests: [{name: x, http: {method: GET, path: /}, paginate: {next_from: '$.a[*]', next_to: query.c}, expect: {each_page: {status: 200}}}]",
	} {
		p := write(t, dir, name+".yaml", body)
		if _, err := contract.Load(p); err == nil {
			t.Errorf("%s: expected validation error", name)
		}
	}

	// Unknown and streaming gRPC methods are rejected before running.
	cfg := &config.Config{}
	cfg.GRPC.Address, cfg.GRPC.ProtoPaths, cfg.GRPC.ProtoFiles = "localhost:1", []string{"testdata"}, []string{"users.proto"}
	for _, m := range []string{"test.v1.Users/Nope", "test.v1.Users/Watch"} {
		f, err := contract.Load(write(t, dir, "m.yaml", "tests: [{name: x, grpc: {method: "+m+"}, expect: {code: OK}}]"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := New(context.Background(), cfg, []*contract.File{f}); err == nil {
			t.Errorf("%s: expected error", m)
		}
	}
}

func write(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func startHTTP(t *testing.T) string {
	pages := map[string]string{
		"":   `{"items":[{"id":1},{"id":2}],"next_cursor":"c2","total":5}`,
		"c2": `{"items":[{"id":3},{"id":4}],"next_cursor":"c3","total":5}`,
		"c3": `{"items":[{"id":5}],"next_cursor":null,"total":5}`,
	}
	broken := map[string]string{
		"":   `{"items":[{"id":1},{"id":3}],"next_cursor":"c2","total":5}`,
		"c2": `{"items":[{"id":2},{"id":3}],"next_cursor":null,"total":5}`,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /users/42", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" && r.Header.Get("Authorization") != "Bearer s3cr3t-token" {
			w.WriteHeader(401)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Version", "1")
		fmt.Fprint(w, `{"id":42,"name":"Ada","updated_at":"2026-01-01T00:00:00Z"}`)
	})
	mux.HandleFunc("GET /users/999", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":{"code":"NOT_FOUND","message":"user not found"}}`)
	})
	mux.HandleFunc("GET /users", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("broken") != "" {
			fmt.Fprint(w, broken[r.URL.Query().Get("cursor")])
			return
		}
		fmt.Fprint(w, pages[r.URL.Query().Get("cursor")])
	})
	mux.HandleFunc("POST /echo", func(w http.ResponseWriter, r *http.Request) {
		var v any
		if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&v) != nil {
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(v)
	})
	mux.Handle("GET /old", http.RedirectHandler("/new", http.StatusFound))
	mux.HandleFunc("GET /slow", func(w http.ResponseWriter, r *http.Request) { time.Sleep(20 * time.Millisecond) })
	var mu sync.Mutex
	calls := map[string]int{}
	mux.HandleFunc("GET /flaky/{key}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.PathValue("key")]++
		n := calls[r.PathValue("key")]
		mu.Unlock()
		if n < 3 { // first two calls fail
			w.WriteHeader(503)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// startGRPC serves test.v1.Users with dynamic messages built from the same
// .proto file, so no generated code is needed.
func startGRPC(t *testing.T) string {
	files, err := (&protocompile.Compiler{Resolver: &protocompile.SourceResolver{ImportPaths: []string{"testdata"}}}).
		Compile(context.Background(), "users.proto")
	if err != nil {
		t.Fatal(err)
	}
	svc := files[0].Services().ByName("Users")
	user := files[0].Messages().ByName("User")

	handler := func(_ any, stream grpc.ServerStream) error {
		full, _ := grpc.MethodFromServerStream(stream)
		md := svc.Methods().ByName(protoreflect.Name(full[strings.LastIndex(full, "/")+1:]))
		req := dynamicpb.NewMessage(md.Input())
		if err := stream.RecvMsg(req); err != nil {
			return err
		}
		resp := dynamicpb.NewMessage(md.Output())
		switch md.Name() {
		case "Get":
			if req.Get(user.Fields().ByName("id")).Int() == 0 {
				return status.Error(codes.NotFound, "user not found")
			}
			stream.SetHeader(metadata.Pairs("x-api-version", "1"))
			resp.Set(user.Fields().ByName("id"), req.Get(user.Fields().ByName("id")))
			resp.Set(user.Fields().ByName("name"), protoreflect.ValueOfString("Ada"))
		case "List":
			name, next := "Ada", "p2"
			if req.Get(md.Input().Fields().ByName("page_token")).String() == "p2" {
				name, next = "Grace", ""
			}
			u := dynamicpb.NewMessage(user)
			u.Set(user.Fields().ByName("name"), protoreflect.ValueOfString(name))
			list := resp.Mutable(md.Output().Fields().ByName("users")).List()
			list.Append(protoreflect.ValueOfMessage(u))
			resp.Set(md.Output().Fields().ByName("next_page_token"), protoreflect.ValueOfString(next))
		}
		return stream.SendMsg(resp)
	}

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.UnknownServiceHandler(handler))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}
