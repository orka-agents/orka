package wire

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"strings"

	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func itemBlobPathsOf(paths [][]protoreflect.FieldDescriptor) [][]protoreflect.FieldDescriptor {
	var blobs [][]protoreflect.FieldDescriptor
	for index, path := range paths {
		if blob := blobPathOf(path[len(path)-1].Message()); blob != nil {
			if blobs == nil {
				blobs = make([][]protoreflect.FieldDescriptor, len(paths))
			}
			blobs[index] = blob
		}
	}
	return blobs
}

func takeItemBlobs(message protoreflect.Message, paths, blobs [][]protoreflect.FieldDescriptor) [][][]byte {
	taken := make([][][]byte, len(paths))
	for index, path := range paths {
		items := listAt(message, path, false)
		taken[index] = make([][]byte, items.Len())
		if blobs[index] == nil {
			continue
		}
		for item := range items.Len() {
			taken[index][item] = takeBlob(items.Get(item).Message(), blobs[index])
		}
	}
	return taken
}

func itemBlobPairs(taken [][][]byte) []string {
	var pairs []string
	for _, list := range taken {
		for _, data := range list {
			pairs = append(pairs, describeBlob(data).pairs()...)
		}
	}
	return pairs
}

func splitItemBlobList(response proto.Message, paths, blobs [][]protoreflect.FieldDescriptor, taken [][][]byte) []proto.Message {
	current := shallowWithout(response.ProtoReflect(), paths)
	parts := []proto.Message{current.Interface()}
	size, carried, closed := 0, 0, false
	for index, path := range paths {
		items := listAt(response.ProtoReflect(), path, false)
		field := path[len(path)-1]
		var part protoreflect.List
		for position := range items.Len() {
			item, data := items.Get(position).Message(), taken[index][position]
			itemSize := protowire.SizeTag(field.Number()) + protowire.SizeBytes(proto.Size(item.Interface())+len(data))
			if closed || (size > 0 && (size+itemSize > MaxListPartBytes || carried+len(data) > MaxChunkBytes)) {
				current = response.ProtoReflect().New()
				parts = append(parts, current.Interface())
				part, size, carried, closed = nil, 0, 0, false
			}
			if part == nil {
				part = listAt(current, path, true)
			}
			head := data[:min(len(data), MaxChunkBytes-carried)]
			if blobs[index] != nil {
				setBlob(item, blobs[index], head)
			}
			part.Append(protoreflect.ValueOfMessage(item))
			size, carried = size+itemSize, carried+len(head)
			for rest := data[len(head):]; len(rest) > 0; rest = rest[min(len(rest), MaxChunkBytes):] {
				next := response.ProtoReflect().New()
				continued := listAt(next, path, true)
				element := continued.NewElement()
				setBlob(element.Message(), blobs[index], rest[:min(len(rest), MaxChunkBytes)])
				continued.Append(element)
				parts = append(parts, next.Interface())
				closed = true
			}
		}
	}
	return parts
}

func headerValues(header metadata.MD, key string) []string {
	var values []string
	for _, value := range header.Get(key) {
		for item := range strings.SplitSeq(value, ",") {
			values = append(values, strings.TrimSpace(item))
		}
	}
	return values
}

type itemBlobs struct {
	paths    [][]protoreflect.FieldDescriptor
	declared []blobHeader
	general  int64
	next     int
	open     protoreflect.Message
	openList int
	expected blobHeader
	data     []byte
}

func newItemBlobs(header metadata.MD, paths [][]protoreflect.FieldDescriptor, general int64) (*itemBlobs, error) {
	count, err := parseListCount(header)
	if err != nil {
		return nil, err
	}
	sizes, digests := headerValues(header, HeaderBlobSize), headerValues(header, HeaderBlobSHA256)
	if len(sizes) != count || len(digests) != count {
		return nil, fmt.Errorf("%w: the stream must declare a blob size and digest for each item", errBlobFraming)
	}
	blobs := &itemBlobs{paths: paths, declared: make([]blobHeader, count), general: general}
	for index := range blobs.declared {
		if blobs.declared[index], err = parseBlobValues(sizes[index], digests[index]); err != nil {
			return nil, err
		}
	}
	return blobs, nil
}

func (b *itemBlobs) limit(list int) int64 {
	if b.paths[list] == nil {
		return 0
	}
	return blobBound(b.paths[list], b.general)
}

func (b *itemBlobs) checkBound(m *method) error {
	largest := int64(0)
	for list := range b.paths {
		largest = max(largest, b.limit(list))
	}
	for index, declared := range b.declared {
		if declared.size > largest {
			return tooLargeItemBlob(m, index, declared.size, largest)
		}
	}
	return nil
}

func tooLargeItemBlob(m *method, position int, size, limit int64) error {
	return storagev1.TooLargeError{What: fmt.Sprintf("%s response item %d blob", m.name, position), Size: size, Limit: limit}
}

func (b *itemBlobs) pending() bool {
	return b.open != nil
}

func (b *itemBlobs) take(m *method, lists []protoreflect.List, starts []int) error {
	lastList, lastPosition := -1, -1
	for list, items := range lists {
		if items != nil && items.Len() > starts[list] {
			lastList, lastPosition = list, items.Len()-1
		}
	}
	carried := 0
	for list, items := range lists {
		if items == nil {
			continue
		}
		for position := starts[list]; position < items.Len(); position++ {
			if b.next >= len(b.declared) {
				return fmt.Errorf("%w: the stream carries more items than it declared", errListFraming)
			}
			declared, index := b.declared[b.next], b.next
			b.next++
			if b.paths[list] == nil {
				if declared.size != 0 || !bytes.Equal(declared.digest, emptyDigest[:]) {
					return fmt.Errorf("%w: item %d declares a blob its list does not carry", errBlobFraming, index)
				}
				continue
			}
			if limit := b.limit(list); declared.size > limit {
				return tooLargeItemBlob(m, index, declared.size, limit)
			}
			item := items.Get(position).Message()
			part := takeBlob(item, b.paths[list])
			carried += len(part)
			switch {
			case carried > MaxChunkBytes:
				return fmt.Errorf("%w: a message carries more than %d bytes of blobs", errBlobFraming, MaxChunkBytes)
			case int64(len(part)) > declared.size:
				return fmt.Errorf("%w: item %d carries more than its declared size", errBlobFraming, index)
			case int64(len(part)) == declared.size:
				if err := restoreItemBlob(item, b.paths[list], part, declared); err != nil {
					return err
				}
			case list != lastList || position != lastPosition:
				return fmt.Errorf("%w: item %d carries part of its blob but is not its message's last", errBlobFraming, index)
			default:
				b.open, b.openList, b.expected = item, list, declared
				b.data = append(make([]byte, 0, min(declared.size, int64(4*MaxChunkBytes))), part...)
			}
		}
	}
	return nil
}

var emptyDigest = sha256.Sum256(nil)

func (b *itemBlobs) continueOpen(message protoreflect.Message, paths [][]protoreflect.FieldDescriptor) error {
	if err := onlyLists(message, paths); err != nil {
		return err
	}
	var carried protoreflect.Message
	for list, path := range paths {
		if !pathPresent(message, path) {
			continue
		}
		items := listAt(message, path, false)
		if items.Len() == 0 {
			continue
		}
		if list != b.openList || items.Len() != 1 || carried != nil {
			return fmt.Errorf("%w: a message that continues an item's blob carries another item", errBlobFraming)
		}
		carried = items.Get(0).Message()
	}
	if carried == nil {
		return fmt.Errorf("%w: a later message carries no part of the blob", errBlobFraming)
	}
	part, err := blobPart(carried, b.paths[b.openList])
	if err != nil {
		return err
	}
	switch {
	case len(part) > MaxChunkBytes:
		return fmt.Errorf("%w: a message carries more than %d bytes of the blob", errBlobFraming, MaxChunkBytes)
	case int64(len(b.data))+int64(len(part)) > b.expected.size:
		return fmt.Errorf("%w: an item carries more than its declared size", errBlobFraming)
	}
	b.data = append(b.data, part...)
	if int64(len(b.data)) < b.expected.size {
		return nil
	}
	item, data := b.open, b.data
	b.open, b.data = nil, nil
	return restoreItemBlob(item, b.paths[b.openList], data, b.expected)
}

func restoreItemBlob(item protoreflect.Message, path []protoreflect.FieldDescriptor, data []byte, declared blobHeader) error {
	if sum := sha256.Sum256(data); !bytes.Equal(sum[:], declared.digest) {
		return errBlobDigest
	}
	return restoreBlob(item, path, data)
}
