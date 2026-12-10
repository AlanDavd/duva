# Example: Go → Python migration

A small users service written twice, with an HTTP API and a gRPC API:

| Server | Language | HTTP | gRPC | Role |
|--------|----------|------|------|------|
| [Go](main.go) ([gRPC](grpc.go)) | Go | 8081 | 9091 | the legacy service; its behaviour is the contract |
| [Python](server.py) ([gRPC](grpc_server.py)) | Python 3.9+ | 8082 | 9092 | the migration, which must not break that contract |

- **HTTP:** `GET /health`, `GET /v1/users?page_size=&cursor=`, `GET /v1/users/{id}`, `POST /v1/users`.
- **gRPC:** `users.v1.UserService` from [`proto/users/v1/users.proto`](proto/users/v1/users.proto):
  `GetUser`, `ListUsers` (paginated) and `StreamUsers` (server streaming).
- Both APIs share one hardcoded, in-memory user list.

Two contract files:

- [`contracts/users.yaml`](contracts/users.yaml) (tag `http`, 14 tests): exact bodies, headers,
  JSON Schema, error shapes, pagination, input validation, and even the Go router's
  plain-text 404 and 405 responses, which a migration easily gets wrong.
- [`contracts/users_grpc.yaml`](contracts/users_grpc.yaml) (tag `grpc`, 11 tests): exact
  messages, metadata, status codes and messages, `pageToken` pagination with cross-page checks,
  and server streams asserted as an ordered list of messages.

## Run it

From the repo root:

```sh
go build -o duva ./cmd/duva           # rebuild after every change to duva itself
cd example

go run . &                             # legacy (Go): HTTP :8081, gRPC :9091
pip install -r requirements.txt        # grpcio, for the Python gRPC server (a venv is a good idea)
python3 server.py &                    # migrated (Python): HTTP :8082, gRPC :9092

../duva run --env go                   # pin the contract on the legacy service
../duva run --env python               # prove the migration keeps it
```

Both servers listen on `127.0.0.1` only; set `HOST=0.0.0.0` to expose them (for example in a
container). Both runs should report `25 passed`. Without `grpcio`, the Python server serves HTTP only;
run `../duva run --env python --tags http` to check just that part.

`--env` picks the addresses from the `environments` block in [`duva.yaml`](duva.yaml). Without
it, set them yourself: `API_URL=http://localhost:8081 GRPC_ADDR=localhost:9091 ../duva run`.

### How the gRPC part is wired

- `duva.yaml` points `grpc.proto_files` at the same `.proto` file the servers use. Duva compiles it
  at startup, so there's no code generation on the duva side.
- The Go server also exposes server reflection. To try it, replace `proto_paths` / `proto_files`
  with `reflection: true` and run `../duva run --env go --tags grpc`.
- In proto JSON, field names are lowerCamelCase (`createdAt`, `nextPageToken`) and fields at their
  default value (`false`, `0`, `""`) are always present. That's why `active: false` and
  `nextPageToken: ""` can be asserted.
- A server stream's `body` is the list of messages received, so `[{...}, {...}]` asserts the
  count, the order and the content in one go.

## See it catch a break

Edit `server.py`, for example change the default role `"member"` to `"user"` in
`create_user`, restart it, and run again:

```
  ✗ create user
      $.role  expected "member"   got "user"
      schema  ... at '/role': value must be one of 'admin', 'member', 'viewer'
```

Or break the gRPC side in `grpc_server.py`. Make `next_page_token` off by one (`str(end + 1)`)
and the pagination contract notices both the wrong token and the skipped user:

```
  ✗ first page
      $.nextPageToken  expected "2"   got "3"
  ✗ paginate through all users
      all items: count  expected 5 ($.total)   got 4
```

The exit code is `1`, so CI would block the migration.

> The servers keep state in memory, so `create user` adds a user on every run. The
> contracts never assert a fixed total user count, which keeps re-runs green; restart a
> server to reset its data.
