# Duva

**Contract tests for HTTP and gRPC services, run from the CLI.**

Rewriting or upgrading a service (Python → Go, monolith → microservices, framework
upgrade) must not change what clients see. Duva checks that from the outside: you write the
requests and expected responses as YAML files, then run the same suite against the old
implementation and the new one. Any failure means the contract changed.

- Single binary, no UI, no daemon. It exits `0` or `1`, so it drops into any CI.
- HTTP and gRPC (unary). gRPC uses your `.proto` files directly, with no code generation.
- Assert status codes, headers, gRPC metadata, response bodies (subset or strict), JSON Schema,
  type/pattern matchers, latency budgets and pagination, including checks across all pages.
- Retries for flaky environments and a JSON report for CI tooling.
- Secrets come from environment variables and are masked in the output.

## Install

Requires Go 1.26+.

```sh
git clone <this repo> && cd duva
go build -o duva ./cmd/duva
mv duva /usr/local/bin/   # or anywhere on your PATH
```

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

  --config path        config file (default duva.yaml)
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

grpc:
  address: ${GRPC_ADDR}          # host:port
  tls: false
  timeout: 10s
  proto_paths: [./proto]         # import roots, relative to duva.yaml
  proto_files: [users/v1/users.proto]

defaults:
  strict: false                  # subset matching unless a file or test says otherwise
  retries: 0                     # extra attempts for failing tests (a test can override with retries: N)
```

You only need the sections your tests use. `${VAR}` is replaced from the environment in
`duva.yaml` and in contract files, and **an unset variable is an error**. Inside
`{ ... }` inline maps, quote values that use it (`{ token: "${TOKEN}" }`), because YAML
reads the `{` and `}` as syntax.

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

### gRPC (unary)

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
| `status` | HTTP | exact status code |
| `headers` | HTTP | listed headers must match (names are case-insensitive) |
| `code` | gRPC | status code name: `OK`, `NOT_FOUND`, `INVALID_ARGUMENT`, … |
| `message` | gRPC | exact status message |
| `metadata` | gRPC | listed header/trailer metadata must match |
| `body` | both | expected response body (see matching rules) |
| `strict` | both | `true` = extra keys in the response fail |
| `ignore` | both | JSONPaths removed before comparing: `$.a.b`, `$.items[0]`, `$.items[*].ts` |
| `schema` | both | JSON Schema (draft 2020-12) the whole body must satisfy |
| `max_items` | both | `{path, count}`: the array at `path` has at most `count` items |
| `max_latency` | both | fail if the response takes longer, e.g. `300ms` |
| `all_items` | both | with `paginate`: `count`, `count_from`, `unique_by`, `sorted_by` across all pages |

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
- run: ./duva run --tags smoke --report json:duva-report.json
  env:
    API_URL: ${{ secrets.STAGING_URL }}
    API_TOKEN: ${{ secrets.STAGING_TOKEN }}
```

## Example

[`example/`](example/) has a users service written in Go plus its migration to Python,
with a contract suite that passes against both. Break the Python version and watch Duva
catch it.

## Docs

- [DUVA.md](DUVA.md): product spec and roadmap
- [ARCHITECTURE.md](ARCHITECTURE.md): how it's built and why

## Development

```sh
go test -race ./...
```
