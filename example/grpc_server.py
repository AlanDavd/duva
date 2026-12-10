"""serv2's gRPC side: users.v1.UserService, migrated from serv1's grpc.go.

Needs grpcio and grpcio-tools (pip install -r requirements.txt). The .proto is
compiled at import time with grpc.protos_and_services, so there is no
generated code to keep in sync. It shares the user list with the HTTP server.
"""

import os
import sys
from concurrent import futures

import grpc

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "proto"))
protos, services = grpc.protos_and_services("users/v1/users.proto")

ROLES = ("admin", "member", "viewer")
VERSION = (("x-api-version", "1"),)


class UserService(services.UserServiceServicer):
    def __init__(self, users, lock, atoi):
        self.users, self.lock, self.atoi = users, lock, atoi

    def GetUser(self, request, context):
        context.send_initial_metadata(VERSION)
        if request.id <= 0:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "id must be positive")
        with self.lock:
            for u in self.users:
                if u["id"] == request.id:
                    return protos.User(**u)
        context.abort(grpc.StatusCode.NOT_FOUND, "user not found")

    def ListUsers(self, request, context):
        context.send_initial_metadata(VERSION)
        page_size = request.page_size or 10
        if not 1 <= page_size <= 50:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "page_size must be between 1 and 50")
        offset = 0
        if request.page_token:
            offset = self.atoi(request.page_token)
            if offset is None or offset < 0:
                context.abort(grpc.StatusCode.INVALID_ARGUMENT, "invalid page_token")
        with self.lock:
            end = min(offset + page_size, len(self.users))
            page = self.users[offset:end] if offset < len(self.users) else []
            return protos.ListUsersResponse(
                users=[protos.User(**u) for u in page],
                next_page_token=str(end) if end < len(self.users) else "",
                total=len(self.users),
            )

    def StreamUsers(self, request, context):
        context.send_initial_metadata(VERSION)
        if request.role and request.role not in ROLES:
            context.abort(grpc.StatusCode.INVALID_ARGUMENT, "role must be admin, member or viewer")
        with self.lock:
            matched = [u for u in self.users if not request.role or u["role"] == request.role]
        for u in matched:
            yield protos.User(**u)


def serve(host, port, users, lock, atoi):
    server = grpc.server(futures.ThreadPoolExecutor(max_workers=8))
    services.add_UserServiceServicer_to_server(UserService(users, lock, atoi), server)
    server.add_insecure_port(f"{host}:{port}")
    server.start()
    print(f"serv2 (Python) gRPC listening on :{port}")
    return server
