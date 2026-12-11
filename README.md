<h1 align="center">Duva</h1>

<p align="center"><strong>Contract tests for service migrations: HTTP, gRPC, GraphQL and WebSockets, from one YAML suite.</strong></p>

<p align="center">
  <a href="https://github.com/AlanDavd/duva/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/AlanDavd/duva/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/AlanDavd/duva/releases/latest"><img alt="Release" src="https://img.shields.io/github/v/release/AlanDavd/duva?sort=semver"></a>
  <a href="https://pkg.go.dev/github.com/AlanDavd/duva"><img alt="Go Reference" src="https://pkg.go.dev/badge/github.com/AlanDavd/duva.svg"></a>
  <a href="https://goreportcard.com/report/github.com/AlanDavd/duva"><img alt="Go Report Card" src="https://goreportcard.com/badge/github.com/AlanDavd/duva"></a>
  <img alt="Go version" src="https://img.shields.io/github/go-mod/go-version/AlanDavd/duva">
  <a href="https://github.com/AlanDavd/duva/pkgs/container/duva"><img alt="Docker image" src="https://img.shields.io/badge/ghcr.io-duva-2496ED?logo=docker&logoColor=white"></a>
  <a href="LICENSE"><img alt="License: MIT" src="https://img.shields.io/github/license/AlanDavd/duva"></a>
</p>

<p align="center">
  <a href="#install">Install</a> ·
  <a href="#quick-start">Quick start</a> ·
  <a href="#writing-contracts">Writing contracts</a> ·
  <a href="#testing-a-migration">Migrations</a> ·
  <a href="example/">Example</a> ·
  <a href="ARCHITECTURE.md">Architecture</a>
</p>

---

Rewriting or upgrading a service (Python → Go, monolith → microservices, framework
upgrade) must not change what clients see. Duva checks that from the outside: you write the
requests and expected responses as YAML files, then run the same suite against the old
implementation and the new one. Any failure means the contract changed.

## Features

- **Single binary**, no UI, no daemon. Exit codes `0` / `1` / `2`, so it drops into any CI.
- **Four protocols:** HTTP, GraphQL, WebSockets and gRPC (unary, server, client and bidi streams).
  gRPC uses your `.proto` files, descriptor sets or server reflection, with no code generation.
- **Rich assertions:** status codes, headers, gRPC metadata, bodies (subset or strict), JSON Schema,
  type/pattern matchers, latency budgets and pagination, including checks across all pages.
- **CI-friendly:** retries for flaky environments, tags to pick suites, and a JSON report.
- **Safe with secrets:** values come from environment variables and are masked in all output.
  Named environments, default headers and OAuth2 client credentials are built in.

## Install

**Prebuilt binary** (Linux, macOS, Windows; amd64 and arm64) from the
[latest release](https://github.com/AlanDavd/duva/releases/latest):

```sh
# OS: darwin or linux (windows: .zip); arch: amd64 or arm64
curl -sSL https://github.com/AlanDavd/duva/releases/latest/download/duva_darwin_arm64.tar.gz | tar xz duva
sudo mv duva /usr/local/bin/
```

**Go** (1.26+):

```sh
go install github.com/AlanDavd/duva/cmd/duva@latest
```

**Docker:**

```sh
docker run --rm -v "$PWD:/work" -e API_URL=http://host.docker.internal:8080 ghcr.io/alandavd/duva run
```

**From source:**

```sh
git clone https://github.com/AlanDavd/duva && cd duva
go build -o duva ./cmd/duva
```

Check it with `duva version`.

## Quick start

```sh
duva init                                   # creates duva.yaml and contracts/example.yaml
API_URL=http://localhost:8080 duva run
```

```
contracts/example.yaml
  ✓ health check  6ms

1 tests, 1 passed, 0 failed  (10ms)
```

## Usage

```
duva init                      scaffold duva.yaml and contracts/example.yaml
duva run [flags] [paths...]    run contracts (default: ./contracts)
duva version                   print the version

  --config path        config file (default duva.yaml)
  --env name           apply environments.<name> from the config (default $DUVA_ENV)
  --tags a,b           only run tests tagged with any of these
  --concurrency N      number of files run in parallel (default: number of CPUs)
  --report json:PATH   also write a JSON report (json:- = stdout; terminal output moves to stderr)
```

`paths` can be files, directories (searched recursively for `.yaml`/`.yml`) or globs.
Duva doesn't expand `**` itself; let your shell do it, or pass a directory.

| Exit code | Meaning |
|-----------|---------|
| `0` | all tests passed |
| `1` | one or more tests failed |
| `2` | config or contract error (nothing was sent) |

## Configuration: `duva.yaml`

```yaml
http:
  base_url: ${API_URL}
  timeout: 10s
  headers: { X-Client: duva }    # sent on every request; a test's own headers win

grpc:
  address: ${GRPC_ADDR}          # host:port
  tls: false
  timeout: 10s
  metadata: { x-client: duva }   # sent on every call; a test's own metadata wins
  proto_paths: [./proto]         # import roots, relative to duva.yaml
  proto_files: [users/v1/users.proto]
  # descriptor_sets: [./gen/users.pb]   # instead of / as well as proto_files
  # reflection: true                    # or ask the server; no .proto files at all

auth:
  oauth2:                        # optional: client-credentials token on every request
    token_url: ${TOKEN_URL}
    client_id: ${CLIENT_ID}
    client_secret: ${CLIENT_SECRET}
    scopes: [users.read]

defaults:
  strict: false                  # subset matching unless a file or test says otherwise
  retries: 0                     # extra attempts for failing tests (a test can override with retries: N)

environments:                    # duva run --env staging
  staging:
    http: { base_url: https://staging.example.com, headers: { X-Tenant: staging } }
```

You only need the sections your tests use. `${VAR}` is replaced from the environment in
`duva.yaml` and in contract files, and **an unset variable is an error**. Inside
`{ ... }` inline maps, quote values that use it (`{ token: "${TOKEN}" }`), because YAML
reads the `{` and `}` as syntax.

**Environments.** `--env NAME` (or `DUVA_ENV=NAME`) deep-merges `environments.NAME` over the
rest of the file: maps merge key by key, and any other value replaces. Only the chosen
environment's `${VARS}` need to be set. This is a handy way to name the legacy and the
migrated service: `duva run --env legacy`, then `duva run --env next`.

**gRPC descriptors.** Use `.proto` files (compiled at startup, no `protoc` needed), descriptor
sets (`protoc --include_imports --descriptor_set_out=users.pb` or `buf build -o users.pb`), or
`reflection: true` to load them from the server's `grpc.reflection.v1` service.

**OAuth2.** With `auth.oauth2`, Duva fetches one client-credentials token, sends it as
`Authorization: Bearer …` on every HTTP request and gRPC call, and refreshes it before it
expires. A test that sets its own `Authorization` header (or `authorization` metadata) is sent
without the token, so you can still assert the 401 / `UNAUTHENTICATED` contract.
`${VARS}` used in headers, metadata or OAuth2 credentials are masked (`***`) in output, and
`token_url` must be `https` (plain `http` only for localhost).

**What's masked.** Every `${VAR}` from a contract file, the credential `${VARS}` from `duva.yaml`
and OAuth2 tokens are masked wherever they appear: raw, URL-encoded, JSON-escaped, or cut off
in a truncated diff. Request dumps also redact credential headers (`Authorization`, `Cookie`,
`X-API-Key`, …) even if you wrote the value literally. Values under 4 characters aren't
masked.

## Writing contracts

A contract file is a list of tests. Files run in parallel; the tests inside a file run in
the order they're written.

### HTTP

```yaml
tags: [users]

tests:
  - name: get user by id
    tags: [smoke]
    http:
      method: GET
      path: /v1/users/42
      query: { include: profile }
      headers:
        Authorization: Bearer ${API_TOKEN}
    expect:
      status: 200
      headers:
        Content-Type: application/json
      body:
        id: 42
        name: Ada Lovelace
      ignore:
        - $.updated_at

  - name: create user
    http:
      method: POST
      path: /v1/users
      body: { name: Grace Hopper }   # sent as JSON; use raw_body for anything else
    expect:
      status: 201
      schema: ./schemas/user.json    # JSON Schema, relative to this file

  - name: missing user keeps its error shape
    http: { method: GET, path: /v1/users/999999 }
    expect:
      status: 404
      strict: true
      body:
        error: { code: NOT_FOUND, message: user not found }
```

### gRPC

```yaml
tests:
  - name: GetUser
    grpc:
      method: users.v1.UserService/GetUser
      metadata:
        authorization: Bearer ${API_TOKEN}
      request: { id: 42 }
    expect:
      code: OK
      metadata: { x-api-version: "1" }
      body:
        id: "42"            # int64 fields are strings in proto JSON
        name: Ada Lovelace

  - name: GetUser unknown id
    grpc:
      method: users.v1.UserService/GetUser
      request: { id: 999999 }
    expect:
      code: NOT_FOUND
      message: user not found
```

gRPC responses are compared in proto JSON form: field names are lowerCamelCase
(`nextPageToken`), 64-bit integers are strings, and fields with default values are always present.

**Streaming.** For server-streaming and bidi methods, `body` is the **list** of messages
received, in order (including any that arrived before an error status). For client-streaming
and bidi methods, `request` is a list of messages. Everything else is the normal body
matching, so you assert the sequence like any JSON array:

```yaml
  - name: WatchUsers replays the snapshot
    grpc: { method: users.v1.UserService/WatchUsers, request: { since: "2026-01-01T00:00:00Z" } }
    expect:
      code: OK
      body: [{ id: "1" }, { id: "2" }]   # exact length and order
      ignore: ["$[*].updatedAt"]

  - name: ImportUsers
    grpc: { method: users.v1.UserService/ImportUsers, request: [{ name: Ada }, { name: Grace }] }
    expect: { code: OK, body: { imported: 2 } }
```

Duva sends every request message, closes its side, then reads until the server ends the stream.
Interleaved send/expect conversations aren't supported, and a stream that never ends fails at
`grpc.timeout`.

### GraphQL

```yaml
tests:
  - name: GetUser
    graphql:
      query: "query GetUser($id: ID!) { user(id: $id) { id name } }"   # or query_file: ./q.graphql
      variables: { id: "42" }
      operation: GetUser
    expect:
      status: 200
      data: { user: { id: "42", name: Ada } }   # matches $.data
      errors: []                                 # no errors (absent counts as [])

  - name: unknown user
    graphql: { query: "{ user(id: 7) { id } }" }
    expect:
      data: { user: null }
      errors: [{ message: user not found, extensions: { code: NOT_FOUND } }]
```

It's sent as `POST /graphql` (change it with `path:`) with `{query, variables, operationName}`,
using the HTTP config. GraphQL answers `200` even on failure, so assert `errors: []` on success
paths. For cursor pagination, put the cursor into a variable:
`next_to: body.variables.after`.

### WebSockets

```yaml
tests:
  - name: chat greets, then echoes
    websocket:
      path: /ws                       # ws:// or wss:// from http.base_url
      send: [{ type: ping }, bye]     # strings sent as-is, anything else as JSON
      receive: 2                      # stop after 2 messages (default: until the server closes)
      wait: 2s                        # longest wait (default: http.timeout)
    expect:
      status: 101
      body: [{ type: hello }, { type: pong }]
```

`body` is the ordered list of messages received. Reading stops at `receive` messages, when
the server closes, or after `wait`. A refused handshake is asserted as plain HTTP (`status: 401`
plus its body). Messages are all sent first, then read; interleaved steps aren't supported.

### Pagination

Duva follows the next-page token and checks every page:

```yaml
  - name: list users
    http:
      method: GET
      path: /v1/users
      query: { page_size: "10" }
    paginate:
      next_from: $.next_cursor     # where the token is in the response
      next_to: query.cursor        # query.X | header.X | body.a.b   (gRPC: request.a.b)
      max_pages: 50                # optional safety limit (default 100)
    expect:
      each_page:
        status: 200
        max_items: { path: $.items, count: 10 }
      last_page:
        body: { next_cursor: null }
      all_items:                   # all pages combined
        path: $.items
        count_from: $.total        # or count: 42
        unique_by: $.id            # no duplicates across pages
        sorted_by: $.id            # ordered across pages (order: asc | desc)
```

Pagination stops when the token is missing, `null` or `""`.

### Matchers

When a value changes on every call, assert its shape instead. Matchers are strings, so
**quote them**:

```yaml
    expect:
      headers:
        Content-Type: "{{ regex: ^application/json }}"
      body:
        id: "{{ uuid }}"
        created_at: "{{ datetime }}"
        count: "{{ int }}"
```

| Matcher | Passes when the value is |
|---------|--------------------------|
| `{{ any }}` | present, any value |
| `{{ string }}`, `{{ bool }}`, `{{ number }}` | of that type |
| `{{ int }}` | a whole number |
| `{{ uuid }}` | a UUID |
| `{{ datetime }}` | an RFC 3339 timestamp |
| `{{ regex: ... }}` | a string matching the regex (add `^…$` to anchor it) |

### Latency budgets and retries

```yaml
  - name: search stays fast
    retries: 2                     # re-run up to 2 more times if it fails
    http: { method: GET, path: /v1/search, query: { q: ada } }
    expect:
      status: 200
      max_latency: 300ms           # full response, body included
```

A test that passes only after a retry is reported as `(flaky: passed on attempt 2)`.
Retries re-send the request, so be careful with non-idempotent calls like `POST`.

### Assertion reference

| Key | Protocol | Meaning |
|-----|----------|---------|
| `status` | HTTP, GraphQL, WebSocket | exact status code (`101` = WebSocket handshake accepted) |
| `headers` | HTTP, GraphQL, WebSocket | listed headers must match (names are case-insensitive) |
| `code` | gRPC | status code name: `OK`, `NOT_FOUND`, `INVALID_ARGUMENT`, … |
| `message` | gRPC | exact status message |
| `metadata` | gRPC | listed header/trailer metadata must match |
| `body` | all | expected response body (see matching rules); the message list for streams and WebSockets |
| `data` | GraphQL | expected `$.data`, same rules as `body` |
| `errors` | GraphQL | expected `$.errors`; `[]` asserts none (an absent `errors` counts as `[]`) |
| `strict` | all | `true` = extra keys in the response fail |
| `ignore` | all | JSONPaths removed before comparing: `$.a.b`, `$.items[0]`, `$.items[*].ts` |
| `schema` | all | JSON Schema (draft 2020-12) the whole body must satisfy |
| `max_items` | all | `{path, count}`: the array at `path` has at most `count` items |
| `max_latency` | all | fail if the response takes longer, e.g. `300ms` |
| `all_items` | HTTP, gRPC, GraphQL | with `paginate`: `count`, `count_from`, `unique_by`, `sorted_by` across all pages |

### Matching rules

- **Subset by default:** keys you list must match, and extra keys in the response are allowed.
  With `strict: true`, extra keys fail. Precedence: `duva.yaml` → file → test → `each_page`/`last_page`.
- **Types matter:** `1` ≠ `"1"`, but `1` = `1.0`. Big integers are compared exactly.
- **Arrays** must have the same length and order. Use `schema` if order doesn't matter.
- **`null`** means "present and null". To allow a field to be missing, `ignore` it.
- **Redirects are not followed**, so you can assert `status: 302`.

## Testing a migration

```sh
# 1. Pin down the current behaviour: get the suite green against the legacy service.
API_URL=https://legacy.internal duva run

# 2. Run the same suite against the new implementation.
API_URL=https://new.internal duva run
```

Every failure is a contract break. Fix the new service, not the contract, unless the
change is intentional and your consumers have agreed to it.

### CI (GitHub Actions)

```yaml
- run: go install github.com/AlanDavd/duva/cmd/duva@latest
- run: duva run --tags smoke --report json:duva-report.json
  env:
    API_URL: ${{ secrets.STAGING_URL }}
    API_TOKEN: ${{ secrets.STAGING_TOKEN }}
```

## Example

[`example/`](example/) has a users service (HTTP and gRPC, including a server stream)
written in Go plus its migration to Python, with a contract suite that passes against both. Break the Python version and watch Duva
catch it.

## Docs

- [DUVA.md](DUVA.md): product spec and roadmap
- [ARCHITECTURE.md](ARCHITECTURE.md): how it's built and why

## Development

```sh
go test -race ./...
go build -o duva ./cmd/duva
```

### Releasing

Push a semver tag and the [release workflow](.github/workflows/release.yml) does the rest:

```sh
git tag v0.4.0 && git push origin v0.4.0
```

It runs the tests, publishes binaries and checksums to GitHub Releases with
[GoReleaser](.goreleaser.yaml), and pushes a multi-arch image to `ghcr.io/alandavd/duva`.

## License

[MIT](LICENSE)
