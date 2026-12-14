package wire

import (
	"io"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

var itemBlobLists = sync.OnceValues(func() (protoreflect.MessageDescriptor, error) {
	listed, blob := &descriptorpb.FieldOptions{}, &descriptorpb.FieldOptions{}
	proto.SetExtension(listed, storagepb.E_List, true)
	proto.SetExtension(blob, storagepb.E_Blob, true)
	optional := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	scalar := func(name string, number int32, kind descriptorpb.FieldDescriptorProto_Type) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{Name: new(name), Number: new(number), Type: kind.Enum(), Label: optional}
	}
	nested := func(name string, number int32, typeName string, list bool) *descriptorpb.FieldDescriptorProto {
		field := &descriptorpb.FieldDescriptorProto{Name: new(name), Number: new(number),
			Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: new(".itemblobtest." + typeName), Label: optional}
		if list {
			field.Label, field.Options = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(), listed
		}
		return field
	}
	payload := scalar("payload", 1, descriptorpb.FieldDescriptorProto_TYPE_BYTES)
	payload.Options = blob
	str := descriptorpb.FieldDescriptorProto_TYPE_STRING
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: new("itemblobtest.proto"), Package: new("itemblobtest"), Syntax: new("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: new("Envelope"), Field: []*descriptorpb.FieldDescriptorProto{payload, scalar("kind", 2, str)}},
			{Name: new("Item"), Field: []*descriptorpb.FieldDescriptorProto{scalar("name", 1, str), nested("envelope", 2, "Envelope", false)}},
			{Name: new("Plain"), Field: []*descriptorpb.FieldDescriptorProto{scalar("name", 1, str)}},
			{Name: new("Report"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("title", 1, str), nested("firsts", 2, "Item", true), nested("seconds", 3, "Plain", true)}},
			{Name: new("Response"), Field: []*descriptorpb.FieldDescriptorProto{
				nested("report", 1, "Report", false), nested("extra", 2, "Item", true), scalar("note", 3, str)}},
		},
	}, nil)
	if err != nil {
		return nil, err
	}
	return file.Messages().ByName("Response"), nil
})

func itemBlobListsDesc(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()
	desc, err := itemBlobLists()
	require.NoError(t, err)
	return desc
}

func fillItems(message protoreflect.Message, path []protoreflect.FieldDescriptor, prefix string, sizes ...int) {
	list := listAt(message, path, true)
	for index, size := range sizes {
		item := list.NewElement().Message()
		fields := item.Descriptor().Fields()
		item.Set(fields.ByName("name"), protoreflect.ValueOfString(prefix+strconv.Itoa(index)))
		if envelope := fields.ByName("envelope"); envelope != nil && size >= 0 {
			inner := item.Mutable(envelope).Message()
			inner.Set(inner.Descriptor().Fields().ByName("kind"), protoreflect.ValueOfString("kind"))
			payload := make([]byte, size)
			for at := range payload {
				payload[at] = byte(index + at)
			}
			if size > 0 {
				inner.Set(inner.Descriptor().Fields().ByName("payload"), protoreflect.ValueOfBytes(payload))
			}
		}
		list.Append(protoreflect.ValueOfMessage(item))
	}
}

func replay(parts []proto.Message) func(proto.Message) error {
	next := 0
	return func(message proto.Message) error {
		if next == len(parts) {
			return io.EOF
		}
		proto.Merge(message, parts[next])
		next++
		return nil
	}
}

var testListMethod = &method{name: "ListTest"}

func TestItemBlobsCrossSeveralLists(t *testing.T) {
	desc := itemBlobListsDesc(t)
	paths := listPathsOf(desc)
	require.Len(t, paths, 3)
	blobs := itemBlobPathsOf(paths)
	require.NotNil(t, blobs[0], "the firsts carry a blob")
	require.Nil(t, blobs[1], "the seconds carry none")
	require.NotNil(t, blobs[2], "the extras carry a blob")

	response := dynamicpb.NewMessage(desc)
	response.Set(desc.Fields().ByName("note"), protoreflect.ValueOfString("kept"))
	fillItems(response, paths[0], "first", -1, 5, MaxChunkBytes+3, 10)
	fillItems(response, paths[1], "second", 0, 0, 0)
	fillItems(response, paths[2], "extra", 2*MaxChunkBytes, 0, 7)
	want := proto.Clone(response)

	taken := takeItemBlobs(response, paths, blobs)
	header := metadata.Pairs(append([]string{HeaderListCount, "10"}, itemBlobPairs(taken)...)...)
	require.Len(t, header.Get(HeaderBlobSize), 10, "every item of every list declares a blob")
	parts := splitItemBlobList(response, paths, blobs, taken)
	for index, part := range parts {
		carried := 0
		for list, path := range paths {
			if blobs[list] == nil || !pathPresent(part.ProtoReflect(), path) {
				continue
			}
			items := listAt(part.ProtoReflect(), path, false)
			for item := range items.Len() {
				if pathPresent(items.Get(item).Message(), blobs[list]) {
					envelope := items.Get(item).Message().Get(blobs[list][0]).Message()
					carried += len(envelope.Get(blobs[list][1]).Bytes())
				}
			}
		}
		require.LessOrEqual(t, carried, MaxChunkBytes, "part %d carries at most a chunk of blobs", index)
	}

	got := proto.Clone(parts[0])
	received, err := newItemBlobs(header, blobs, DefaultMaxBlobBytes)
	require.NoError(t, err)
	require.NoError(t, received.checkBound(testListMethod))
	require.NoError(t, receiveList(testListMethod, got, paths, 10, received, replay(parts[1:])))
	require.True(t, proto.Equal(want, got), "the parts rebuild the response")
}

func TestItemBlobsAcrossListsFailClosed(t *testing.T) {
	desc := itemBlobListsDesc(t)
	paths := listPathsOf(desc)
	blobs := itemBlobPathsOf(paths)
	response := dynamicpb.NewMessage(desc)
	fillItems(response, paths[0], "first", MaxChunkBytes+1)
	fillItems(response, paths[1], "second", 0)
	taken := takeItemBlobs(response, paths, blobs)
	header := metadata.Pairs(append([]string{HeaderListCount, "2"}, itemBlobPairs(taken)...)...)
	parts := splitItemBlobList(response, paths, blobs, taken)
	require.Len(t, parts, 3, "the first item's head, the rest of its blob, and the plain item")

	stray := dynamicpb.NewMessage(desc)
	fillItems(stray, paths[2], "extra", 1)
	for name, later := range map[string][]proto.Message{
		"another list continues the blob":   {stray},
		"the next item interrupts the blob": {parts[2]},
	} {
		received, err := newItemBlobs(header, blobs, DefaultMaxBlobBytes)
		require.NoError(t, err)
		err = receiveList(testListMethod, proto.Clone(parts[0]), paths, 2, received, replay(later))
		require.ErrorIs(t, err, errBlobFraming, name)
	}

	declaring := header.Copy()
	sizes := declaring.Get(HeaderBlobSize)
	declaring.Set(HeaderBlobSize, sizes[0], "1")
	received, err := newItemBlobs(declaring, blobs, DefaultMaxBlobBytes)
	require.NoError(t, err)
	err = receiveList(testListMethod, proto.Clone(parts[0]), paths, 2, received, replay(parts[1:]))
	require.ErrorIs(t, err, errBlobFraming, "a plain item declares no blob")
}

func extras(t *testing.T, payloads ...[]byte) proto.Message {
	t.Helper()
	desc := itemBlobListsDesc(t)
	response := dynamicpb.NewMessage(desc)
	list := listAt(response, listPathsOf(desc)[2], true)
	for index, payload := range payloads {
		item := list.NewElement().Message()
		item.Set(item.Descriptor().Fields().ByName("name"), protoreflect.ValueOfString("extra"+strconv.Itoa(index)))
		envelope := item.Mutable(item.Descriptor().Fields().ByName("envelope")).Message()
		if len(payload) > 0 {
			envelope.Set(envelope.Descriptor().Fields().ByName("payload"), protoreflect.ValueOfBytes(payload))
		}
		list.Append(protoreflect.ValueOfMessage(item))
	}
	return response
}

func continued(t *testing.T, data []byte) proto.Message {
	t.Helper()
	part := extras(t, data)
	item := listAt(part.ProtoReflect(), listPathsOf(itemBlobListsDesc(t))[2], false).Get(0).Message()
	item.Clear(item.Descriptor().Fields().ByName("name"))
	return part
}

func declare(blobs ...[]byte) metadata.MD {
	header := metadata.Pairs(HeaderListCount, strconv.Itoa(len(blobs)))
	for _, data := range blobs {
		header.Append(HeaderBlobSize, strconv.Itoa(len(data)))
		header.Append(HeaderBlobSHA256, describeBlob(data).pairs()[3])
	}
	return header
}

func TestItemBlobsFailClosed(t *testing.T) {
	desc := itemBlobListsDesc(t)
	paths, blobs := listPathsOf(desc), itemBlobPathsOf(listPathsOf(desc))
	head, tail := make([]byte, MaxChunkBytes), []byte("tail")
	whole := append(append([]byte(nil), head...), tail...)
	wrongDigest := declare([]byte("abc"))
	wrongDigest.Set(HeaderBlobSHA256, describeBlob([]byte("abd")).pairs()[3])
	wrongWhole := declare(whole)
	wrongWhole.Set(HeaderBlobSHA256, describeBlob(head).pairs()[3])
	withName := continued(t, tail)
	listAt(withName.ProtoReflect(), paths[2], false).Get(0).Message().Set(desc.Fields().ByName("extra").Message().Fields().ByName("name"),
		protoreflect.ValueOfString("other"))
	for _, tc := range []struct {
		name     string
		header   metadata.MD
		messages []proto.Message
		want     error
	}{
		{"digest mismatch", wrongDigest, []proto.Message{extras(t, []byte("abc"))}, errBlobDigest},
		{"digest mismatch across parts", wrongWhole, []proto.Message{extras(t, head), continued(t, tail)}, errBlobDigest},
		{"ends inside a blob", declare(whole), []proto.Message{extras(t, head)}, errBlobShort},
		{"more than declared", declare([]byte("abc")), []proto.Message{extras(t, []byte("abcd"))}, errBlobFraming},
		{"a partial item before the last", declare(whole, []byte("b")),
			[]proto.Message{extras(t, head, []byte("b")), continued(t, tail)}, errBlobFraming},
		{"a part with another field", declare(whole), []proto.Message{extras(t, head), withName}, errBlobFraming},
		{"a part with two items", declare(whole), []proto.Message{extras(t, head), extras(t, tail, tail)}, errBlobFraming},
		{"more than a chunk in one message", declare(whole), []proto.Message{extras(t, whole)}, errBlobFraming},
		{"more than a chunk across items", declare(head, []byte("x")), []proto.Message{extras(t, head, []byte("x"))}, errBlobFraming},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received, err := newItemBlobs(tc.header, blobs, DefaultMaxBlobBytes)
			require.NoError(t, err)
			first := proto.Clone(tc.messages[0])
			err = receiveList(testListMethod, first, paths, len(tc.header.Get(HeaderBlobSize)), received, replay(tc.messages[1:]))
			require.ErrorIs(t, err, tc.want)
		})
	}

	_, err := newItemBlobs(metadata.Pairs(HeaderListCount, "2", HeaderBlobSize, "1",
		HeaderBlobSHA256, describeBlob([]byte("a")).pairs()[3]), blobs, DefaultMaxBlobBytes)
	require.ErrorIs(t, err, errBlobFraming, "every item declares its blob")

	joined := declare([]byte("a"), whole)
	joined.Set(HeaderBlobSize, "1, "+strconv.Itoa(len(whole)))
	joined.Set(HeaderBlobSHA256, joined.Get(HeaderBlobSHA256)[0]+","+joined.Get(HeaderBlobSHA256)[1])
	received, err := newItemBlobs(joined, blobs, DefaultMaxBlobBytes)
	require.NoError(t, err, "sizes and digests an intermediary joined with commas still declare one per item")
	got := proto.Clone(extras(t, []byte("a")))
	require.NoError(t, receiveList(testListMethod, got, paths, 2, received, replay([]proto.Message{extras(t, head), continued(t, tail)})))
	items := listAt(got.ProtoReflect(), paths[2], false)
	require.Equal(t, 2, items.Len())
	for index, want := range [][]byte{[]byte("a"), whole} {
		envelope := items.Get(index).Message().Get(blobs[2][0]).Message()
		require.Equal(t, want, envelope.Get(blobs[2][1]).Bytes(), "item %d's blob", index)
	}
}

var sealedList = sync.OnceValues(func() (protoreflect.MessageDescriptor, error) {
	listed := &descriptorpb.FieldOptions{}
	proto.SetExtension(listed, storagepb.E_List, true)
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: new("sealedlisttest.proto"), Package: new("sealedlisttest"), Syntax: new("proto3"),
		Dependency: []string{storagepb.File_orka_storage_v1_sessions_proto.Path()},
		MessageType: []*descriptorpb.DescriptorProto{{Name: new("SealedList"), Field: []*descriptorpb.FieldDescriptorProto{{
			Name: new("sessions"), Number: new(int32(1)), Label: descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(),
			Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: new(".orka.storage.v1.SealedNativeSession"),
			Options: listed,
		}}}},
	}, protoregistry.GlobalFiles)
	if err != nil {
		return nil, err
	}
	return file.Messages().ByName("SealedList"), nil
})

func TestItemBlobsKeepTheirTypesBound(t *testing.T) {
	desc, err := sealedList()
	require.NoError(t, err)
	paths := listPathsOf(desc)
	blobs := itemBlobPathsOf(paths)
	response := dynamicpb.NewMessage(desc)
	list := listAt(response, paths[0], true)
	for _, size := range []int{3, storagev1.MaxSealedNativeSessionBytes} {
		item := list.NewElement().Message()
		item.Set(item.Descriptor().Fields().ByName("session_name"), protoreflect.ValueOfString(strconv.Itoa(size)))
		item.Set(item.Descriptor().Fields().ByName("ciphertext"), protoreflect.ValueOfBytes(make([]byte, size)))
		list.Append(protoreflect.ValueOfMessage(item))
	}
	want := proto.Clone(response)
	taken := takeItemBlobs(response, paths, blobs)
	header := metadata.Pairs(append([]string{HeaderListCount, "2"}, itemBlobPairs(taken)...)...)
	parts := splitItemBlobList(response, paths, blobs, taken)
	received, err := newItemBlobs(header, blobs, storagev1.MaxResultBytes)
	require.NoError(t, err)
	require.NoError(t, received.checkBound(testListMethod), "the contract's bound, not the general limit, applies")
	got := proto.Clone(parts[0])
	require.NoError(t, receiveList(testListMethod, got, paths, 2, received, replay(parts[1:])))
	require.True(t, proto.Equal(want, got), "a record at the bound crosses whole")

	over := metadata.Pairs(HeaderListCount, "1", HeaderBlobSize, strconv.Itoa(storagev1.MaxSealedNativeSessionBytes+1),
		HeaderBlobSHA256, describeBlob(nil).pairs()[3])
	received, err = newItemBlobs(over, blobs, 4*storagev1.MaxSealedNativeSessionBytes)
	require.NoError(t, err)
	var tooLarge storagev1.TooLargeError
	require.ErrorAs(t, received.checkBound(testListMethod), &tooLarge, "a larger general limit does not raise the bound")
	require.EqualValues(t, storagev1.MaxSealedNativeSessionBytes, tooLarge.Limit)

	generic := itemBlobPathsOf(listPathsOf(itemBlobListsDesc(t)))
	received, err = newItemBlobs(declare(make([]byte, MaxChunkBytes+1)), generic, MaxChunkBytes)
	require.NoError(t, err)
	require.ErrorAs(t, received.checkBound(testListMethod), &tooLarge)
	require.EqualValues(t, MaxChunkBytes, tooLarge.Limit, "another item's blob keeps the general limit")
}
