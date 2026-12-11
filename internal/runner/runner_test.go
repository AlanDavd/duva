package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/AlanDavd/duva/internal/config"
	"github.com/AlanDavd/duva/internal/contract"
	"github.com/AlanDavd/duva/internal/transport"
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
	write(t, dir, "users.graphql", `query Users($after: String) { users(first: 2, after: $after) { nodes { id } pageInfo { endCursor } } }`)
	write(t, dir, "v4.yaml", `
tags: [v4]
tests:
  - name: graphql query
    graphql:
      query: "query GetUser($id: ID!) { user(id: $id) { id name } }"
      variables: {id: "42"}
      operation: GetUser
    expect:
      status: 200
      headers: {X-Operation: GetUser}
      data: {user: {id: "42", name: Ada}}
      errors: []
  - name: graphql error helper
    graphql: {query: "{ user(id: 7) { id } }"}
    expect:
      status: 200
      data: {user: null}
      errors: [{message: user not found, extensions: {code: NOT_FOUND}}]
      ignore: ["$.errors[*].locations"]
  - name: FAIL graphql unexpected errors
    graphql: {query: "{ user(id: 7) { id } }"}
    expect: {errors: []}
  - name: FAIL graphql strict data
    graphql: {query: "query($id: ID!) { user(id: $id) { id name } }", variables: {id: "42"}}
    expect: {strict: true, data: {user: {id: "42"}}}
  - name: graphql cursor pagination from a query file
    graphql: {query_file: ./users.graphql}
    paginate: {next_from: $.data.users.pageInfo.endCursor, next_to: body.variables.after}
    expect:
      each_page: {status: 200, errors: []}
      all_items: {path: $.data.users.nodes, count: 3, unique_by: $.id}
  - name: websocket conversation until the server closes
    websocket: {path: /ws, send: [{type: ping}, bye]}
    expect:
      status: 101
      body: [{type: hello}, {echo: {type: ping}}]
  - name: websocket stops after receive messages
    websocket: {path: /ws, send: [{n: 1}, {n: 2}, {n: 3}], receive: 2}
    expect: {status: 101, body: [{type: hello}, {echo: {n: 1}}]}
  - name: websocket wait ends a quiet connection
    websocket: {path: /ws, wait: 100ms}
    expect: {status: 101, body: [{type: hello}], max_latency: 2s}
  - name: FAIL websocket sequence differs
    websocket: {path: /ws, send: [{n: 1}, bye]}
    expect: {body: [{type: hello}, {echo: {n: 2}}]}
  - name: websocket handshake refused is an http response
    websocket: {path: /ws-auth}
    expect: {status: 401, body: {error: unauthorized}}
  - name: websocket with auth header
    websocket: {path: /ws-auth, headers: {Authorization: "Bearer ${TEST_TOKEN}"}, send: [bye]}
    expect: {status: 101, body: [{type: hello}]}
  - name: FAIL websocket max messages
    websocket: {path: /ws, send: [{n: 1}, {n: 2}, bye]}
    expect: {status: 101, max_items: {path: $, count: 2}}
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
  - name: server stream is a list of messages
    grpc: {method: test.v1.Users/Watch, request: {id: 2}}
    expect: {code: OK, body: [{id: "1", name: user1}, {id: "2", name: user2}]}
  - name: server stream that fails keeps what arrived
    grpc: {method: test.v1.Users/Watch, request: {id: 99}}
    expect: {code: UNAVAILABLE, message: stream broke, body: [{name: user1}], max_items: {path: $, count: 1}}
  - name: FAIL server stream sequence differs
    grpc: {method: test.v1.Users/Watch, request: {id: 3}}
    expect: {code: OK, body: [{id: "1"}, {id: "2"}]}
  - name: client stream
    grpc: {method: test.v1.Users/Join, request: [{name: a}, {name: b}, {name: c}]}
    expect: {code: OK, body: {name: "a,b,c"}}
  - name: bidi stream
    grpc: {method: test.v1.Users/Echo, request: [{name: a}, {name: b}]}
    expect: {code: OK, strict: true, body: [{name: hi a}, {name: hi b}], ignore: ["$[*].id", "$[*].age"]}
  - name: empty server stream
    grpc: {method: test.v1.Users/Watch, request: {id: 0}}
    expect: {code: OK, body: []}
`)

	cfg := &config.Config{}
	cfg.HTTP.BaseURL, cfg.HTTP.Timeout = httpURL, 5e9
	cfg.GRPC.Address, cfg.GRPC.Timeout = grpcAddr, 5e9
	cfg.GRPC.ProtoPaths, cfg.GRPC.ProtoFiles = []string{"testdata"}, []string{"users.proto"}
	retryDelay = time.Millisecond
	if ran := runAll(t, cfg, dir, "http.yaml", "grpc.yaml", "v2.yaml", "v4.yaml"); ran != 38 {
		t.Errorf("ran %d tests, want 38", ran)
	}

	// The same gRPC contracts with descriptors from a descriptor set and
	// from server reflection.
	sets := *cfg
	sets.GRPC.ProtoFiles, sets.GRPC.DescriptorSets = nil, []string{descriptorSet(t, dir)}
	refl := *cfg
	refl.GRPC.ProtoFiles, refl.GRPC.Reflection = nil, true
	for name, c := range map[string]*config.Config{"descriptor set": &sets, "reflection": &refl} {
		t.Run(name, func(t *testing.T) {
			if ran := runAll(t, c, dir, "grpc.yaml"); ran != 9 {
				t.Errorf("ran %d tests, want 9", ran)
			}
		})
	}
}

// runAll runs the named contract files and checks each test's outcome.
func runAll(t *testing.T, cfg *config.Config, dir string, names ...string) int {
	t.Helper()
	var files []*contract.File
	for _, name := range names {
		f, err := contract.Load(filepath.Join(dir, name), contract.Defaults{})
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	client := transport.NewClient(cfg)
	defer client.Close()

	ran := 0
	err := New(client, 2).Run(context.Background(), files, func(fr FileResult) {
		for _, tr := range fr.Tests {
			ran++
			t.Logf("%s (attempts %d): %q", tr.Name, tr.Attempts, tr.Failures)
			wantFail := strings.HasPrefix(tr.Name, "FAIL")
			if gotFail := len(tr.Failures) > 0; gotFail != wantFail {
				t.Errorf("%s: failures=%q", tr.Name, tr.Failures)
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return ran
}

// descriptorSet writes testdata/users.proto as a FileDescriptorSet, like
// `protoc --include_imports --descriptor_set_out`.
func descriptorSet(t *testing.T, dir string) string {
	files, err := (&protocompile.Compiler{Resolver: &protocompile.SourceResolver{ImportPaths: []string{"testdata"}}}).
		Compile(context.Background(), "users.proto")
	if err != nil {
		t.Fatal(err)
	}
	b, err := proto.Marshal(&descriptorpb.FileDescriptorSet{File: []*descriptorpb.FileDescriptorProto{protodesc.ToFileDescriptorProto(files[0])}})
	if err != nil {
		t.Fatal(err)
	}
	return write(t, dir, "users.pb", string(b))
}

// Requests that load fine but can't be sent (unknown gRPC method, request
// shape that doesn't fit the streaming kind, paginating a stream, bad cursor
// target, missing config) fail Run before anything is sent.
func TestRunRejectsInvalidRequests(t *testing.T) {
	dir := t.TempDir()
	cfg := &config.Config{}
	cfg.GRPC.Address, cfg.GRPC.ProtoPaths, cfg.GRPC.ProtoFiles = "localhost:1", []string{"testdata"}, []string{"users.proto"}
	for name, body := range map[string]string{
		"unknown":     "tests: [{name: x, grpc: {method: test.v1.Users/Nope}, expect: {code: OK}}]",
		"stream+page": "tests: [{name: x, grpc: {method: test.v1.Users/Watch}, paginate: {next_from: $.n, next_to: request.c}, expect: {each_page: {code: OK}}}]",
		"list2unary":  "tests: [{name: x, grpc: {method: test.v1.Users/Get, request: [{id: 1}]}, expect: {code: OK}}]",
		"one2client":  "tests: [{name: x, grpc: {method: test.v1.Users/Join, request: {name: a}}, expect: {code: OK}}]",
		"cursor":      "tests: [{name: x, grpc: {method: test.v1.Users/List}, paginate: {next_from: $.n, next_to: query.c}, expect: {each_page: {code: OK}}}]",
		"nohttp":      "tests: [{name: x, http: {method: GET, path: /}, expect: {status: 200}}]",
		"nows":        "tests: [{name: x, websocket: {path: /ws}, expect: {status: 101}}]",
	} {
		f, err := contract.Load(write(t, dir, name+".yaml", body), contract.Defaults{})
		if err != nil {
			t.Fatal(err)
		}
		client := transport.NewClient(cfg)
		sent := false
		err = New(client, 1).Run(context.Background(), []*contract.File{f}, func(FileResult) { sent = true })
		if err == nil || sent {
			t.Errorf("%s: expected an error before running, got err=%v sent=%v", name, err, sent)
		}
		client.Close()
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
	mux.HandleFunc("POST /graphql", graphql)
	mux.HandleFunc("GET /ws", wsEcho)
	mux.HandleFunc("GET /ws-auth", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer s3cr3t-token" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"unauthorized"}`)
			return
		}
		wsEcho(w, r)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// graphql fakes two fields: user(id) and users(after) with cursor pages.
func graphql(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Query         string         `json:"query"`
		Variables     map[string]any `json:"variables"`
		OperationName string         `json:"operationName"`
	}
	if r.Header.Get("Content-Type") != "application/json" || json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(400)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Operation", req.OperationName)
	switch {
	case strings.Contains(req.Query, "users("):
		pages := map[any]string{
			nil:  `{"data":{"users":{"nodes":[{"id":"1"},{"id":"2"}],"pageInfo":{"endCursor":"c2"}}}}`,
			"c2": `{"data":{"users":{"nodes":[{"id":"3"}],"pageInfo":{"endCursor":null}}}}`,
		}
		fmt.Fprint(w, pages[req.Variables["after"]])
	case req.Variables["id"] == "42":
		fmt.Fprint(w, `{"data":{"user":{"id":"42","name":"Ada"}}}`)
	default:
		fmt.Fprint(w, `{"data":{"user":null},"errors":[{"message":"user not found","locations":[{"line":1,"column":3}],"extensions":{"code":"NOT_FOUND"}}]}`)
	}
}

// wsEcho greets, echoes each JSON message as {"echo": msg}, and closes on "bye".
func wsEcho(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	conn.Write(ctx, websocket.MessageText, []byte(`{"type":"hello"}`))
	for {
		_, msg, err := conn.Read(ctx)
		if err != nil {
			return
		}
		if string(msg) == "bye" {
			conn.Close(websocket.StatusNormalClosure, "bye")
			return
		}
		conn.Write(ctx, websocket.MessageText, []byte(`{"echo":`+string(msg)+`}`))
	}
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

	userName := func(name string) *dynamicpb.Message {
		u := dynamicpb.NewMessage(user)
		u.Set(user.Fields().ByName("name"), protoreflect.ValueOfString(name))
		return u
	}
	handler := func(_ any, stream grpc.ServerStream) error {
		full, _ := grpc.MethodFromServerStream(stream)
		md := svc.Methods().ByName(protoreflect.Name(full[strings.LastIndex(full, "/")+1:]))
		if md.IsStreamingClient() {
			var names []string
			for {
				req := dynamicpb.NewMessage(user)
				err := stream.RecvMsg(req)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					return err
				}
				name := req.Get(user.Fields().ByName("name")).String()
				names = append(names, name)
				if md.Name() == "Echo" {
					if err := stream.SendMsg(userName("hi " + name)); err != nil {
						return err
					}
				}
			}
			if md.Name() == "Join" {
				return stream.SendMsg(userName(strings.Join(names, ",")))
			}
			return nil
		}
		req := dynamicpb.NewMessage(md.Input())
		if err := stream.RecvMsg(req); err != nil {
			return err
		}
		resp := dynamicpb.NewMessage(md.Output())
		switch md.Name() {
		case "Watch":
			n := req.Get(user.Fields().ByName("id")).Int()
			for i := int64(1); i <= n; i++ {
				u := userName(fmt.Sprint("user", i))
				u.Set(user.Fields().ByName("id"), protoreflect.ValueOfInt64(i))
				if err := stream.SendMsg(u); err != nil {
					return err
				}
				if n == 99 {
					return status.Error(codes.Unavailable, "stream broke")
				}
			}
			return nil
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
	rpb.RegisterServerReflectionServer(srv, reflection.NewServerV1(reflection.ServerOptions{
		Services:           services{svc.FullName(): {}},
		DescriptorResolver: files.AsResolver(),
	}))
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

// services lists the dynamic service for reflection (the unknown-service
// handler doesn't register it with the server).
type services map[protoreflect.FullName]struct{}

func (s services) GetServiceInfo() map[string]grpc.ServiceInfo {
	out := map[string]grpc.ServiceInfo{}
	for name := range s {
		out[string(name)] = grpc.ServiceInfo{}
	}
	return out
}
