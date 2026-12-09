# Duva Architecture

This document explains how Duva (v1 + v2) is built and why. For *what* Duva does and the
contract file format, see [DUVA.md](DUVA.md).

## 1. The big picture

Duva is a pipeline with one rule: **nothing touches the network until every file
has been validated.** A typo in a contract should fail in milliseconds with exit
code 2, not after half the suite has hit staging.

```
 duva.yaml ──► config.Load ─┐
                            │  (${ENV} expanded, unknown keys rejected)
 contracts/*.yaml ──► contract.Load ──► runner.Select(--tags) ──► runner.New
                     (parse + validate:     (filter tests)      (build transports,
                      schemas compiled,                          compile .proto,
                      paths parsed,                              resolve gRPC methods)
                      bodies normalized)                               │
                                                                       ▼
                     report.Terminal ◄── FileResult ◄── runner.Run (files ∥, tests in order)
                       (mask secrets,                       │
                        exit 0/1)                           ▼
                                               transport.HTTP / transport.GRPC
                                                            │
                                                            ▼
                                                 transport.Response ──► check()
                                                 (protocol-neutral)    (match.Compare,
                                                                        JSON Schema, …)
```

Exit codes come out of this flow naturally:

| Stage | Outcome | Exit |
|-------|---------|------|
| config / contract / proto / tag selection fails | nothing sent | **2** |
| all tests ran, at least one failed | report printed | **1** |
| all tests ran and passed | report printed | **0** |

Network errors (connection refused, timeout) are **test failures (1)**, not config
errors: an unreachable new service is exactly the thing a contract test should catch.

## 2. Package layout

```
cmd/duva/main.go           CLI: init, run, flags, contract discovery, exit codes
internal/config            duva.yaml + the ${ENV}-expanding YAML decoder
internal/contract          contract types, loading, all offline validation
internal/match             JSON comparison (subset/strict) + JSONPath subset
internal/transport         HTTP and gRPC executors → transport.Response
internal/runner            scheduling, pagination loop, assertion checks
internal/report            terminal output, secret masking
```

Dependencies point one way: `cmd → runner → {transport, contract, match, config}`,
`report → runner`. `match` depends on nothing internal, so it is trivially testable.

Third-party dependencies, each doing something not worth rewriting:

| Dependency | Why |
|------------|-----|
| `gopkg.in/yaml.v3` | YAML with a node API (needed for env expansion and "absent vs null") |
| `google.golang.org/grpc`, `google.golang.org/protobuf` | gRPC client, `dynamicpb`, `protojson` |
| `github.com/bufbuild/protocompile` | compiles `.proto` at runtime, so users don't need `protoc` |
| `github.com/santhosh-tekuri/jsonschema/v6` | JSON Schema 2020-12 validation |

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

Matching, pagination and reporting only see `Response`. That is the seam for
future protocols (GraphQL, WebSockets, queues): a new protocol is a new
transport plus a request block in the contract, nothing else changes.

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
`bool`, `nil` and `json.Number` (`match.Normalize`, a JSON round-trip with
`UseNumber`). Numbers are compared with `big.Rat`, so:

- `1` equals `1.0` (YAML int vs JSON float),
- `9007199254740993` is compared exactly (float64 would round it, which matters for int64 IDs),
- `1` does **not** equal `"1"`: a type change is a contract break.

### 3.4 "Absent" vs `null`

`body: null` (the field must be present and null) is different from no `body`
at all (don't check). A Go `any` can't tell them apart, so request/expect bodies
are captured as `yaml.Node`. `Kind == 0` means the key wasn't written.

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

`contract.Load` does all offline work once, before anything runs:

- exactly one of `http`/`grpc`; assertions valid for that protocol
  (`status` on gRPC is an error, not ignored);
- gRPC code names checked against the canonical list;
- expected bodies normalized, ignore paths parsed, JSON Schemas compiled
  (relative to the contract file);
- a test that asserts nothing is an error;
- `paginate` requires `each_page`/`last_page` and forbids top-level assertions,
  so where an assertion applies is never ambiguous.

`runner.New` then does the checks that need config: `base_url` / `address` present
for the protocols actually used, `.proto` files compile, and every gRPC method
exists and is unary. Transports are only created for protocols the selected
tests use, so an HTTP-only suite never needs gRPC config.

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

`runner.prepare` builds a **mutable copy** of the test's request and returns three
closures: `send`, `setNext(token)` and `describe`. The pagination loop is then
protocol-agnostic:

```
for page := 1; ; page++ {
    resp := send()
    next := resp.Body at next_from            // missing / null / "" → last page
    check each_page (and last_page if last)   // first failing page stops the test
    if last → pass
    if page == max_pages → fail               // guards against servers that never stop
    setNext(next)                             // query.X | header.X | body.a.b | request.a.b
}
```

Failures are prefixed `page N:` so you know which page broke.

### 3.9 HTTP transport details

- **Redirects are not followed.** A `302` is part of the contract and must be assertable.
- Request `body` is sent as JSON with `Content-Type: application/json` (a header
  in the contract overrides it); `raw_body` is sent as-is.
- Response bodies are parsed as JSON when possible, otherwise kept as a string
  (so `body: "OK"` works for `text/plain`), and capped at 32 MB.
- Header names are case-insensitive; multi-value headers are joined with `", "`.

### 3.10 gRPC transport details

- `.proto` files are compiled at startup with `protocompile`; requests and
  responses are `dynamicpb` messages. No generated code and no `protoc`.
- `grpc.NewClient` is lazy: an unreachable server shows up as an `UNAVAILABLE`
  test failure, not a startup crash.
- Header and trailer metadata are merged into `Response.Headers`.
- Responses are rendered with `protojson` using `EmitUnpopulated: true`. Proto3
  can't distinguish `0` from unset, so always emitting the field makes
  `count: 0` assertable.
- **Gotcha, by protojson design:** `int64`/`uint64` fields are JSON *strings*
  (`id: "42"`), and field names are lowerCamelCase (`nextPageToken`). Write
  expectations in that form. Requests accept either naming style.
- On a non-OK status the body is `nil`; assert `code` and `message` instead.

### 3.11 Secret masking

Every value substituted from `${ENV}` in a **contract file** is replaced with
`***` in that file's output (failure diffs and request dumps). Values from
`duva.yaml` are not masked, because they're URLs and addresses you need for
debugging. Values shorter than 4 characters are not masked, since masking `1`
would mangle all output.

### 3.12 Matchers (v2)

An expected **string** of the form `"{{ ... }}"` is a matcher (`match/matcher.go`).
`match.Compare` checks it when it reaches a string, so matchers work at any depth,
inside arrays, and in headers and metadata (`match.StringMatches`).

- `match.ValidateMatchers` walks every expected body and header at **load time**, so
  `{{ uuidd }}` or a bad regex is exit 2, not a confusing failure later.
- An *unquoted* `{{ uuid }}` is a YAML flow map with a map key, which can't become JSON.
  The load error says so and tells the user to quote it.
- Matchers are parsed again on each compare. Regex compilation is microseconds, far
  below a network round trip, so there's no cache.
- Matching a literal string that looks like `{{ x }}` isn't supported (no escape yet).

### 3.13 Latency budgets (v2)

`Response.Duration` covers request start to **last body byte**, because a slow body
is a slow response. `check()` compares it to `max_latency`. With pagination the budget
lives in `each_page`/`last_page` and applies per request.

### 3.14 Retries (v2)

`runFile` wraps `runTest` in a retry loop. Retrying the whole test is correct because
`prepare` builds a fresh copy of the request each time, so a retried pagination test
starts again from page 1.

- Effective retries: `duva.yaml defaults.retries` → test `retries` (0–10).
- Backoff is linear (0.5s × attempt) and is cancelled by Ctrl-C.
- `TestResult.Attempts` is set, and reporters flag tests that passed after more than one attempt as flaky.

### 3.15 Cross-page checks: `all_items` (v2)

The pagination loop appends each page's items (`all_items.path`) to one list and keeps
the first page's body. After the last page, `checkAllItems` runs:

| Check | How |
|-------|-----|
| `count` / `count_from` | `len(items)` vs a constant, or vs an integer field of the first page |
| `unique_by` | map keyed by the JSON encoding of the value, so `1` and `"1"` stay distinct |
| `sorted_by` + `order` | adjacent pairs compared as numbers (`big.Rat`) or strings; equal neighbours are fine; stops at the first violation |

These checks only run when every page passed `each_page`, so a broken page is reported
as a page failure first.

### 3.16 Reporting pipeline (v2)

```
FileResult ──► report.Mask ──► report.Terminal (stdout, or stderr with json:-)
                         └──► report.JSON     (collected, written once at the end)
```

Masking moved out of the terminal reporter into `report.Mask`, so **every** reporter
gets the same redacted results and a new format can't leak secrets by forgetting to
mask. `Mask` returns a copy and leaves its input unchanged. Adding JUnit later is one more `File`
sink plus a `--report junit:PATH` case.

## 4. Testing

| Test | What it covers |
|------|----------------|
| `internal/match/match_test.go` | subset vs strict, exact big-int comparison, type mismatches, array order/length, JSONPath get/delete |
| `internal/runner/runner_test.go` `TestEndToEnd` | real `httptest` server and a real gRPC server (dynamic messages from `testdata/users.proto`), with contracts loaded from YAML. Covers headers, schema, strict + ignore, POST bodies, redirects, HTTP and gRPC pagination, `max_pages`, gRPC metadata and status codes. Tests named `FAIL …` must fail. |
| `internal/match/match_test.go` `TestMatchers` | every matcher passing and failing, load-time validation, header matching |
| `internal/report/report_test.go` | masking without changing the input, JSON report structure |
| `TestEndToEnd` (v2 cases) | matchers, latency in and over budget, retries recovering a flaky endpoint vs. running out, `all_items` passing and catching duplicates, disorder and a wrong total |
| `internal/runner/runner_test.go` `TestContractValidation` | every exit-2 path: unknown keys, both protocols, empty expect, bad code names, `each_page` without `paginate`, unset env, wrong-protocol assertions, wildcard in `next_from`, unknown/streaming gRPC methods |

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
| Retry backoff is fixed (0.5s × attempt) | add `retry_delay` to config if environments need tuning |
| No escape for a literal `{{ x }}` string in `body` | add `\{{` escaping when someone needs it |
| `all_items` holds every item in memory | fine for contract-sized lists; stream counts if suites page through millions |

For features planned after v1 (latency budgets, error schema, JUnit/JSON reports,
streaming, more protocols), see the roadmap in [DUVA.md](DUVA.md#10-roadmap).
Each new protocol plugs in at the `transport.Response` seam (§3.1).
