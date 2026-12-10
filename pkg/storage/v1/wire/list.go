package wire

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

const MaxListPartBytes = MaxChunkBytes

var errListFraming = errors.New("the list stream breaks the framing rules")

func listPathOf(desc protoreflect.MessageDescriptor) []protoreflect.FieldDescriptor {
	return findListPath(desc, map[protoreflect.FullName]bool{})
}

func findListPath(desc protoreflect.MessageDescriptor, visiting map[protoreflect.FullName]bool) []protoreflect.FieldDescriptor {
	if visiting[desc.FullName()] {
		return nil
	}
	visiting[desc.FullName()] = true
	defer delete(visiting, desc.FullName())
	for index := range desc.Fields().Len() {
		field := desc.Fields().Get(index)
		if marked, _ := proto.GetExtension(field.Options(), storagepb.E_List).(bool); marked {
			return []protoreflect.FieldDescriptor{field}
		}
	}
	for index := range desc.Fields().Len() {
		field := desc.Fields().Get(index)
		if field.Message() == nil || field.IsList() || field.IsMap() || field.ContainingOneof() != nil {
			continue
		}
		if rest := findListPath(field.Message(), visiting); rest != nil {
			return append([]protoreflect.FieldDescriptor{field}, rest...)
		}
	}
	return nil
}

func listAt(message protoreflect.Message, path []protoreflect.FieldDescriptor, mutable bool) protoreflect.List {
	for _, field := range path[:len(path)-1] {
		if mutable {
			message = message.Mutable(field).Message()
			continue
		}
		message = message.Get(field).Message()
	}
	if mutable {
		return message.Mutable(path[len(path)-1]).List()
	}
	return message.Get(path[len(path)-1]).List()
}

func shallowWithout(message protoreflect.Message, path []protoreflect.FieldDescriptor) protoreflect.Message {
	copied := message.New()
	message.Range(func(populated protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		switch {
		case populated.Number() != path[0].Number():
			copied.Set(populated, value)
		case len(path) > 1:
			copied.Set(populated, protoreflect.ValueOfMessage(shallowWithout(value.Message(), path[1:])))
		}
		return true
	})
	return copied
}

func splitList(response proto.Message, path []protoreflect.FieldDescriptor) []proto.Message {
	items := listAt(response.ProtoReflect(), path, false)
	first := shallowWithout(response.ProtoReflect(), path)
	parts := []proto.Message{first.Interface()}
	field := path[len(path)-1]
	var part protoreflect.List
	size := 0
	for index := range items.Len() {
		item := items.Get(index)
		itemSize := protowire.SizeTag(field.Number()) + protowire.SizeBytes(proto.Size(item.Message().Interface()))
		switch {
		case part == nil:
			part = listAt(first, path, true)
		case size+itemSize > MaxListPartBytes:
			next := response.ProtoReflect().New()
			parts = append(parts, next.Interface())
			part, size = listAt(next, path, true), 0
		}
		part.Append(item)
		size += itemSize
	}
	return parts
}

func pathPresent(message protoreflect.Message, path []protoreflect.FieldDescriptor) bool {
	for _, field := range path[:len(path)-1] {
		if !message.Has(field) {
			return false
		}
		message = message.Get(field).Message()
	}
	return true
}

func (s *Server) sendList(stream grpc.ServerStream, m *method, response proto.Message) error {
	ctx := stream.Context()
	if field, invalid := firstInvalidString(response.ProtoReflect()); invalid {
		return s.encodeError(ctx, m, fmt.Errorf("response field %s is not valid UTF-8", field))
	}
	path := listPathOf(response.ProtoReflect().Descriptor())
	count := listAt(response.ProtoReflect(), path, false).Len()
	parts := splitList(response, path)
	for _, part := range parts {
		if size := proto.Size(part); size > MaxMessageBytes {
			return s.encodeError(ctx, m, fmt.Errorf("a list stream message of %d bytes exceeds the %d byte message limit",
				size, MaxMessageBytes))
		}
	}
	if err := stream.SetHeader(metadata.Pairs(HeaderListCount, strconv.Itoa(count))); err != nil {
		return status.Error(codes.Internal, "cannot set storage response headers")
	}
	for _, part := range parts {
		if err := stream.SendMsg(part); err != nil {
			return err
		}
	}
	return nil
}

func parseListCount(header metadata.MD) (int, error) {
	counts := header.Get(HeaderListCount)
	if len(counts) != 1 {
		return 0, fmt.Errorf("%w: the stream must declare its item count once", errListFraming)
	}
	count, err := strconv.Atoi(counts[0])
	if err != nil || count < 0 {
		return 0, fmt.Errorf("%w: the declared item count is invalid", errListFraming)
	}
	return count, nil
}

func appendListPart(list protoreflect.List, part protoreflect.Message, path []protoreflect.FieldDescriptor) error {
	for _, field := range path {
		other := false
		part.Range(func(populated protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
			other = populated.Number() != field.Number()
			return !other
		})
		if other {
			return fmt.Errorf("%w: a later message carries a field other than the list", errListFraming)
		}
		if !field.IsList() {
			part = part.Get(field).Message()
		}
	}
	items := part.Get(path[len(path)-1]).List()
	if items.Len() == 0 {
		return fmt.Errorf("%w: a later message carries no part of the list", errListFraming)
	}
	for index := range items.Len() {
		list.Append(items.Get(index))
	}
	return nil
}

func (c *Client) list(ctx context.Context, m *method, request, response proto.Message,
	open func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error)) error {
	callCtx, evidence, err := c.prepare(ctx, m, request, c.conn, MaxMessageBytes)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithCancel(callCtx)
	defer cancel()
	stream, err := open(callCtx)
	if err != nil {
		return decodeError(ctx, m, err, evidence)
	}
	header, err := stream.Header()
	if err != nil {
		return decodeError(ctx, m, err, evidence)
	}
	if err := stream.RecvMsg(response); err != nil {
		if errors.Is(err, io.EOF) {
			return c.responseError(m, errors.New("the response stream is empty"))
		}
		return c.callError(ctx, m, err, evidence, header)
	}
	if err := c.checkServed(m, header); err != nil {
		return err
	}
	declared, err := parseListCount(header)
	if err != nil {
		return c.responseError(m, err)
	}
	path := listPathOf(response.ProtoReflect().Descriptor())
	var list protoreflect.List
	if pathPresent(response.ProtoReflect(), path) {
		list = listAt(response.ProtoReflect(), path, true)
	}
	received := func() int {
		if list == nil {
			return 0
		}
		return list.Len()
	}
	for {
		if received() > declared {
			return c.responseError(m, fmt.Errorf("%w: the stream carries more items than it declared", errListFraming))
		}
		part := response.ProtoReflect().New()
		err := stream.RecvMsg(part.Interface())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return decodeError(ctx, m, err, evidence)
		}
		if list == nil {
			return c.responseError(m, fmt.Errorf("%w: a part follows a response without the list's record", errListFraming))
		}
		if err := appendListPart(list, part, path); err != nil {
			return c.responseError(m, err)
		}
	}
	if received() != declared {
		return c.responseError(m, fmt.Errorf("%w: the stream carries %d items but declared %d", errListFraming, received(), declared))
	}
	return nil
}
