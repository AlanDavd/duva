"""serv2: the users service migrated from Go (serv1) to Python.

The HTTP side is standard library only. It must keep serv1's HTTP contract byte
for byte where clients can see it: status codes, JSON shapes, error bodies,
headers, pagination. The gRPC side (grpc_server.py) needs grpcio and starts only
if it is installed. Run duva against both to prove it.
"""

import json
import os
import re
import threading
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import parse_qs, urlsplit

lock = threading.Lock()
users = [
    {"id": 1, "name": "Ada Lovelace", "email": "ada@example.com", "role": "admin", "active": True, "created_at": "2024-01-10T09:00:00Z"},
    {"id": 2, "name": "Grace Hopper", "email": "grace@example.com", "role": "member", "active": True, "created_at": "2024-02-14T10:30:00Z"},
    {"id": 3, "name": "Alan Turing", "email": "alan@example.com", "role": "member", "active": False, "created_at": "2024-03-01T12:00:00Z"},
    {"id": 4, "name": "Katherine Johnson", "email": "katherine@example.com", "role": "member", "active": True, "created_at": "2024-04-22T08:15:00Z"},
    {"id": 5, "name": "Linus Torvalds", "email": "linus@example.com", "role": "viewer", "active": True, "created_at": "2024-05-30T16:45:00Z"},
]
next_id = 6

# Go's strconv.Atoi accepts an optional sign and digits only; Python's int()
# also accepts spaces and underscores, so check the format first.
INT_RE = re.compile(r"^[+-]?\d+$")


def atoi(s):
    return int(s) if INT_RE.match(s) else None


class Response:
    def __init__(self, status, body, content_type="application/json", headers=None):
        self.status, self.body, self.content_type, self.headers = status, body, content_type, headers or {}


def json_response(status, value):
    return Response(status, json.dumps(value) + "\n")


def error(status, code, message):
    return json_response(status, {"error": {"code": code, "message": message}})


def health(_req, _params):
    return json_response(200, {"status": "ok"})


def list_users(req, _params):
    page_size, offset = 10, 0
    s = req.query.get("page_size", "")
    if s:
        n = atoi(s)
        if n is None or not 1 <= n <= 50:
            return error(400, "INVALID_ARGUMENT", "page_size must be between 1 and 50")
        page_size = n
    s = req.query.get("cursor", "")
    if s:
        n = atoi(s)
        if n is None or n < 0:
            return error(400, "INVALID_ARGUMENT", "invalid cursor")
        offset = n

    with lock:
        end = min(offset + page_size, len(users))
        items = users[offset:end] if offset < len(users) else []
        next_cursor = str(end) if end < len(users) else None
        return json_response(200, {"items": items, "next_cursor": next_cursor, "total": len(users)})


def get_user(_req, params):
    user_id = atoi(params["id"])
    if user_id is None:
        return error(400, "INVALID_ARGUMENT", "id must be an integer")
    with lock:
        for u in users:
            if u["id"] == user_id:
                return json_response(200, u)
    return error(404, "NOT_FOUND", "user not found")


def create_user(req, _params):
    global next_id
    try:
        body = json.loads(req.body or b"")
    except ValueError:
        return error(400, "INVALID_ARGUMENT", "body must be a JSON object")
    if body is None:  # Go decodes JSON null into an empty struct
        body = {}
    fields = ("name", "email", "role")
    if not isinstance(body, dict) or any(not isinstance(body.get(f, ""), str) for f in fields):
        return error(400, "INVALID_ARGUMENT", "body must be a JSON object")
    if not body.get("name") or not body.get("email"):
        return error(400, "INVALID_ARGUMENT", "name and email are required")

    with lock:
        u = {
            "id": next_id,
            "name": body["name"],
            "email": body["email"],
            "role": body.get("role") or "member",
            "active": True,
            "created_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        }
        next_id += 1
        users.append(u)
    return json_response(201, u)


# (method, path regex, handler). Same routes as serv1's ServeMux.
ROUTES = [
    ("GET", re.compile(r"^/health$"), health),
    ("GET", re.compile(r"^/v1/users$"), list_users),
    ("GET", re.compile(r"^/v1/users/(?P<id>[^/]+)$"), get_user),
    ("POST", re.compile(r"^/v1/users$"), create_user),
]


def route(req):
    allowed = []
    for method, pattern, handler in ROUTES:
        m = pattern.match(req.path)
        if not m:
            continue
        # Go's mux serves HEAD with GET handlers.
        if method == req.method or (method == "GET" and req.method == "HEAD"):
            return handler(req, m.groupdict())
        allowed += ["GET", "HEAD"] if method == "GET" else [method]
    # Go's mux replies to unmatched requests with plain text.
    text = "text/plain; charset=utf-8"
    nosniff = {"X-Content-Type-Options": "nosniff"}
    if allowed:
        return Response(405, "Method Not Allowed\n", text, {"Allow": ", ".join(sorted(set(allowed))), **nosniff})
    return Response(404, "404 page not found\n", text, nosniff)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def handle_any(self):
        url = urlsplit(self.path)
        query = {k: v[0] for k, v in parse_qs(url.query, keep_blank_values=True).items()}
        length = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(length) if length else b""

        resp = route(_Request(self.command, url.path, query, body))
        data = resp.body.encode()
        self.send_response(resp.status)
        self.send_header("Content-Type", resp.content_type)
        if resp.content_type == "application/json":
            self.send_header("X-API-Version", "1")
        for k, v in resp.headers.items():
            self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(data)

    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = do_HEAD = do_OPTIONS = handle_any

    def log_message(self, fmt, *args):
        print("serv2:", fmt % args)


class _Request:
    def __init__(self, method, path, query, body):
        self.method, self.path, self.query, self.body = method, path, query, body


if __name__ == "__main__":
    # Loopback only by default: this is a demo, not something to expose.
    # HOST=0.0.0.0 to listen on every interface (e.g. inside a container).
    host = os.environ.get("HOST", "127.0.0.1")
    try:
        import grpc_server
    except ImportError as e:  # grpcio not installed: HTTP only
        print(f"serv2: gRPC disabled ({e}); pip install -r requirements.txt to enable it")
    else:
        # Keep the reference: a gRPC server that is garbage-collected stops serving.
        grpc_srv = grpc_server.serve(host, int(os.environ.get("GRPC_PORT", "9092")), users, lock, atoi)
    port = int(os.environ.get("PORT", "8082"))
    print(f"serv2 (Python) HTTP listening on :{port}")
    ThreadingHTTPServer((host, port), Handler).serve_forever()
