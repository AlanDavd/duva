package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/bufbuild/protocompile"
	"github.com/bufbuild/protocompile/linker"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"duva/internal/config"
)

type grpcProto struct {
	address  string
	conn     *grpc.ClientConn
	resolver linker.Resolver
	timeout  time.Duration
}

// newGRPC compiles the .proto files at runtime (no protoc) and creates a
// lazy connection; nothing is dialed until the first call.
func newGRPC(cfg *config.Config) (protocol, error) {
	c := cfg.GRPC
	if c.Address == "" {
		return nil, errors.New("grpc tests found but grpc.address is not set in config")
	}
	if len(c.ProtoFiles) == 0 {
		return nil, errors.New("grpc.proto_files is empty")
	}
	comp := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{ImportPaths: c.ProtoPaths}),
	}
	files, err := comp.Compile(context.Background(), c.ProtoFiles...)
	if err != nil {
		return nil, fmt.Errorf("compiling protos: %w", err)
	}
	creds := insecure.NewCredentials()
	if c.TLS {
		creds = credentials.NewTLS(&tls.Config{})
	}
	conn, err := grpc.NewClient(c.Address, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, err
	}
	return &grpcProto{address: c.Address, conn: conn, resolver: files.AsResolver(), timeout: c.Timeout}, nil
}

func (p *grpcProto) close() error { return p.conn.Close() }

func (p *grpcProto) check(req Request) error {
	if _, err := p.method(req.GRPC.Method); err != nil {
		return err
	}
	if req.CursorTo != "" {
		if _, _, err := cursorTarget(req.CursorTo, "request"); err != nil {
			return err
		}
	}
	return nil
}

// method looks up a unary method by "package.Service/Method".
func (p *grpcProto) method(name string) (protoreflect.MethodDescriptor, error) {
	svc, m, ok := strings.Cut(name, "/")
	if !ok || svc == "" || m == "" {
		return nil, fmt.Errorf("grpc.method %q must be package.Service/Method", name)
	}
	d, err := p.resolver.FindDescriptorByName(protoreflect.FullName(svc))
	if err != nil {
		return nil, fmt.Errorf("service %q not found in proto files", svc)
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%q is not a service", svc)
	}
	md := sd.Methods().ByName(protoreflect.Name(m))
	if md == nil {
		return nil, fmt.Errorf("method %q not found in %s", m, svc)
	}
	if md.IsStreamingClient() || md.IsStreamingServer() {
		return nil, fmt.Errorf("%s is streaming; only unary calls are supported", name)
	}
	return md, nil
}

func (p *grpcProto) call(req Request) Call {
	r := *req.GRPC
	r.Metadata, r.Message = cloneMap(r.Metadata), cloneJSON(r.Message)
	md, _ := p.method(r.Method) // validated by check
	return &grpcCall{p: p, md: md, req: r, cursorTo: req.CursorTo}
}

type grpcCall struct {
	p        *grpcProto
	md       protoreflect.MethodDescriptor
	req      GRPCRequest
	cursorTo string
}

func (c *grpcCall) SetCursor(token any) {
	_, field, _ := strings.Cut(c.cursorTo, ".")
	c.req.Message = setPath(c.req.Message, field, token)
}

func (c *grpcCall) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "grpc %s %s", c.p.address, c.req.Method)
	for _, k := range slices.Sorted(maps.Keys(c.req.Metadata)) {
		fmt.Fprintf(&b, "\n%s: %s", k, c.req.Metadata[k])
	}
	msg, _ := json.Marshal(c.req.Message)
	fmt.Fprintf(&b, "\n%s", msg)
	return b.String()
}

func (c *grpcCall) Send(ctx context.Context) (*Response, error) {
	req := dynamicpb.NewMessage(c.md.Input())
	if c.req.Message != nil {
		b, err := json.Marshal(c.req.Message)
		if err != nil {
			return nil, err
		}
		if err := (protojson.UnmarshalOptions{Resolver: c.p.resolver}).Unmarshal(b, req); err != nil {
			return nil, fmt.Errorf("encoding request as %s: %w", c.md.Input().FullName(), err)
		}
	}
	for k, v := range c.req.Metadata {
		ctx = metadata.AppendToOutgoingContext(ctx, k, v)
	}
	ctx, cancel := context.WithTimeout(ctx, c.p.timeout)
	defer cancel()

	resp := dynamicpb.NewMessage(c.md.Output())
	var header, trailer metadata.MD
	start := time.Now()
	callErr := c.p.conn.Invoke(ctx, "/"+c.req.Method, req, resp, grpc.Header(&header), grpc.Trailer(&trailer))
	out := &Response{Duration: time.Since(start), Headers: http.Header{}}

	st := status.Convert(callErr)
	if int(st.Code()) < len(codeNames) {
		out.Code = codeNames[st.Code()]
	}
	out.Message = st.Message()
	for _, m := range []metadata.MD{header, trailer} {
		for k, vs := range m {
			for _, v := range vs {
				out.Headers.Add(k, v)
			}
		}
	}
	if callErr == nil {
		// EmitUnpopulated: proto3 can't tell 0 from unset, so always show the field.
		b, err := protojson.MarshalOptions{Resolver: c.p.resolver, EmitUnpopulated: true}.Marshal(resp)
		if err != nil {
			return nil, err
		}
		out.Body = parseBody(b)
	}
	return out, nil
}
