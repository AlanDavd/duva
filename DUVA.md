# Duva: Contract Enforcer for Service Migrations

## 1. Problem

When a service is upgraded or rewritten (for example, Python to Go or a monolith to microservices), the new implementation must keep the **exact public contract** of the old one: the same payloads, status codes, headers, pagination behaviour and error shapes. Unit tests live inside the codebase being replaced, so they don't carry over. Teams need a **black-box test suite that lives outside the service**, speaks HTTP and gRPC, and can run unchanged against the old and new implementations.

## 2. What Duva is

- A **CLI tool** written in **Go** and shipped as a single static binary. There is no UI and no daemon.
- Contracts are **hand-written YAML files**. Each one declares an input request and its expected output.
- Duva sends the requests to a target service, checks the responses against the expectations, and **exits 0 or 1**. That is all it needs to fit into any CI pipeline.
- It is protocol-agnostic by design. **It supports HTTP, gRPC (unary and streaming), GraphQL and WebSockets**, and message queues come later (see §10).

### Non-goals (v1)
- **Seeding or cleaning test data.** The user prepares state before running Duva, using fixtures, migrations or scripts.
- Load or performance testing.
- Any UI or dashboard.

## 3. CLI

```
duva init                         # scaffold duva.yaml + contracts/example.yaml
duva run [paths/globs...]         # run contracts (default: ./contracts/**/*.yaml)
    --config duva.yaml            # config file path
    --env staging                 # apply environments.staging from the config (default: $DUVA_ENV)
    --tags users,billing          # only run tests that have any of these tags
    --concurrency 4               # number of files run in parallel (default: NumCPU)
    --report json:out.json        # also write a JSON report ("json:-" = stdout)
```

**Exit codes**
| Code | Meaning |
|------|---------|
| 0 | All tests passed |
| 1 | One or more tests failed |
| 2 | Config or contract file error (bad YAML, unknown field, missing env var, unknown environment, unparseable .proto, reflection failure) |

## 4. Configuration: `duva.yaml`

```yaml
http:
  base_url: ${API_URL}            # env var substitution, so secrets stay in CI
  timeout: 10s
  headers:                        # sent on every request; a test's own headers win
    X-Client: duva

grpc:
  address: ${GRPC_ADDR}           # host:port
  tls: false
  metadata:                       # sent on every call; a test's own metadata wins
    x-client: duva
  # Where method descriptors come from: any mix of the first two, or reflection alone.
  proto_paths:                    # directories searched for imports
    - ./proto
  proto_files:
    - users/v1/users.proto
  descriptor_sets:                # protoc --include_imports --descriptor_set_out, or buf build -o
    - ./gen/users.pb
  # reflection: true              # ask the server (grpc.reflection.v1); no .proto files needed

auth:
  oauth2:                         # client-credentials grant; token sent as Authorization: Bearer
    token_url: ${TOKEN_URL}
    client_id: ${CLIENT_ID}
    client_secret: ${CLIENT_SECRET}
    scopes: [users.read]
    audience: https://api.example.com   # optional (Auth0 and similar)

defaults:
  strict: false                   # subset matching by default (see §6.1)
  retries: 0                      # extra attempts for a failing test (see §6.7)

environments:                     # duva run --env staging
  staging:
    http:
      base_url: https://staging.example.com
      headers: {X-Tenant: staging}
  legacy:
    http: {base_url: https://legacy.internal}
    auth: {oauth2: {token_url: https://legacy-idp/token, client_id: duva, client_secret: "${LEGACY_SECRET}"}}
```

**Environment variables**
- `${VAR}` is substituted anywhere in `duva.yaml` and in contract files.
- A referenced variable that is not set is a **hard error** (exit 2). Duva never silently sends an empty token.
- Switching between legacy and new implementations is done through env vars (`API_URL=https://legacy... duva run`, then `API_URL=https://new... duva run`) or named environments.

**Named environments**
- `--env NAME` (or `DUVA_ENV`) deep-merges `environments.NAME` over the top level before anything else: maps merge key by key, and any other value replaces.
- Only the chosen environment's `${VARS}` must be set. An unknown name is an error (exit 2) that lists the defined ones.
- Without `--env`, the `environments` block is ignored.

**Default headers and authentication**
- `http.headers` and `grpc.metadata` are added to every request. If a test sets the same key (case-insensitive), the test's value wins.
- With `auth.oauth2`, Duva fetches one client-credentials token (HTTP Basic client auth), shares it across both protocols and all files, and refreshes it 30s before `expires_in`. A test that sets its own `Authorization` header or `authorization` metadata is sent without the token, which is how you test unauthenticated or wrong-token behaviour.
- If the token request fails, the test fails with the provider's status and response.
- `token_url` must be `https` (plain `http` is accepted only for `localhost`/loopback), because the client secret is sent to it.
- `${ENV}` values used in headers, metadata or OAuth2 credentials are masked in output, as are OAuth2 access tokens. URLs and addresses stay readable.
- Request dumps always redact credential headers (`Authorization`, `Cookie`, `X-API-Key` and similar), even when the value is written literally in a contract.

## 5. Contract files

Each file holds a list of tests. **Files run in parallel, and the tests inside a file run serially in the order written.**

### 5.1 HTTP test

```yaml
# contracts/users.yaml
tags: [users]
strict: false                     # file-level override (optional)

tests:
  - name: get user by id
    tags: [smoke]
    http:
      method: GET
      path: /v1/users/42
      query:
        include: profile
      headers:
        Authorization: Bearer ${API_TOKEN}
    expect:
      status: 200
      headers:
        Content-Type: application/json   # header names are case-insensitive
      body:
        id: 42
        name: Ada Lovelace
        profile:
          country: UK
      ignore:
        - $.updated_at
        - $.meta.request_id

  - name: create user returns 201
    http:
      method: POST
      path: /v1/users
      headers:
        Authorization: Bearer ${API_TOKEN}
      body:
        name: Grace Hopper
    expect:
      status: 201
      schema: ./schemas/user.json        # JSON Schema, path relative to this file
      ignore:
        - $.id
        - $.created_at

  - name: missing user returns 404 with error shape
    http:
      method: GET
      path: /v1/users/999999
    expect:
      status: 404
      strict: true                       # test-level override
      body:
        error:
          code: NOT_FOUND
          message: user not found
```

Request bodies are written as YAML and sent as JSON. For other content types, use `raw_body: "..."` and set `Content-Type` yourself.

### 5.2 gRPC test

```yaml
# contracts/users_grpc.yaml
tags: [users, grpc]

tests:
  - name: GetUser returns user
    grpc:
      method: users.v1.UserService/GetUser   # fully-qualified service/method
      metadata:
        authorization: Bearer ${API_TOKEN}
      request:                               # protojson field names
        id: 42
    expect:
      code: OK                               # gRPC status code name
      metadata:                              # headers and trailers
        x-api-version: "1"
      body:
        id: 42
        name: Ada Lovelace
      ignore:
        - $.updatedAt

  - name: GetUser unknown id
    grpc:
      method: users.v1.UserService/GetUser
      request:
        id: 999999
    expect:
      code: NOT_FOUND
      message: user not found                # gRPC status message, exact match
```

- Messages are encoded and decoded at runtime from the descriptors in `duva.yaml` (`.proto` files, descriptor sets or server reflection). There is no code generation.
- `body` and `schema` are compared against the **protojson** form of the response, so the matching rules are the same as for HTTP.

**Streaming.** Every method kind works. The stream's messages become a plain JSON list, so all the usual assertions apply to the sequence:

| Method kind | `request` | `body` is |
|-------------|-----------|-----------|
| unary | one message | the response message (`null` on error) |
| server streaming | one message | the list of messages received, in order, including those sent before an error status |
| client streaming | a list of messages | the response message |
| bidirectional | a list of messages | the list of messages received |

```yaml
  - name: WatchUsers sends the snapshot, then ends
    grpc:
      method: users.v1.UserService/WatchUsers
      request: {since: "2026-01-01T00:00:00Z"}
    expect:
      code: OK
      body: [{id: "1"}, {id: "2"}]      # exact length and order
      ignore: ["$[*].updatedAt"]
  - name: ImportUsers counts what it got
    grpc:
      method: users.v1.UserService/ImportUsers
      request: [{name: Ada}, {name: Grace}]
    expect: {code: OK, body: {imported: 2}}
```

- Client and bidi calls send every request message, close the send side, then read until the server ends the stream. Interleaved "send one, expect one" conversations are not supported.
- A server stream that never ends fails at `grpc.timeout` with `DEADLINE_EXCEEDED`.
- `paginate` only works with unary methods.

### 5.3 Pagination (per-page assertions)

A `paginate` block tells Duva how to get from one page to the next. Duva then checks **every page** against `each_page`, and the final page against `last_page`.

```yaml
  - name: list users paginates correctly
    http:
      method: GET
      path: /v1/users
      query:
        page_size: 10
    paginate:
      next_from: $.next_cursor         # where to read the next token in the response
      next_to: query.cursor            # where to put it in the next request
                                       #   (query.<name> | header.<name> | body.<path>)
      max_pages: 50                    # safety limit; going over it fails the test
    expect:
      each_page:
        status: 200
        schema: ./schemas/user_page.json
        max_items: { path: $.items, count: 10 }   # page size is respected
      last_page:
        body:
          next_cursor: null                       # last page has no cursor
```

**Checking all pages together.** `all_items` collects the items from every page and checks them as one list:

```yaml
    expect:
      all_items:
        path: $.items          # the items array in each page
        count: 42              # exact total, or:
        count_from: $.total    # total must equal this field of the first page
        unique_by: $.id        # no item appears twice across pages
        sorted_by: $.id        # items are ordered across pages...
        order: asc             # ...asc (default) or desc
```

At least one of `count`, `count_from`, `unique_by` or `sorted_by` is required. Values used by `sorted_by` must be all numbers or all strings (RFC 3339 timestamps sort correctly as strings).

- Pagination stops when the `next_from` value is missing, `null` or `""`.
- For offset- or page-number pagination, set `next_from` to the field that holds the next offset or page number. The mechanism is the same.
- gRPC uses the same block, with `next_to: request.<field>`.

### 5.4 GraphQL test

A `graphql:` block is sent as `POST {http.base_url}{path}` with a JSON body
`{query, variables, operationName}`. It uses the HTTP config: timeout, default
headers and OAuth2.

```yaml
  - name: GetUser
    graphql:
      path: /graphql                 # default
      query: |
        query GetUser($id: ID!) { user(id: $id) { id name } }
      # query_file: ./queries/get_user.graphql   (instead of query, relative to this file)
      variables: {id: "42"}
      operation: GetUser             # sent as operationName
      headers: {X-Tenant: acme}
    expect:
      status: 200
      data: {user: {id: "42", name: Ada}}   # matches $.data
      errors: []                             # no errors (an absent errors key counts as [])

  - name: unknown user
    graphql: {query: "{ user(id: 7) { id } }"}
    expect:
      data: {user: null}
      errors: [{message: user not found, extensions: {code: NOT_FOUND}}]
      ignore: ["$.errors[*].locations"]
```

- `data` and `errors` are `body` assertions on `$.data` and `$.errors`, with the same subset/strict rules, matchers and ignore paths (written from the response root: `$.data.user.updatedAt`).
- GraphQL servers answer `200` even when a query fails, so assert `errors: []` on success paths.
- Cursor pagination works by putting the cursor into a variable: `paginate: {next_from: $.data.users.pageInfo.endCursor, next_to: body.variables.after}`.

### 5.5 WebSocket test

```yaml
  - name: subscription greets, then echoes
    websocket:
      path: /ws                      # ws:// or wss:// from http.base_url
      query: {room: lobby}
      headers: {Sec-WebSocket-Protocol: chat}
      send:                          # text frames: strings as-is, anything else as JSON
        - {type: subscribe, topic: users}
        - bye
      receive: 2                     # stop after 2 messages (default: until the server closes)
      wait: 2s                       # longest wait for them (default: http.timeout)
    expect:
      status: 101                    # handshake accepted
      body: [{type: hello}, {type: subscribed, topic: users}]
```

- `body` is the list of messages received, in order. JSON messages are parsed, and anything else is a string.
- Reading stops at `receive` messages, when the server closes, or after `wait`. Reaching `wait` is not an error, so "nothing else arrives within 2s" is asserted by listing exactly the expected messages.
- If the handshake is refused, `status`, `headers` and `body` are the HTTP response (for example `401` and its JSON error), so auth contracts can be tested.
- All messages are sent right after connecting, then Duva reads. Interleaved send/expect steps are not supported. The close code is not asserted.

## 6. Matching rules

### 6.1 Strictness (configurable per test)
Each level overrides the one above it: `duva.yaml defaults.strict` → file `strict` → test `expect.strict`.

| Mode | Objects | Arrays | Scalars |
|------|---------|--------|---------|
| `strict: false` (subset, default) | Expected keys must exist and match. **Extra keys are allowed.** | Same length, compared element by element and in order. | Equal value and JSON type: `1` ≠ `"1"`, but `1` = `1.0` (numbers compare by value). |
| `strict: true` (exact) | Keys must match exactly. Any extra or missing key fails. | Same as above. | Same as above. |

> Arrays always need the same length and order, because changing the order **is** a contract break during a migration. If order really doesn't matter, leave the array out of `body` and validate it through `schema`.

`null` in `body` means "the field must be present and null". To allow the field to be absent, ignore it instead.

### 6.2 Ignore paths
- `ignore` lists JSONPath expressions that are removed from **both** the expected and the actual body before they are compared.
- Supported syntax: `$.a.b`, `$.items[0].id`, `$.items[*].updated_at`. Nothing beyond that.
- An ignore path that matches nothing is **not** an error, because optional fields are common.

### 6.3 JSON Schema
- `schema: <path>` validates the full actual body against a JSON Schema (draft 2020-12).
- `schema` and `body` can be used together. Both must pass.

### 6.4 Status, headers, metadata
- HTTP: `status` is an exact integer. `headers` uses case-insensitive names and exact values, and is always a subset check (headers are never strict).
- gRPC: `code` is the status code name. `message` is an exact match. `metadata` is a subset check against headers and trailers combined.

### 6.5 Matchers
A string value of the form `"{{ ... }}"` in `body`, `headers` or `metadata` checks the value's type or shape instead of an exact value:

| Matcher | Passes when the value is |
|---------|--------------------------|
| `{{ any }}` | present (any value, including `null`) |
| `{{ string }}` / `{{ bool }}` / `{{ number }}` | of that JSON type |
| `{{ int }}` | a number with no fractional part |
| `{{ uuid }}` | a UUID string |
| `{{ datetime }}` | an RFC 3339 timestamp string |
| `{{ regex: ^[a-z]+$ }}` | a string matching the regex (unanchored, so add `^…$`) |

Matchers must be **quoted** in YAML (`id: "{{ uuid }}"`), otherwise `{{` starts a YAML map. Unknown matchers and invalid regexes are load-time errors (exit 2).

### 6.6 Latency budget
`max_latency: 300ms` fails the test when the full response, including the body, takes longer. With `paginate` it goes in `each_page` (or `last_page`) and applies per request.

### 6.7 Retries
`retries: N` on a test (or `defaults.retries` in `duva.yaml`) re-runs a failing test up to N more times, waiting 0.5s × attempt between tries. The whole test is retried, including every page of a pagination test. A test that passes after a retry is reported as **flaky**. Retries re-send requests, so think twice before retrying non-idempotent calls like `POST`.

## 7. Output

Human-readable terminal output with a field-level diff:

```
contracts/users.yaml
  ✓ get user by id                       42ms
  ✗ missing user returns 404 with error shape   18ms
      $.error.code      expected "NOT_FOUND"   got "USER_NOT_FOUND"
      $.error.details   unexpected key (strict)
contracts/users_grpc.yaml
  ✓ GetUser returns user                 9ms

3 tests, 2 passed, 1 failed  (0.31s)
```

- Colour is used only when stdout is a TTY. Set `NO_COLOR` to turn it off.
- Every failure shows the full request (method, URL or gRPC method, sent body) so the failure can be reproduced. Secrets from `${...}` are shown as `***`.
- A test that needed retries shows `(flaky: passed on attempt 2)` or `(3 attempts)`.

**JSON report** (`--report json:out.json`) is written in addition to the terminal output. With `json:-` it goes to stdout and the terminal output moves to stderr:

```json
{
  "summary": { "tests": 14, "passed": 13, "failed": 1, "duration_ms": 31 },
  "files": [
    {
      "path": "contracts/users.yaml",
      "tests": [
        { "name": "create user", "passed": false, "duration_ms": 2, "attempts": 1,
          "failures": ["$.role  expected \"member\"   got \"user\""],
          "request": "POST http://localhost:8082/v1/users\n{...}" }
      ]
    }
  ]
}
```

## 8. Architecture (Go)

See [ARCHITECTURE.md](ARCHITECTURE.md) for the full design.

```
cmd/duva/main.go         CLI: subcommand dispatch with stdlib flag (no framework)
internal/config          duva.yaml loading + ${VAR} expansion
internal/contract        Load → Test{Request} + Verifier: parsing, validation, every assertion
internal/match           CompileBody/CompileText/ParsePath: subset/strict compare, matchers, JSONPath
internal/transport       NewClient → Client/Call: HTTP + gRPC adapters (streams, descriptors, OAuth2) → one Response shape
internal/runner          New(client) → Runner: pre-checks, worker pool, retries, send/verify loop
internal/report          New → Reporter: masking, terminal + JSON sinks
```

**Dependencies (kept to a minimum)**
- `gopkg.in/yaml.v3`: YAML parsing.
- `google.golang.org/grpc` and `google.golang.org/protobuf` (`dynamicpb`, `protojson`): gRPC calls with dynamic messages.
- `github.com/bufbuild/protocompile`: compiles `.proto` files at runtime, so `protoc` is not needed.
- `github.com/santhosh-tekuri/jsonschema/v6`: JSON Schema validation.
- `github.com/coder/websocket`: WebSocket client.
- The standard library covers everything else, including HTTP, the CLI, concurrency and JSON. JSONPath is hand-rolled because the subset in §6.2 is about 50 lines of code.

**Key internal shape**: every protocol executor turns a request into a normalised result: `{status, headers, body(any JSON)}`. Matching, pagination and reporting only ever see that shape. A new protocol adds an executor and nothing else.

## 9. CI usage

```yaml
# GitHub Actions example
- run: curl -sSL https://.../duva_linux_amd64 -o duva && chmod +x duva
- run: ./duva run --tags smoke
  env:
    API_URL: ${{ secrets.STAGING_URL }}
    API_TOKEN: ${{ secrets.STAGING_TOKEN }}
```

**Migration workflow**
1. Write contracts against the **legacy** service until it passes 100%. That pins down the current contract.
2. Point the same suite at the **new** service (`API_URL=...`).
3. Every failure is a contract break. Fix the new service, never the contract, unless the break is intentional and agreed with consumers.
4. Keep the suite in CI permanently as a regression guard.

## 10. Roadmap

### v1 (MVP): done
- [x] `duva init`, `duva run`
- [x] HTTP requests: method, path, query, headers, JSON or raw body
- [x] gRPC unary calls through `.proto` files
- [x] Assertions: status or gRPC code and message, headers or metadata, body (subset or strict), JSON Schema, ignore paths
- [x] Per-page pagination assertions
- [x] `${ENV}` substitution, with missing variables as hard errors
- [x] Tags and file globs, files in parallel, tests serial within a file
- [x] Terminal reporter with field-level diff; exit codes 0, 1 and 2

### v2: assertions and CI: done
- [x] **Latency budget**: `expect.max_latency: 300ms` to catch performance regressions in the new implementation
- [x] JSON report (`--report json:out.json`)
- [x] Retries (`retries: 2`) for flaky environments
- [x] Type and pattern matchers in `body` (`{{ uuid }}`, `{{ datetime }}`, `{{ regex: ... }}`)
- [x] Pagination mode that follows every page and checks total count, no duplicates and stable order

### v3: gRPC depth and configuration: done
- [x] gRPC streaming (server, client and bidirectional), asserting message sequences
- [x] gRPC server reflection (no `.proto` files needed)
- [x] Descriptor set (`.pb`) input
- [x] Named environments (`--env staging`) and static default headers per environment
- [x] OAuth2 client-credentials token fetching

### v4: more protocols (each is a new executor behind the normalised result shape)
- [x] **GraphQL**: `graphql:` block with query, variables and operation name, plus helpers for the `errors` array
- [x] **WebSockets**: connect, send messages, assert the received sequence and timeouts
- [ ] **Message queues** (Kafka, RabbitMQ, SQS): publish an input message, then assert the output event on a topic or queue

### Later / ideas
- [ ] Capture and reuse values between tests (create → get → delete)
- [ ] Recording proxy: capture real legacy traffic into draft contract files
- [ ] Live diff mode: send the same request to the old and new services and diff the responses
- [ ] OpenAPI and `.proto` import to generate contract skeletons
- [ ] Setup and teardown hooks per file

## 11. Open questions
- Distribution: GitHub Releases only, or also Homebrew and a Docker image?
- License: open source (MIT or Apache-2.0) or internal only?
- Should failures be grouped by "contract area" (tags) in the summary, for migration progress tracking ("users: 100%, billing: 72%")?
