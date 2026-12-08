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

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

const MaxListPartBytes = MaxChunkBytes

var errListFraming = errors.New("the list stream breaks the framing rules")

func listPathsOf(desc protoreflect.MessageDescriptor) [][]protoreflect.FieldDescriptor {
	return findListPaths(desc, map[protoreflect.FullName]bool{})
}

func findListPaths(desc protoreflect.MessageDescriptor, visiting map[protoreflect.FullName]bool) [][]protoreflect.FieldDescriptor {
	if visiting[desc.FullName()] {
		return nil
	}
	visiting[desc.FullName()] = true
	defer delete(visiting, desc.FullName())
	var paths [][]protoreflect.FieldDescriptor
	for index := range desc.Fields().Len() {
		field := desc.Fields().Get(index)
		if marked, _ := proto.GetExtension(field.Options(), storagepb.E_List).(bool); marked {
			paths = append(paths, []protoreflect.FieldDescriptor{field})
			continue
		}
		if field.Message() == nil || field.IsList() || field.IsMap() || field.ContainingOneof() != nil {
			continue
		}
		for _, rest := range findListPaths(field.Message(), visiting) {
			paths = append(paths, append([]protoreflect.FieldDescriptor{field}, rest...))
		}
	}
	return paths
}

func through(paths [][]protoreflect.FieldDescriptor, field protoreflect.FieldDescriptor) (bool, [][]protoreflect.FieldDescriptor) {
	ends := false
	var below [][]protoreflect.FieldDescriptor
	for _, path := range paths {
		switch {
		case path[0].Number() != field.Number():
		case len(path) == 1:
			ends = true
		default:
			below = append(below, path[1:])
		}
	}
	return ends, below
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

func shallowWithout(message protoreflect.Message, paths [][]protoreflect.FieldDescriptor) protoreflect.Message {
	copied := message.New()
	message.Range(func(populated protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		ends, below := through(paths, populated)
		switch {
		case ends:
		case len(below) > 0:
			copied.Set(populated, protoreflect.ValueOfMessage(shallowWithout(value.Message(), below)))
		default:
			copied.Set(populated, value)
		}
		return true
	})
	return copied
}

func splitList(response proto.Message, paths [][]protoreflect.FieldDescriptor) []proto.Message {
	current := shallowWithout(response.ProtoReflect(), paths)
	parts := []proto.Message{current.Interface()}
	size := 0
	for _, path := range paths {
		items := listAt(response.ProtoReflect(), path, false)
		field := path[len(path)-1]
		var part protoreflect.List
		for index := range items.Len() {
			item := items.Get(index)
			itemSize := protowire.SizeTag(field.Number()) + protowire.SizeBytes(proto.Size(item.Message().Interface()))
			if size > 0 && size+itemSize > MaxListPartBytes {
				current = response.ProtoReflect().New()
				parts = append(parts, current.Interface())
				part, size = nil, 0
			}
			if part == nil {
				part = listAt(current, path, true)
			}
			part.Append(item)
			size += itemSize
		}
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
	paths := listPathsOf(response.ProtoReflect().Descriptor())
	count := 0
	for _, path := range paths {
		count += listAt(response.ProtoReflect(), path, false).Len()
	}
	pairs := []string{HeaderListCount, strconv.Itoa(count)}
	var parts []proto.Message
	if blobs := itemBlobPathsOf(paths); blobs != nil {
		taken := takeItemBlobs(response.ProtoReflect(), paths, blobs)
		pairs = append(pairs, itemBlobPairs(taken)...)
		parts = splitItemBlobList(response, paths, blobs, taken)
	} else {
		parts = splitList(response, paths)
	}
	for _, part := range parts {
		if size := proto.Size(part); size > MaxMessageBytes {
			return s.encodeError(ctx, m, fmt.Errorf("a list stream message of %d bytes exceeds the %d byte message limit",
				size, MaxMessageBytes))
		}
	}
	if err := stream.SetHeader(metadata.Pairs(pairs...)); err != nil {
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

func appendListParts(lists []protoreflect.List, part protoreflect.Message, paths [][]protoreflect.FieldDescriptor) error {
	if err := onlyLists(part, paths); err != nil {
		return err
	}
	carried := 0
	for index, path := range paths {
		if !pathPresent(part, path) {
			continue
		}
		items := listAt(part, path, false)
		if items.Len() == 0 {
			continue
		}
		if lists[index] == nil {
			return fmt.Errorf("%w: a part follows a response without the list's record", errListFraming)
		}
		for item := range items.Len() {
			lists[index].Append(items.Get(item))
		}
		carried += items.Len()
	}
	if carried == 0 {
		return fmt.Errorf("%w: a later message carries no part of the list", errListFraming)
	}
	return nil
}

func listReached(message protoreflect.Message, paths [][]protoreflect.FieldDescriptor, from int) (int, error) {
	reached := from
	for index, path := range paths {
		if !pathPresent(message, path) || listAt(message, path, false).Len() == 0 {
			continue
		}
		if index < from {
			return 0, fmt.Errorf("%w: a part returns to a list the stream already passed", errListFraming)
		}
		reached = index
	}
	return reached, nil
}

func onlyLists(message protoreflect.Message, paths [][]protoreflect.FieldDescriptor) error {
	var err error
	message.Range(func(populated protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		ends, below := through(paths, populated)
		switch {
		case ends:
		case len(below) > 0:
			err = onlyLists(value.Message(), below)
		default:
			err = fmt.Errorf("%w: a later message carries a field other than the list", errListFraming)
		}
		return err == nil
	})
	return err
}

func (c *Client) list(ctx context.Context, m *method, request, response proto.Message,
	open func(context.Context, ...grpc.CallOption) (grpc.ClientStream, error)) error {
	paths := listPathsOf(response.ProtoReflect().Descriptor())
	blobPaths := itemBlobPathsOf(paths)
	conn := c.conn
	if blobPaths != nil {
		conn = c.bulkConn
	}
	callCtx, evidence, err := c.prepare(ctx, m, request, conn, MaxMessageBytes)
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
	var blobs *itemBlobs
	var headerErr error
	if blobPaths != nil {
		if blobs, headerErr = newItemBlobs(header, blobPaths, c.maxBlobBytes); headerErr == nil {
			if err := blobs.checkBound(m); err != nil {
				return err
			}
		}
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
	if headerErr != nil {
		return c.responseError(m, headerErr)
	}
	err = receiveList(m, response, paths, declared, blobs, func(part proto.Message) error {
		return stream.RecvMsg(part)
	})
	var tooLarge storagev1.TooLargeError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &tooLarge):
		return err
	case isFramingError(err):
		return c.responseError(m, err)
	default:
		return decodeError(ctx, m, err, evidence)
	}
}

func isFramingError(err error) bool {
	return errors.Is(err, errListFraming) || errors.Is(err, errBlobFraming) || errors.Is(err, errBlobShort) ||
		errors.Is(err, errBlobDigest)
}

func receiveList(m *method, response proto.Message, paths [][]protoreflect.FieldDescriptor, declared int,
	blobs *itemBlobs, recv func(proto.Message) error) error {
	lists := make([]protoreflect.List, len(paths))
	for index, path := range paths {
		if pathPresent(response.ProtoReflect(), path) {
			lists[index] = listAt(response.ProtoReflect(), path, true)
		}
	}
	received := func() int {
		total := 0
		for _, list := range lists {
			if list != nil {
				total += list.Len()
			}
		}
		return total
	}
	reached, err := listReached(response.ProtoReflect(), paths, 0)
	if err != nil {
		return err
	}
	starts := make([]int, len(lists))
	if blobs != nil {
		if err := blobs.take(m, lists, starts); err != nil {
			return err
		}
	}
	for {
		if received() > declared {
			return fmt.Errorf("%w: the stream carries more items than it declared", errListFraming)
		}
		part := response.ProtoReflect().New()
		err := recv(part.Interface())
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if blobs != nil && blobs.pending() {
			if err := blobs.continueOpen(part, paths); err != nil {
				return err
			}
			continue
		}
		for index, list := range lists {
			if list != nil {
				starts[index] = list.Len()
			}
		}
		if reached, err = listReached(part, paths, reached); err != nil {
			return err
		}
		if err := appendListParts(lists, part, paths); err != nil {
			return err
		}
		if blobs != nil {
			if err := blobs.take(m, lists, starts); err != nil {
				return err
			}
		}
	}
	if blobs != nil && blobs.pending() {
		return errBlobShort
	}
	if received() != declared {
		return fmt.Errorf("%w: the stream carries %d items but declared %d", errListFraming, received(), declared)
	}
	return nil
}
