package transport

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/AlanDavd/duva/internal/config"
)

// maxStreamMessages bounds how much of a server stream is kept in memory.
const maxStreamMessages = 10_000

type grpcProto struct {
	address  string
	conn     *grpc.ClientConn
	files    *protoregistry.Files
	types    *dynamicpb.Types // protojson resolver (Any, extensions)
	timeout  time.Duration
	metadata map[string]string
	auth     *tokenSource
}

// newGRPC loads method descriptors (compiled .proto files, descriptor sets,
// or server reflection) and creates a lazy connection. Only reflection
// touches the network here.
func newGRPC(cfg *config.Config, auth *tokenSource) (protocol, error) {
	c := cfg.GRPC
	if c.Address == "" {
		return nil, errors.New("grpc tests found but grpc.address is not set in config")
	}
	if !c.Reflection && len(c.ProtoFiles)+len(c.DescriptorSets) == 0 {
		return nil, errors.New("grpc needs proto_files, descriptor_sets or reflection: true")
	}
	creds := insecure.NewCredentials()
	if c.TLS {
		creds = credentials.NewTLS(&tls.Config{})
	}
	conn, err := grpc.NewClient(c.Address, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, err
	}
	var fdps []*descriptorpb.FileDescriptorProto
	if c.Reflection {
		ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
		ctx, err = withAuth(ctx, auth, c.Metadata)
		if err == nil {
			fdps, err = fromReflection(ctx, conn)
		}
		cancel()
	} else {
		var sets []*descriptorpb.FileDescriptorProto
		if fdps, err = fromProtoFiles(c.ProtoPaths, c.ProtoFiles); err == nil {
			sets, err = fromDescriptorSets(c.DescriptorSets)
			fdps = append(fdps, sets...)
		}
	}
	var files *protoregistry.Files
	if err == nil {
		files, err = registry(fdps)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return &grpcProto{
		address: c.Address, conn: conn, files: files, types: dynamicpb.NewTypes(files),
		timeout: c.Timeout, metadata: c.Metadata, auth: auth,
	}, nil
}

// withAuth adds the OAuth2 token as authorization metadata, unless the
// call's own metadata already sets authorization.
func withAuth(ctx context.Context, auth *tokenSource, md map[string]string) (context.Context, error) {
	if auth == nil || hasKey(md, "authorization") {
		return ctx, nil
	}
	v, err := auth.authorization(ctx)
	if err != nil {
		return ctx, err
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", v), nil
}

func (p *grpcProto) close() error { return p.conn.Close() }

func (p *grpcProto) check(req Request) error {
	md, err := p.method(req.GRPC.Method)
	if err != nil {
		return err
	}
	streaming := md.IsStreamingClient() || md.IsStreamingServer()
	if req.CursorTo != "" {
		if streaming {
			return fmt.Errorf("%s is streaming; paginate only works with unary methods", req.GRPC.Method)
		}
		if _, _, err := cursorTarget(req.CursorTo, "request"); err != nil {
			return err
		}
	}
	_, isList := req.GRPC.Message.([]any)
	switch {
	case md.IsStreamingClient() && req.GRPC.Message != nil && !isList:
		return fmt.Errorf("%s is client-streaming: grpc.request must be a list of messages", req.GRPC.Method)
	case !md.IsStreamingClient() && isList:
		return fmt.Errorf("%s takes one request message, not a list", req.GRPC.Method)
	}
	return nil
}

// method looks up a method by "package.Service/Method".
func (p *grpcProto) method(name string) (protoreflect.MethodDescriptor, error) {
	svc, m, ok := strings.Cut(name, "/")
	if !ok || svc == "" || m == "" {
		return nil, fmt.Errorf("grpc.method %q must be package.Service/Method", name)
	}
	d, err := p.files.FindDescriptorByName(protoreflect.FullName(svc))
	if err != nil {
		return nil, fmt.Errorf("service %q not found in the gRPC descriptors", svc)
	}
	sd, ok := d.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil, fmt.Errorf("%q is not a service", svc)
	}
	md := sd.Methods().ByName(protoreflect.Name(m))
	if md == nil {
		return nil, fmt.Errorf("method %q not found in %s", m, svc)
	}
	return md, nil
}

func (p *grpcProto) call(req Request) Call {
	r := *req.GRPC
	r.Metadata, r.Message = withDefaults(r.Metadata, p.metadata), cloneJSON(r.Message)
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
		fmt.Fprintf(&b, "\n%s: %s", k, redact(k, c.req.Metadata[k]))
	}
	msg, _ := json.Marshal(c.req.Message)
	fmt.Fprintf(&b, "\n%s", msg)
	return b.String()
}

// Send runs every kind of call as a stream: unary is one message each way.
// Client and bidi streams send all request messages, close the send side,
// then read every response. For server-streaming methods Body is the list of
// messages received (even if the stream then fails); otherwise it is the one
// response message, or nil on error.
func (c *grpcCall) Send(ctx context.Context) (*Response, error) {
	inputs := []any{c.req.Message}
	if c.md.IsStreamingClient() {
		inputs, _ = c.req.Message.([]any)
	}
	msgs := make([]*dynamicpb.Message, len(inputs))
	for i, in := range inputs {
		m := dynamicpb.NewMessage(c.md.Input())
		if in != nil {
			b, err := json.Marshal(in)
			if err != nil {
				return nil, err
			}
			if err := (protojson.UnmarshalOptions{Resolver: c.p.types}).Unmarshal(b, m); err != nil {
				return nil, fmt.Errorf("encoding request as %s: %w", c.md.Input().FullName(), err)
			}
		}
		msgs[i] = m
	}
	ctx, cancel := context.WithTimeout(ctx, c.p.timeout)
	defer cancel()
	for k, v := range c.req.Metadata {
		ctx = metadata.AppendToOutgoingContext(ctx, k, v)
	}
	ctx, err := withAuth(ctx, c.p.auth, c.req.Metadata)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	desc := &grpc.StreamDesc{ServerStreams: c.md.IsStreamingServer(), ClientStreams: c.md.IsStreamingClient()}
	var received []any
	var header, trailer metadata.MD
	stream, callErr := c.p.conn.NewStream(ctx, desc, "/"+c.req.Method)
	if callErr == nil {
		callErr = c.exchange(stream, msgs, &received)
		header, _ = stream.Header()
		trailer = stream.Trailer()
	}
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
	switch {
	case c.md.IsStreamingServer():
		if received == nil {
			received = []any{}
		}
		out.Body = received
	case callErr == nil && len(received) == 1:
		out.Body = received[0]
	}
	return out, nil
}

// exchange sends msgs, then receives until the stream ends. It returns the
// final status error (nil for OK).
func (c *grpcCall) exchange(stream grpc.ClientStream, msgs []*dynamicpb.Message, received *[]any) error {
	for _, m := range msgs {
		if err := stream.SendMsg(m); err != nil {
			break // io.EOF: the server ended the call; RecvMsg has the status
		}
	}
	if err := stream.CloseSend(); err != nil {
		return err
	}
	for {
		resp := dynamicpb.NewMessage(c.md.Output())
		err := stream.RecvMsg(resp)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		// EmitUnpopulated: proto3 can't tell 0 from unset, so always show the field.
		b, err := protojson.MarshalOptions{Resolver: c.p.types, EmitUnpopulated: true}.Marshal(resp)
		if err != nil {
			return err
		}
		if len(*received) == maxStreamMessages {
			return fmt.Errorf("stream sent more than %d messages; duva stops reading there", maxStreamMessages)
		}
		*received = append(*received, parseBody(b))
		if !c.md.IsStreamingServer() {
			return nil // grpc-go has already checked the status for a single response
		}
	}
}
