# Example: Go → Python migration

A small users service written twice:

| Server | Language | Port | Role |
|--------|----------|------|------|
| [`Go Server/`](main.go) | Go (stdlib) | 8081 | the legacy service; its behaviour is the contract |
| [`Python Server/`](server.py) | Python 3.9+ (stdlib) | 8082 | the migration, which must not break that contract |

Endpoints: `GET /health`, `GET /v1/users?page_size=&cursor=`, `GET /v1/users/{id}`,
`POST /v1/users`. The data is hardcoded and kept in memory.

The contract is in [`contracts/users.yaml`](contracts/users.yaml). It has 14 tests covering exact bodies,
headers, JSON Schema, error shapes, pagination, input validation, and even the Go router's
plain-text 404 and 405 responses, which a migration easily gets wrong.

## Run it

From the repo root:

```sh
go build -o duva ./cmd/duva

PORT=8081 go run main.go &          # legacy (Go)
PORT=8082 python3 server.py & # migrated (Python)

cd example
API_URL=http://localhost:8081 ../duva run   # pin the contract on the legacy service
API_URL=http://localhost:8082 ../duva run   # prove the migration keeps it
```

Both runs should report `14 passed`.

## See it catch a break

Edit `serv2/server.py`, for example change the default role `"member"` to `"user"` in
`create_user`, restart it, and run again:

```
  ✗ create user
      $.role  expected "member"   got "user"
      schema  ... at '/role': value must be one of 'admin', 'member', 'viewer'
```

The exit code is `1`, so CI would block the migration.

> The servers keep state in memory, so `create user` adds a user on every run. The
> contracts never assert the total user count, which keeps re-runs green; restart a
> server to reset its data.
