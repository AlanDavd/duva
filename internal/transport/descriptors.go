package transport

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/bufbuild/protocompile"
	"google.golang.org/grpc"
	rpb "google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	// Well-known types, so descriptor sets and reflection responses that
	// leave them out still resolve.
	_ "google.golang.org/protobuf/types/known/anypb"
	_ "google.golang.org/protobuf/types/known/durationpb"
	_ "google.golang.org/protobuf/types/known/emptypb"
	_ "google.golang.org/protobuf/types/known/fieldmaskpb"
	_ "google.golang.org/protobuf/types/known/structpb"
	_ "google.golang.org/protobuf/types/known/timestamppb"
	_ "google.golang.org/protobuf/types/known/wrapperspb"
)

// The three descriptor sources all produce FileDescriptorProtos; registry
// turns them into one resolvable set.

func fromProtoFiles(importPaths, files []string) ([]*descriptorpb.FileDescriptorProto, error) {
	comp := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{ImportPaths: importPaths}),
	}
	compiled, err := comp.Compile(context.Background(), files...)
	if err != nil {
		return nil, fmt.Errorf("compiling protos: %w", err)
	}
	var out []*descriptorpb.FileDescriptorProto
	seen := map[string]bool{}
	var walk func(fd protoreflect.FileDescriptor)
	walk = func(fd protoreflect.FileDescriptor) {
		if seen[fd.Path()] {
			return
		}
		seen[fd.Path()] = true
		for i := range fd.Imports().Len() {
			walk(fd.Imports().Get(i).FileDescriptor)
		}
		out = append(out, protodesc.ToFileDescriptorProto(fd))
	}
	for _, f := range compiled {
		walk(f)
	}
	return out, nil
}

// fromDescriptorSets reads `protoc --descriptor_set_out` / `buf build -o` files.
func fromDescriptorSets(paths []string) ([]*descriptorpb.FileDescriptorProto, error) {
	var out []*descriptorpb.FileDescriptorProto
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		var set descriptorpb.FileDescriptorSet
		if err := proto.Unmarshal(b, &set); err != nil {
			return nil, fmt.Errorf("%s: not a FileDescriptorSet: %w", p, err)
		}
		out = append(out, set.File...)
	}
	return out, nil
}

// fromReflection asks the server (grpc.reflection.v1) for every service it
// exposes and the files they need.
// shortcut: v1 only; add the v1alpha fallback if a server predates it.
func fromReflection(ctx context.Context, conn *grpc.ClientConn) ([]*descriptorpb.FileDescriptorProto, error) {
	stream, err := rpb.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
	if err != nil {
		return nil, fmt.Errorf("grpc reflection: %w", err)
	}
	defer stream.CloseSend()
	ask := func(r *rpb.ServerReflectionRequest) (*rpb.ServerReflectionResponse, error) {
		if err := stream.Send(r); err != nil {
			return nil, err
		}
		resp, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if e := resp.GetErrorResponse(); e != nil {
			return nil, errors.New(e.GetErrorMessage())
		}
		return resp, nil
	}
	files := map[string]*descriptorpb.FileDescriptorProto{}
	var order []string
	add := func(resp *rpb.ServerReflectionResponse) error {
		for _, b := range resp.GetFileDescriptorResponse().GetFileDescriptorProto() {
			fd := new(descriptorpb.FileDescriptorProto)
			if err := proto.Unmarshal(b, fd); err != nil {
				return err
			}
			if files[fd.GetName()] == nil {
				order = append(order, fd.GetName())
			}
			files[fd.GetName()] = fd
		}
		return nil
	}

	list, err := ask(&rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_ListServices{}})
	if err != nil {
		return nil, fmt.Errorf("grpc reflection: %w", err)
	}
	for _, s := range list.GetListServicesResponse().GetService() {
		if strings.HasPrefix(s.GetName(), "grpc.reflection.") {
			continue
		}
		r, err := ask(&rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_FileContainingSymbol{FileContainingSymbol: s.GetName()}})
		if err != nil {
			return nil, fmt.Errorf("grpc reflection: service %s: %w", s.GetName(), err)
		}
		if err := add(r); err != nil {
			return nil, err
		}
	}
	// Servers usually send dependencies along; fetch any they didn't.
	asked := map[string]bool{}
	for i := 0; i < len(order); i++ {
		for _, dep := range files[order[i]].GetDependency() {
			if files[dep] != nil || asked[dep] {
				continue
			}
			if _, err := protoregistry.GlobalFiles.FindFileByPath(dep); err == nil {
				continue
			}
			asked[dep] = true
			r, err := ask(&rpb.ServerReflectionRequest{MessageRequest: &rpb.ServerReflectionRequest_FileByFilename{FileByFilename: dep}})
			if err != nil {
				return nil, fmt.Errorf("grpc reflection: file %s: %w", dep, err)
			}
			if err := add(r); err != nil {
				return nil, err
			}
		}
	}
	out := make([]*descriptorpb.FileDescriptorProto, len(order))
	for i, name := range order {
		out[i] = files[name]
	}
	return out, nil
}

// registry links files in dependency order. Dependencies missing from the
// input fall back to the well-known types compiled into duva.
func registry(fdps []*descriptorpb.FileDescriptorProto) (*protoregistry.Files, error) {
	byName := map[string]*descriptorpb.FileDescriptorProto{}
	for _, f := range fdps {
		byName[f.GetName()] = f
	}
	reg := new(protoregistry.Files)
	var register func(name string, stack []string) error
	register = func(name string, stack []string) error {
		if _, err := reg.FindFileByPath(name); err == nil {
			return nil
		}
		fdp := byName[name]
		if fdp == nil {
			if fd, err := protoregistry.GlobalFiles.FindFileByPath(name); err == nil {
				return reg.RegisterFile(fd)
			}
			return fmt.Errorf("%s imports %s, which wasn't provided (descriptor sets need --include_imports)", stack[len(stack)-1], name)
		}
		for _, s := range stack {
			if s == name {
				return fmt.Errorf("import cycle through %s", name)
			}
		}
		for _, dep := range fdp.GetDependency() {
			if err := register(dep, append(stack, name)); err != nil {
				return err
			}
		}
		fd, err := protodesc.NewFile(fdp, reg)
		if err != nil {
			return err
		}
		return reg.RegisterFile(fd)
	}
	for _, f := range fdps {
		if err := register(f.GetName(), nil); err != nil {
			return nil, err
		}
	}
	return reg, nil
}
