package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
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

	"duva/internal/contract"
)

type GRPCCall struct {
	Method   string // pkg.Service/Method
	Metadata map[string]string
	Request  any // JSON-shaped, protojson field names
}

func (c *GRPCCall) Describe(address string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "grpc %s %s", address, c.Method)
	for _, k := range sorted(c.Metadata) {
		fmt.Fprintf(&b, "\n%s: %s", k, c.Metadata[k])
	}
	req, _ := json.Marshal(c.Request)
	fmt.Fprintf(&b, "\n%s", req)
	return b.String()
}

type GRPC struct {
	Address  string
	conn     *grpc.ClientConn
	resolver linker.Resolver
	timeout  time.Duration
}

type GRPCOptions struct {
	Address    string
	TLS        bool
	Timeout    time.Duration
	ProtoPaths []string
	ProtoFiles []string
}

// NewGRPC compiles the .proto files at runtime (no protoc) and creates a lazy
// client connection; nothing is dialed until the first call.
func NewGRPC(ctx context.Context, o GRPCOptions) (*GRPC, error) {
	if len(o.ProtoFiles) == 0 {
		return nil, fmt.Errorf("grpc.proto_files is empty")
	}
	comp := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{ImportPaths: o.ProtoPaths}),
	}
	files, err := comp.Compile(ctx, o.ProtoFiles...)
	if err != nil {
		return nil, fmt.Errorf("compiling protos: %w", err)
	}
	creds := insecure.NewCredentials()
	if o.TLS {
		creds = credentials.NewTLS(&tls.Config{})
	}
	conn, err := grpc.NewClient(o.Address, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, err
	}
	return &GRPC{Address: o.Address, conn: conn, resolver: files.AsResolver(), timeout: o.Timeout}, nil
}

func (g *GRPC) Close() error { return g.conn.Close() }

// Method looks up a unary method by "pkg.Service/Method".
func (g *GRPC) Method(name string) (protoreflect.MethodDescriptor, error) {
	svc, m, _ := strings.Cut(name, "/")
	d, err := g.resolver.FindDescriptorByName(protoreflect.FullName(svc))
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

func (g *GRPC) Do(ctx context.Context, c *GRPCCall) (*Response, error) {
	md, err := g.Method(c.Method)
	if err != nil {
		return nil, err
	}
	req := dynamicpb.NewMessage(md.Input())
	if c.Request != nil {
		b, err := json.Marshal(c.Request)
		if err != nil {
			return nil, err
		}
		if err := (protojson.UnmarshalOptions{Resolver: g.resolver}).Unmarshal(b, req); err != nil {
			return nil, fmt.Errorf("encoding request as %s: %w", md.Input().FullName(), err)
		}
	}
	for k, v := range c.Metadata {
		ctx = metadata.AppendToOutgoingContext(ctx, k, v)
	}
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	resp := dynamicpb.NewMessage(md.Output())
	var header, trailer metadata.MD
	start := time.Now()
	callErr := g.conn.Invoke(ctx, "/"+c.Method, req, resp, grpc.Header(&header), grpc.Trailer(&trailer))
	out := &Response{Duration: time.Since(start), Headers: http.Header{}}

	st := status.Convert(callErr)
	out.Code, out.Message = codeNames[uint32(st.Code())], st.Message()
	for _, m := range []metadata.MD{header, trailer} {
		for k, vs := range m {
			for _, v := range vs {
				out.Headers.Add(k, v)
			}
		}
	}
	if callErr == nil {
		// EmitUnpopulated: proto3 can't tell 0 from unset, so always show the field.
		b, err := protojson.MarshalOptions{Resolver: g.resolver, EmitUnpopulated: true}.Marshal(resp)
		if err != nil {
			return nil, err
		}
		out.Body = parseBody(b)
	}
	return out, nil
}

var codeNames = func() map[uint32]string {
	m := map[uint32]string{}
	for name, c := range contract.CodeByName {
		m[c] = name
	}
	return m
}()
