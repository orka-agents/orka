package wire

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func TestNestedListsSplitAndJoin(t *testing.T) {
	response := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{Namespace: "n", Name: "s", MessageCount: 3}}
	for index := range 3 {
		response.Session.Messages = append(response.Session.Messages,
			&storagepb.SessionMessage{Id: string(rune('a' + index)), Content: strings.Repeat("x", MaxListPartBytes/2)})
	}
	path := listPathOf(response.ProtoReflect().Descriptor())
	require.Len(t, path, 2, "the list is the session's messages")

	parts := splitList(response, path)
	require.Len(t, parts, 3)
	first := parts[0].(*storagepb.GetSessionResponse)
	require.Equal(t, "s", first.GetSession().GetName(), "the first part keeps the session's fields")
	require.Len(t, response.Session.Messages, 3, "splitting never changes the response")

	joined := proto.Clone(first).(*storagepb.GetSessionResponse)
	list := listAt(joined.ProtoReflect(), path, true)
	for _, part := range parts[1:] {
		require.Empty(t, part.(*storagepb.GetSessionResponse).GetSession().GetName(), "a later part carries only the list")
		require.NoError(t, appendListPart(list, part.ProtoReflect(), path))
	}
	require.True(t, proto.Equal(response, joined), "the parts rebuild the response")

	stray := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{Name: "other",
		Messages: []*storagepb.SessionMessage{{Id: "z"}}}}
	require.ErrorIs(t, appendListPart(list, stray.ProtoReflect(), path), errListFraming,
		"a later part that carries another session field is refused")
	empty := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{}}
	require.ErrorIs(t, appendListPart(list, empty.ProtoReflect(), path), errListFraming,
		"a later part with no item is refused")
	sibling := &storagepb.GetSessionResponse{}
	require.ErrorIs(t, appendListPart(list, sibling.ProtoReflect(), path), errListFraming,
		"a later part without the path is refused")
}

func TestNestedListsKeepAnAbsentRecordAbsent(t *testing.T) {
	response := &storagepb.GetSessionResponse{}
	path := listPathOf(response.ProtoReflect().Descriptor())
	parts := splitList(response, path)
	require.Len(t, parts, 1)
	require.Nil(t, parts[0].(*storagepb.GetSessionResponse).Session, "an absent session stays absent")
	require.False(t, pathPresent(parts[0].ProtoReflect(), path))
}
