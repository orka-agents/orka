package wire

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func TestNestedListsRefuseAnotherRecordField(t *testing.T) {
	response := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{Namespace: "n", Name: "s", MessageCount: 3}}
	paths := listPathsOf(response.ProtoReflect().Descriptor())
	lists := []protoreflect.List{listAt(response.ProtoReflect(), paths[0], true)}

	stray := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{Name: "other",
		Messages: []*storagepb.SessionMessage{{Id: "z"}}}}
	require.ErrorIs(t, appendListParts(lists, stray.ProtoReflect(), paths), errListFraming,
		"a later part that carries another session field is refused")
}

func TestNestedListsKeepAnAbsentRecordAbsent(t *testing.T) {
	response := &storagepb.GetSessionResponse{}
	paths := listPathsOf(response.ProtoReflect().Descriptor())
	parts := splitList(response, paths)
	require.Len(t, parts, 1)
	require.Nil(t, parts[0].(*storagepb.GetSessionResponse).Session, "an absent session stays absent")
	require.False(t, pathPresent(parts[0].ProtoReflect(), paths[0]))
}
