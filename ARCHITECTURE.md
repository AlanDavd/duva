# Duva Architecture

This document explains how Duva (v1 + v2) is built and why. For *what* Duva does and the
contract file format, see [DUVA.md](DUVA.md).

## 1. The big picture

Duva is a pipeline with one rule: **nothing touches the network until every file
has been validated.** A typo in a contract should fail in milliseconds with exit
code 2, not after half the suite has hit staging.

```
 duva.yaml ──► config.Load
                 │ (${ENV} expanded, unknown keys rejected)
                 ▼
 contracts ──► contract.LoadAll ──► contract.Select(--tags)
               (parse, validate, compile:            │
                bodies, matchers, schemas, paths)    ▼
                                    runner.New(transport.NewClient(cfg)).Run
                                      1. client.Check(every request)  ── invalid? exit 2, nothing sent
                                      2. per test:  call := client.Call(test.Request)
                                                    v    := test.Verifier()
                                                    loop: resp := call.Send()
                                                          failures, next, more := v.Check(resp)
                                                          call.SetCursor(next)
                                      │
                                      ▼ FileResult (in file order)
                                    report.New(...).File / Finish ── exit 0/1
```

Exit codes come out of this flow naturally:

| Stage | Outcome | Exit |
|-------|---------|------|
| config / contract / proto / tag selection / request check fails | nothing sent | **2** |
| all tests ran, at least one failed | report printed | **1** |
| all tests ran and passed | report printed | **0** |

Network errors (connection refused, timeout) are **test failures (1)**, not config
errors: an unreachable new service is exactly the thing a contract test should catch.

## 2. Modules and their interfaces

Each package is a **deep module**: a small exported interface, and everything
else unexported. Where the implementation varies, the package exports an
interface type with an unexported implementation behind a constructor.

| Package | Interface (everything a caller sees) | Hidden behind it |
|---------|--------------------------------------|------------------|
| `config` | `Load(path, env) (*Config, error)`, `Decode(yaml, out)` | environment overlay, `${ENV}` expansion on the YAML tree, unknown-key rejection, defaults, which values are credentials |
| `match` | `CompileBody(expected, ignore) (Body, error)` → `Body.Match(actual, strict) []Diff`; `CompileText(s) (Text, error)`; `ParsePath(s) (Path, error)`; `ParseJSON`, `Show` | canonical JSON, exact big-number comparison, `{{ matchers }}`, ignore-path deletion on copies, JSONPath parser |
| `transport` | `NewClient(cfg) Client` → `Check(Request)`, `Call(Request) (Call, error)`, `Close()`; `Call.Send / SetCursor / String`; data types `Request`, `Response` | HTTP and gRPC adapters behind an internal `protocol` seam, lazy setup, descriptor loading (`.proto`, descriptor sets, reflection), dynamic messages, every streaming kind, default headers, OAuth2 tokens, cursor injection, request copying |
| `contract` | `LoadAll / Load(path, Defaults) → *File`, `Select(files, tags)`; `Test{Name, Tags, Retries, Request}`; `Test.Verifier() Verifier` → `Check(resp) (failures, next, more)` | YAML schema, every validation rule, strictness/retry precedence, assertion checks, pagination state, `all_items` |
| `runner` | `New(client, concurrency) Runner` → `Run(ctx, files, onFile) error`; data types `FileResult`, `TestResult` | request pre-checks, worker pool, in-order streaming, retries with backoff, the send → verify → cursor loop |
| `report` | `New(Options) Reporter` → `File(FileResult)`, `Finish(elapsed) (Summary, error)` | secret masking, counting, fan-out to terminal and JSON adapters behind an internal `sink` seam |

What each interface buys:

- **The runner knows no protocol and no assertion.** It drives a `transport.Call`
  and a `contract.Verifier`. Adding WebSockets changes `transport`; adding an
  assertion changes `contract`. Neither touches `runner`.
- **A contract's whole meaning lives in `contract`.** Parsing, validation and
  verification change together, in one package. Previously the runner reached
  into compiled assertion fields.
- **The Verifier is testable without a network.** `contract_test.go` drives
  pagination, `all_items` and `max_pages` by passing hand-built responses to `Check`.
- **Masking can't be forgotten.** Masking happens inside `report`, before any sink,
  so a new output format can't leak secrets.
- **Dependencies are passed in, not created.** `runner.New` takes a `transport.Client`, so
  a fake client can replace the real one in tests.

Dependencies point one way:

```
cmd/duva ──► runner ──► contract ──► transport ──► config
   │           ▲           │             │
   └► report ──┘           └──► match ◄──┘
```

`match` and `config` depend on nothing internal.

Two interfaces have **real seams with two adapters**: `transport.protocol` (HTTP,
gRPC) and `report.sink` (terminal, JSON). Those are where new protocols and new
report formats plug in. `Client`, `Verifier`, `Runner`, `Reporter`, `Body`, `Text`
and `Path` are exported interfaces so callers depend on behaviour, not on a struct
layout. `Config`, `File`, `Test`, `Request`, `Response` and the result types stay
plain structs, because they are data, not behaviour.

Third-party dependencies, each doing something not worth rewriting:

| Dependency | Why |
|------------|-----|
| `gopkg.in/yaml.v3` | YAML with a node API (needed for env expansion and "absent vs null") |
| `google.golang.org/grpc`, `google.golang.org/protobuf` | gRPC client, `dynamicpb`, `protojson` |
| `github.com/bufbuild/protocompile` | compiles `.proto` at runtime, so users don't need `protoc` |
| `github.com/santhosh-tekuri/jsonschema/v6` | JSON Schema 2020-12 validation |
| `github.com/coder/websocket` | WebSocket client: exposes the handshake response, so refused upgrades (401) are assertable |

Everything else (HTTP, flags, concurrency, JSON, JSONPath) is the standard library
or a few dozen lines of our own.

## 3. Key design decisions

### 3.1 One protocol-neutral response shape

Every transport returns the same struct:

```go
type Response struct {
    Status   int         // HTTP
    Code     string      // gRPC, canonical name: NOT_FOUND
    Message  string      // gRPC status message
    Headers  http.Header // HTTP headers, or gRPC header+trailer metadata
    Body     any         // canonical JSON value (see 3.3)
    Duration time.Duration
}
```

Verification, pagination and reporting only see `Response`. A future protocol
(GraphQL, WebSockets, queues) is a new adapter behind `transport`'s internal
`protocol` seam, plus a request block in the contract. The runner doesn't change.

gRPC responses become JSON via `protojson`, so `body`, `ignore`, `schema` and
`max_items` work identically for both protocols.

### 3.2 `${ENV}` expansion on the YAML tree, not the text

`config.Decode` parses YAML into a `yaml.Node` tree, substitutes `${VAR}` inside
scalar values only, then re-decodes with `KnownFields(true)`.

- **Why the tree:** a token containing `: ` or `#` substituted into raw text could
  silently change the document's structure. On the tree it can only ever be a value.
- **Why re-decode:** `KnownFields` rejects typos like `stauts: 200`. Without it a
  misspelled assertion is silently ignored and the test passes, which is the worst
  possible failure mode for a contract tool.
- **Unset variables are hard errors.** Sending `Authorization: Bearer ` (empty)
  produces confusing 401s; failing up front is clearer.

The same decoder is used for `duva.yaml` and contract files.

### 3.3 Canonical JSON and number comparison

Both sides of a comparison are normalized to `map[string]any`, `[]any`, `string`,
`bool`, `nil` and `json.Number` (a JSON round-trip with `UseNumber`, inside
`match`; request bodies get the same treatment at load time). Numbers are compared with `big.Rat`, so:

- `1` equals `1.0` (YAML int vs JSON float),
- `9007199254740993` is compared exactly (float64 would round it, which matters for int64 IDs),
- `1` does **not** equal `"1"`: a type change is a contract break.

### 3.4 "Absent" vs `null`

`body: null` (the field must be present and null) is different from no `body`
at all (don't check). A Go `any` can't tell them apart, so the private YAML schema
in `contract` captures bodies as `yaml.Node`. `Kind == 0` means the key wasn't
written. No `yaml` type leaks out of `contract`.

### 3.5 Matching semantics (`internal/match`)

- **Subset (default):** expected keys must exist and match; extra keys in the
  response are fine, so adding fields in the new service doesn't break contracts.
- **Strict:** extra keys fail. Precedence: `duva.yaml defaults.strict` → file
  `strict` → `expect.strict` → `each_page`/`last_page` `strict`.
- **Arrays always match by length and order.** Reordering is a real break during
  a migration (clients index into lists). Order-insensitive checks go through `schema`.
- **Ignore paths** are deleted from *both* sides before comparing. Deleting an
  array element shifts the rest, which is safe because it happens on both sides.
- Diffs are reported per JSONPath (`$.error.code  expected … got …`), with
  object keys sorted so output is deterministic.

JSONPath is a deliberate subset: `$`, `.key`, `[N]`, `[*]`. `next_from` and
`max_items.path` must point at one value, so `[*]` is rejected there at load time.

### 3.6 Validation happens at load time

`contract.Load` compiles each file once, before anything runs:

- exactly one of `http`/`grpc`; assertions valid for that protocol
  (`status` on gRPC is an error, not ignored);
- gRPC code names checked against the canonical list;
- expected bodies normalized, ignore paths parsed, JSON Schemas compiled
  (relative to the contract file);
- a test that asserts nothing is an error;
- `paginate` requires `each_page`/`last_page`/`all_items` and forbids top-level
  assertions, so where an assertion applies is never ambiguous.

`runner.Run` then calls `transport.Client.Check` on every selected request. That
covers the checks that need config: `base_url` / `address` present for the
protocols actually used, gRPC descriptors load (see §3.18), every gRPC method exists
and the request fits its streaming kind, and `next_to` points somewhere this protocol supports. Protocols are set up
lazily, on the first request that needs them, so an HTTP-only suite never needs
gRPC config. A protocol-level problem (say, no `grpc.address`) is reported once,
not once per test.

### 3.7 Execution model

```go
done := make([]chan FileResult, len(files)) // one buffered slot per file
sem  := make(chan struct{}, concurrency)    // bounds files in flight
```

- Each file runs in its own goroutine, gated by the semaphore. Inside a file,
  tests run **serially in written order**, so later tests may depend on state
  created by earlier ones.
- The reporter reads `done[0]`, `done[1]`, … in order. Output is **deterministic**
  (always file order) yet **streams**: a file is printed as soon as it and every
  file before it have finished.
- A failing test doesn't stop its file; every contract break is reported in one run.
- `Ctrl-C` cancels the context, which aborts in-flight requests.

### 3.8 Pagination

Pagination is split across the two modules that own its halves, and the runner
only connects them:

| Concern | Owner |
|---------|-------|
| where the next token is (`next_from`), page assertions, `max_pages`, `all_items` | `contract.Verifier` |
| where the token goes (`next_to`: `query.X` / `header.X` / `body.a.b` / `request.a.b`) | `transport.Call.SetCursor` |
| the loop | `runner` |

```go
call, v := client.Call(t.Request), t.Verifier()
for {
    resp := call.Send(ctx)
    failures, next, more := v.Check(resp)   // missing / null / "" next → more = false
    if len(failures) > 0 || !more { return }
    call.SetCursor(next)
}
```

Each `Call` owns a deep copy of the request and each `Verifier` owns its page
state, so retries start cleanly from page 1. Page failures are prefixed `page N:`.

### 3.9 HTTP transport details

- **Redirects are not followed.** A `302` is part of the contract and must be assertable.
- Request `body` is sent as JSON with `Content-Type: application/json` (a header
  in the contract overrides it); `raw_body` is sent as-is.
- Response bodies are parsed as JSON when possible, otherwise kept as a string
  (so `body: "OK"` works for `text/plain`), and capped at 32 MB.
- Header names are case-insensitive; multi-value headers are joined with `", "`.

### 3.10 gRPC transport details

- Descriptors come from `.proto` files, descriptor sets or reflection (§3.18);
  requests and responses are `dynamicpb` messages. No generated code and no `protoc`.
- `grpc.NewClient` is lazy: an unreachable server shows up as an `UNAVAILABLE`
  test failure, not a startup crash (except with `reflection: true`, which needs
  the server during setup).
- Header and trailer metadata are merged into `Response.Headers`.
- Responses are rendered with `protojson` using `EmitUnpopulated: true`. Proto3
  can't distinguish `0` from unset, so always emitting the field makes
  `count: 0` assertable.
- **Gotcha, by protojson design:** `int64`/`uint64` fields are JSON *strings*
  (`id: "42"`), and field names are lowerCamelCase (`nextPageToken`). Write
  expectations in that form. Requests accept either naming style.
- On a non-OK status a unary body is `nil`; assert `code` and `message` instead.
  Streams keep the messages that arrived before the error (§3.17).

### 3.20 GraphQL and WebSockets (v4)

**GraphQL is not a new adapter.** The loader turns a `graphql:` block into an
`HTTPRequest` (`POST`, JSON `{query, variables, operationName}`), so default
headers, OAuth2, redaction, retries and body-cursor pagination
(`next_to: body.variables.after`) all come for free. The only new behaviour is
in `contract`: `data` and `errors` compile to `match.Body` values wrapped in
their top-level key (`{data: …}`), and are matched against the same wrapper
built from the response. So diff and ignore paths read `$.data.user.name`, and
strictness covers only that subtree. An absent `errors` key is matched as `[]`.

**WebSocket is the third `protocol` adapter** (`wsProto`, built on
`github.com/coder/websocket`, because the standard library has no client and
`x/net/websocket` hides the handshake status). It shares `http.base_url`
(scheme swapped to `ws`/`wss`), timeout, default headers and OAuth2. A call
dials, writes every `send` message as a text frame, then reads until
`receive` messages, a close frame, or `wait`. The result fits `Response`
unchanged: `Status` 101, handshake headers, and `Body` as the list of
messages. A refused handshake returns the HTTP status and up to 1 KB of its
body instead, so `401` contracts work. Each message is capped at 4 MB, and a
test at 10,000 messages.

### 3.11 Secret masking

Every value substituted from `${ENV}` in a **contract file** is replaced with
`***` in that file's output (failure diffs and request dumps). From
`duva.yaml`, only `${ENV}` values that end up in `http.headers`,
`grpc.metadata` or `auth.oauth2` are masked (`Config.Secrets`, passed as
`report.Options.Secrets`). URLs and addresses stay readable because you need
them for debugging. Values shorter than 4 characters are not masked, since
masking `1` would mangle all output.

Masking is layered, because a secret can reach the output in several ways:

| Where a secret can leak | Defence |
|-------------------------|---------|
| Credential headers in request dumps, even literal ones not from `${ENV}` | `Call.String()` redacts `Authorization`, `Proxy-Authorization`, `Cookie`, `X-API-Key`, `Api-Key`, `X-Auth-Token`, `X-Access-Token`, `X-CSRF-Token` (case-insensitive), keeping the scheme: `Bearer ***` |
| A secret printed URL-encoded (query string) or JSON-escaped (body) | `report` masks every form: raw, `QueryEscape`, `PathEscape`, JSON-escaped |
| A diff value truncated at 80 chars, cutting a secret in half | prefixes of a secret just before `...` are masked too |
| One secret containing another | forms are replaced longest first |
| The OAuth2 access token echoed back by the server | `Client.Secrets()` returns every token issued; the runner adds them to each `FileResult` |
| Escape sequences in text from the server (error bodies, messages) spoofing the terminal | the terminal sink replaces control characters (except newline and tab) with `U+FFFD` |

The OAuth2 token is added when the request is sent, so it never appears in
the request dump in the first place. `auth.oauth2.token_url` must be `https`
(plain `http` only for loopback hosts) because the client secret is sent to it.

### 3.17 gRPC streaming (v3)

Every call goes through `ClientConn.NewStream`; unary is the one-in, one-out
case, so there is a single send/receive path:

1. Encode every request message (`request` is a list for client-streaming and bidi methods).
2. `SendMsg` each one, then `CloseSend`. If a send fails, the server ended the
   call, and the status comes from the receive loop.
3. `RecvMsg` until `io.EOF` (OK) or a status error.

The result fits the existing `Response`: for server-streaming and bidi methods
`Body` is the JSON list of messages received, so strict/subset matching,
`ignore: $[*].x`, schema and `max_items: {path: $}` all work on the sequence.
Nothing in `contract` or `runner` knows about streams. `Client.Check` rejects a
request shape that doesn't fit the method kind (a list for a unary method, one
message for a client stream) and `paginate` on a stream, before anything is sent.

Not interleaved: bidi sends everything first. A conversation mode (send, expect,
send…) would need a new assertion shape; add it when someone needs it.

### 3.18 Descriptor sources (v3)

`.proto` files (`protocompile`), descriptor sets (`FileDescriptorSet` files) and
server reflection all produce `FileDescriptorProto`s. One function links them, in
dependency order, into a `protoregistry.Files`, and `dynamicpb.NewTypes` over that
registry is the protojson resolver. Imports missing from a set or a reflection
response fall back to the well-known types compiled into the binary.
Reflection (`grpc.reflection.v1`) lists the services, fetches the file for
each one, then any dependencies the server didn't send. It runs once, inside the
lazy gRPC setup, so the pre-check in `Runner.Run` is the only step that touches
the network before tests start. A failure there is exit 2.

### 3.19 Environments, default headers and OAuth2 (v3)

- **Environments** are merged on the YAML node tree before `${ENV}` expansion:
  `environments.NAME` is deep-merged over the top level (maps merge, anything
  else replaces), and the `environments` key is dropped. So only the chosen
  environment's variables must exist, and unknown keys inside it are still
  rejected by the strict decode.
- **Default headers/metadata** are merged into the `Call`'s private copy of
  the request (case-insensitive, the test's value wins). They show up in
  request dumps like any other header.
- **OAuth2** is a `tokenSource` created in `NewClient` and shared by both
  adapters. It holds a mutex across the fetch, so concurrent first calls wait for
  a single token request. It refreshes 30s before `expires_in`, and a request that
  already has `Authorization` skips it.

### 3.12 Matchers (v2)

An expected **string** of the form `"{{ ... }}"` is a matcher (`match/matcher.go`).
`Body.Match` checks it whenever the comparison reaches a string, so matchers work at
any depth and inside arrays. `Text.Match` does the same for headers and metadata.

- `CompileBody` and `CompileText` validate every matcher at **load time**, so
  `{{ uuidd }}` or a bad regex is exit 2, not a confusing failure later.
- An *unquoted* `{{ uuid }}` is a YAML flow map with a map key, which can't become JSON.
  The load error says so and tells the user to quote it.
- Matchers are parsed again on each compare. Regex compilation is microseconds, far
  below a network round trip, so there's no cache.
- Matching a literal string that looks like `{{ x }}` isn't supported (no escape yet).

### 3.13 Latency budgets (v2)

`Response.Duration` covers request start to **last body byte**, because a slow body
is a slow response. The `Verifier` compares it to `max_latency`. With pagination the budget
lives in `each_page`/`last_page` and applies per request.

### 3.14 Retries (v2)

`runFile` wraps `runTest` in a retry loop. Retrying the whole test is correct because
each attempt gets a new `Call` (a fresh copy of the request) and a new `Verifier`
(fresh page state), so a retried pagination test starts again from page 1.

- Effective retries are worked out by `contract` (`duva.yaml defaults.retries` → test
  `retries`, 0–10) and exposed as `Test.Retries`.
- Backoff is linear (0.5s × attempt) and is cancelled by Ctrl-C.
- `TestResult.Attempts` is set, and reporters flag tests that passed after more than one attempt as flaky.

### 3.15 Cross-page checks: `all_items` (v2)

The `Verifier` appends each page's items (`all_items.path`) to one list and keeps
the first page's body. After the last page it runs:

| Check | How |
|-------|-----|
| `count` / `count_from` | `len(items)` vs a constant, or vs an integer field of the first page |
| `unique_by` | map keyed by the JSON encoding of the value, so `1` and `"1"` stay distinct |
| `sorted_by` + `order` | adjacent pairs compared as numbers (`big.Rat`) or strings; equal neighbours are fine; stops at the first violation |

These checks only run when every page passed `each_page`, so a broken page is reported
as a page failure first.

### 3.16 Reporting pipeline (v2)

```
Reporter.File ──► mask + count ──► terminal sink (stdout, or stderr with json:-)
                               └──► json sink     (collected, written by Finish)
```

Masking happens once, inside `report`, before results reach any sink. Every
format gets the same redacted results, and a new format can't leak secrets by
forgetting to mask. Masking works on a copy, so the input isn't modified. Adding JUnit
later is one more `sink` adapter plus a `--report junit:PATH` case.

## 4. Testing

Every test goes through a module's public interface. Nothing tests past it.

| Test | Interface exercised | What it covers |
|------|---------------------|----------------|
| `match/match_test.go` | `CompileBody`, `CompileText`, `ParsePath` | subset vs strict, exact big integers, types, array order/length, ignore paths (and that `actual` isn't mutated), every matcher, compile-time errors |
| `contract/contract_test.go` `TestLoadRejectsBadContracts` | `Load` | every load-time exit-2 path: unknown keys, missing name, both protocols, empty expect, bad code names, `each_page` without `paginate`, unset env, wrong-protocol assertions, unquoted/unknown matchers, bad retries/latency, wildcard `next_from`, missing schema |
| `contract/contract_test.go` `TestDefaultsTagsAndSelect` | `Load`, `Select`, `Verifier` | file/test tag merge, retry and strictness precedence, `Select` leaving its input unchanged |
| `contract/contract_test.go` `TestVerifierPagination` | `Verifier.Check` | pagination with no network: cursor hand-off, last page, `all_items` count/duplicates, `max_pages`, fresh state per run |
| `report/report_test.go` | `New`, `Reporter` | masking in terminal and JSON, input not modified, summary and JSON agree |
| `runner/runner_test.go` `TestEndToEnd` | `runner.New` + real `transport.NewClient` | real `httptest` and gRPC servers (dynamic messages from `testdata/users.proto`): headers, schema, strict + ignore, POST, redirects, HTTP and gRPC pagination, matchers, latency, retries, `all_items`, server/client/bidi streams (including a stream that fails midway). The gRPC contracts run three times: from `.proto` files, from a descriptor set, and over server reflection. Tests named `FAIL …` must fail. |
| `runner/runner_test.go` `TestRunRejectsInvalidRequests` | `Runner.Run` | unknown gRPC method, request shape vs stream kind, paginating a stream, bad cursor target, missing protocol config: `Run` returns an error and sends nothing |
| `transport/transport_test.go` | `NewClient`, `Call.Send` | OAuth2: one token for 8 concurrent calls, Basic client auth and scopes, a test's own `Authorization` wins, token errors fail the call; default headers merge under test headers |
| `runner/runner_test.go` (v4 contracts) | `runner.New` + real `transport.NewClient` | GraphQL `data`/`errors` helpers, strict data, query files, cursor pagination via variables; WebSocket send/receive/wait, close by server, refused handshake (401), auth header, message caps |
| `config/config_test.go` | `Load(path, env)` | environment deep-merge, unset vars in other environments ignored, unknown environment, credential-only `Secrets` |

Run with `go test -race ./...`.

## 5. Known limits and where they'd change

| Limit | Upgrade path |
|-------|--------------|
| `**` globs aren't expanded by Duva; pass a directory (walked recursively) or let the shell expand | add a doublestar matcher if Windows CI needs it |
| No `$${` escape for a literal `${` in contracts | add when someone needs it |
| Response body cap 32 MB, read fully into memory | stream if large payload contracts show up |
| One shared gRPC connection | per-file connections if multiplexing becomes a bottleneck |
| Secrets < 4 chars are not masked | — |
| Pagination stops at the first failing page | report all pages if users ask |
| Streams and WebSockets aren't interleaved: all messages are sent, then all responses read | add a conversation mode (`steps: [{send}, {expect}]`) if contracts need it |
| WebSocket close codes aren't assertable; binary frames are compared like text (parsed as JSON if possible, else a string) | expose the close status in `Response` when someone needs it |
| GraphQL is `POST` + JSON only (no `GET` queries, no multipart uploads) | add when needed |
| A server stream that never ends runs until `grpc.timeout`; more than 10,000 messages is an error (memory bound) | add a `max_messages` stop if long-lived watch streams need testing |
| Contract files can reference any environment variable and send it to the target | contracts are code: review them like code, and give CI jobs only the secrets they need |
| Reflection uses `grpc.reflection.v1` only | fall back to `v1alpha` for old servers |
| OAuth2 sends client credentials with HTTP Basic only | add `client_secret_post` if a provider rejects Basic |
| Retry backoff is fixed (0.5s × attempt) | add `retry_delay` to config if environments need tuning |
| No escape for a literal `{{ x }}` string in `body` | add `\{{` escaping when someone needs it |
| `all_items` holds every item in memory | fine for contract-sized lists; stream counts if suites page through millions |

For planned features (more protocols, value capture, live diff), see the roadmap in [DUVA.md](DUVA.md#10-roadmap).
Each new protocol plugs in at the `transport.Response` seam (§3.1).
