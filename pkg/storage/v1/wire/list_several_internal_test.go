package wire

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func severalLists(t *testing.T) protoreflect.MessageDescriptor {
	t.Helper()
	listed := &descriptorpb.FieldOptions{}
	proto.SetExtension(listed, storagepb.E_List, true)
	scalar := func(name string, number int32) *descriptorpb.FieldDescriptorProto {
		return &descriptorpb.FieldDescriptorProto{Name: new(name), Number: new(number),
			Type: descriptorpb.FieldDescriptorProto_TYPE_STRING.Enum(), Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
	}
	nested := func(name string, number int32, typeName string, list bool) *descriptorpb.FieldDescriptorProto {
		field := &descriptorpb.FieldDescriptorProto{Name: new(name), Number: new(number),
			Type: descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum(), TypeName: new(".listtest." + typeName),
			Label: descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()}
		if list {
			field.Label, field.Options = descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum(), listed
		}
		return field
	}
	file, err := protodesc.NewFile(&descriptorpb.FileDescriptorProto{
		Name: new("listtest.proto"), Package: new("listtest"), Syntax: new("proto3"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: new("Item"), Field: []*descriptorpb.FieldDescriptorProto{scalar("name", 1)}},
			{Name: new("Report"), Field: []*descriptorpb.FieldDescriptorProto{
				scalar("title", 1), nested("firsts", 2, "Item", true), nested("seconds", 3, "Item", true)}},
			{Name: new("Response"), Field: []*descriptorpb.FieldDescriptorProto{
				nested("report", 1, "Report", false), nested("extra", 2, "Item", true), scalar("note", 3)}},
		},
	}, nil)
	require.NoError(t, err)
	return file.Messages().ByName("Response")
}

func fillList(message protoreflect.Message, path []protoreflect.FieldDescriptor, prefix string, count, pad int) {
	list := listAt(message, path, true)
	for index := range count {
		item := list.NewElement()
		item.Message().Set(item.Message().Descriptor().Fields().ByName("name"),
			protoreflect.ValueOfString(prefix+"-"+string(rune('a'+index))+strings.Repeat("x", pad)))
		list.Append(item)
	}
}

func TestSeveralListsSplitAndJoin(t *testing.T) {
	desc := severalLists(t)
	paths := listPathsOf(desc)
	names := make([]string, 0, len(paths))
	for _, path := range paths {
		parts := make([]string, 0, len(path))
		for _, field := range path {
			parts = append(parts, string(field.Name()))
		}
		names = append(names, strings.Join(parts, "."))
	}
	require.Equal(t, []string{"report.firsts", "report.seconds", "extra"}, names, "lists are found in field order")

	report, note := desc.Fields().ByName("report"), desc.Fields().ByName("note")
	response := dynamicpb.NewMessage(desc)
	response.Set(note, protoreflect.ValueOfString("kept"))
	response.Mutable(report).Message().Set(report.Message().Fields().ByName("title"), protoreflect.ValueOfString("title"))
	fillList(response, paths[0], "first", 3, MaxListPartBytes/2)
	fillList(response, paths[2], "extra", 2, 8)
	before := proto.Clone(response)

	parts := splitList(response, paths)
	require.Len(t, parts, 3, "each half-cap item fills a part; the small extras share the last one's part")
	require.True(t, proto.Equal(before, response), "splitting never changes the response")
	first := parts[0].ProtoReflect()
	require.Equal(t, "kept", first.Get(note).String(), "the first part keeps the other fields")
	last := parts[2].ProtoReflect()
	require.Equal(t, 1, listAt(last, paths[0], false).Len(), "the last part ends the firsts")
	require.Equal(t, 2, listAt(last, paths[2], false).Len(), "and starts the extras")

	joined := proto.Clone(parts[0]).ProtoReflect()
	lists := make([]protoreflect.List, len(paths))
	for index, path := range paths {
		if pathPresent(joined, path) {
			lists[index] = listAt(joined, path, true)
		}
	}
	for _, part := range parts[1:] {
		require.False(t, part.ProtoReflect().Has(note), "a later part carries only the lists")
		require.NoError(t, appendListParts(lists, part.ProtoReflect(), paths))
	}
	require.True(t, proto.Equal(response, joined.Interface()), "the parts rebuild the response")

	stray := dynamicpb.NewMessage(desc)
	fillList(stray, paths[2], "stray", 1, 0)
	stray.Set(note, protoreflect.ValueOfString("other"))
	require.ErrorIs(t, appendListParts(lists, stray, paths), errListFraming, "a later part that carries another field is refused")
	require.ErrorIs(t, appendListParts(lists, dynamicpb.NewMessage(desc), paths), errListFraming,
		"a later part with no item of any list is refused")

	without := make([]protoreflect.List, len(paths))
	without[2] = listAt(dynamicpb.NewMessage(desc), paths[2], true)
	extras := dynamicpb.NewMessage(desc)
	fillList(extras, paths[2], "extra", 1, 0)
	require.NoError(t, appendListParts(without, extras, paths))
	seconds := dynamicpb.NewMessage(desc)
	fillList(seconds, paths[1], "second", 1, 0)
	require.ErrorIs(t, appendListParts(without, seconds, paths), errListFraming,
		"a part of a list whose record the first message left out is refused")
}

func TestSeveralListsRefuseAReturnToAnEarlierList(t *testing.T) {
	desc := severalLists(t)
	paths := listPathsOf(desc)
	receive := func(first protoreflect.Message, later ...protoreflect.Message) error {
		return receiveList(nil, first.Interface(), paths, 1+len(later), nil, func(part proto.Message) error {
			if len(later) == 0 {
				return io.EOF
			}
			proto.Merge(part, later[0].Interface())
			later = later[1:]
			return nil
		})
	}
	message := func(list int, name string) protoreflect.Message {
		message := dynamicpb.NewMessage(desc)
		fillList(message, paths[list], name, 1, 0)
		return message
	}

	require.NoError(t, receive(message(0, "first"), message(1, "second")), "lists cross in field order")
	require.ErrorIs(t, receive(message(1, "second"), message(0, "first")), errListFraming,
		"a part that returns to a list the first message passed is refused")
	require.ErrorIs(t, receive(message(0, "first"), message(2, "extra"), message(1, "second")), errListFraming,
		"a part that returns to a list a later message passed is refused")
}
