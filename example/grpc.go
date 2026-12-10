package main

// The gRPC side of serv1: users.v1.UserService from proto/users/v1/users.proto.
//
// A real service would use protoc-generated code. This example compiles the
// .proto at startup and uses dynamic messages instead, so it runs with plain
// `go run .` and no protoc. Handlers convert to and from the Go structs in
// main.go through JSON, so the business logic reads like normal Go.

import (
	"context"
	_ "embed"
	"encoding/json"
	"log"
	"net"
	"strconv"

	"github.com/bufbuild/protocompile"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"
)

//go:embed proto/users/v1/users.proto
var usersProto string

func getUserRPC(ctx context.Context, in struct {
	ID int `json:"id"`
}) (any, error) {
	grpc.SetHeader(ctx, metadata.Pairs("x-api-version", "1"))
	if in.ID <= 0 {
		return nil, status.Error(codes.InvalidArgument, "id must be positive")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, u := range users {
		if u.ID == in.ID {
			return u, nil
		}
	}
	return nil, status.Error(codes.NotFound, "user not found")
}

func listUsersRPC(ctx context.Context, in struct {
	PageSize  int    `json:"page_size"`
	PageToken string `json:"page_token"`
}) (any, error) {
	grpc.SetHeader(ctx, metadata.Pairs("x-api-version", "1"))
	if in.PageSize == 0 {
		in.PageSize = 10
	}
	if in.PageSize < 1 || in.PageSize > 50 {
		return nil, status.Error(codes.InvalidArgument, "page_size must be between 1 and 50")
	}
	offset := 0
	if in.PageToken != "" {
		n, err := strconv.Atoi(in.PageToken)
		if err != nil || n < 0 {
			return nil, status.Error(codes.InvalidArgument, "invalid page_token")
		}
		offset = n
	}
	mu.Lock()
	defer mu.Unlock()
	end := min(offset+in.PageSize, len(users))
	page := []User{}
	if offset < len(users) {
		page = users[offset:end]
	}
	next := ""
	if end < len(users) {
		next = strconv.Itoa(end)
	}
	return map[string]any{"users": page, "next_page_token": next, "total": len(users)}, nil
}

func streamUsersRPC(in struct {
	Role string `json:"role"`
}, send func(any) error) error {
	switch in.Role {
	case "", "admin", "member", "viewer":
	default:
		return status.Error(codes.InvalidArgument, "role must be admin, member or viewer")
	}
	mu.Lock()
	var matched []User
	for _, u := range users {
		if in.Role == "" || u.Role == in.Role {
			matched = append(matched, u)
		}
	}
	mu.Unlock()
	for _, u := range matched {
		if err := send(u); err != nil {
			return err
		}
	}
	return nil
}

func serveGRPC(addr string) {
	files, err := (&protocompile.Compiler{
		Resolver: &protocompile.SourceResolver{Accessor: protocompile.SourceAccessorFromMap(
			map[string]string{"users/v1/users.proto": usersProto})},
	}).Compile(context.Background(), "users/v1/users.proto")
	if err != nil {
		log.Fatal(err)
	}
	// Registered globally so server reflection can describe the service.
	if err := protoregistry.GlobalFiles.RegisterFile(files[0]); err != nil {
		log.Fatal(err)
	}
	svc := files[0].Services().ByName("UserService")

	srv := grpc.NewServer()
	srv.RegisterService(&grpc.ServiceDesc{
		ServiceName: string(svc.FullName()),
		HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			unary(svc, "GetUser", getUserRPC),
			unary(svc, "ListUsers", listUsersRPC),
		},
		Streams: []grpc.StreamDesc{
			serverStream(svc, "StreamUsers", streamUsersRPC),
		},
	}, nil)
	reflection.Register(srv) // lets duva use `reflection: true` instead of proto_files

	lis, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatal(err)
	}
	log.Println("serv1 (Go) gRPC listening on", addr)
	log.Fatal(srv.Serve(lis))
}

// unary adapts fn to a gRPC method: decode the request into In, encode the result.
func unary[In any](svc protoreflect.ServiceDescriptor, name string, fn func(context.Context, In) (any, error)) grpc.MethodDesc {
	md := svc.Methods().ByName(protoreflect.Name(name))
	return grpc.MethodDesc{
		MethodName: name,
		Handler: func(_ any, ctx context.Context, dec func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			req := dynamicpb.NewMessage(md.Input())
			if err := dec(req); err != nil {
				return nil, err
			}
			var in In
			if err := fromProto(req, &in); err != nil {
				return nil, err
			}
			out, err := fn(ctx, in)
			if err != nil {
				return nil, err
			}
			return toProto(md.Output(), out)
		},
	}
}

// serverStream adapts fn to a server-streaming method: one request, any number of sends.
func serverStream[In any](svc protoreflect.ServiceDescriptor, name string, fn func(In, func(any) error) error) grpc.StreamDesc {
	md := svc.Methods().ByName(protoreflect.Name(name))
	return grpc.StreamDesc{
		StreamName:    name,
		ServerStreams: true,
		Handler: func(_ any, stream grpc.ServerStream) error {
			stream.SetHeader(metadata.Pairs("x-api-version", "1"))
			req := dynamicpb.NewMessage(md.Input())
			if err := stream.RecvMsg(req); err != nil {
				return err
			}
			var in In
			if err := fromProto(req, &in); err != nil {
				return err
			}
			return fn(in, func(v any) error {
				m, err := toProto(md.Output(), v)
				if err != nil {
					return err
				}
				return stream.SendMsg(m)
			})
		},
	}
}

func fromProto(m proto.Message, v any) error {
	b, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(m)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func toProto(d protoreflect.MessageDescriptor, v any) (*dynamicpb.Message, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	m := dynamicpb.NewMessage(d)
	return m, protojson.Unmarshal(b, m)
}
