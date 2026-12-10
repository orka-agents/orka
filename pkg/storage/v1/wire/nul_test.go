package wire_test

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func TestClientRefusesU0000WithoutSending(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, serveBoth(provider))

	err := client.SendMessage(t.Context(), &storagev1.Message{Namespace: "n", FromTask: "t", Content: "a\x00b"})
	require.ErrorIs(t, err, storagev1.ErrValidation)
	require.ErrorContains(t, err, "orka.storage.v1.Message.content contains U+0000")
	require.False(t, errors.Is(err, storagev1.ErrOutcomeUnknown), "a refused request was not sent")

	_, err = client.ListUnreadMessages(t.Context(), "n", "t\x00", "p", 0)
	require.ErrorIs(t, err, storagev1.ErrValidation)
	require.ErrorContains(t, err, "U+0000")

	require.Empty(t, provider.callsTo("SendMessage"), "nothing reached the server")
	require.Empty(t, provider.callsTo("ListUnreadMessages"))
}

func TestServerRefusesU0000FromARawStub(t *testing.T) {
	provider := newRecordingProvider()
	conn := wiretest.Dial(t, serveBoth(provider))

	plans := storagepb.NewResultsClient(conn)
	_, err := plans.GetPlan(contractContext(t.Context()), &storagepb.GetPlanRequest{Namespace: "n\x00", TaskName: "t"})
	_, reason := reasonOf(t, err)
	require.Equal(t, wire.ReasonValidation, reason)
	require.ErrorContains(t, err, "U+0000")

	artifacts := storagepb.NewArtifactsClient(conn)
	stream, err := artifacts.ListArtifacts(contractContext(t.Context()), &storagepb.ListArtifactsRequest{
		Owner: &storagepb.ArtifactOwner{Namespace: "n", TaskName: "t\x00"},
	})
	require.NoError(t, err)
	_, err = stream.Recv()
	require.False(t, errors.Is(err, io.EOF))
	_, reason = reasonOf(t, err)
	require.Equal(t, wire.ReasonValidation, reason)

	fence, err := proto.Marshal(&storagepb.TaskDataFence{Namespace: "n", TaskName: "t\x00", Generation: 1})
	require.NoError(t, err)
	ctx := metadata.AppendToOutgoingContext(contractContext(t.Context()), wire.HeaderTaskDataFence, string(fence))
	_, err = plans.GetPlan(ctx, &storagepb.GetPlanRequest{Namespace: "n", TaskName: "t"})
	_, reason = reasonOf(t, err)
	require.Equal(t, wire.ReasonValidation, reason)

	require.Empty(t, provider.callsTo("GetPlan"))
	require.Empty(t, provider.callsTo("ListArtifacts"))
}

func TestResponsesCarryStoredU0000(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, serveBoth(provider))

	provider.set("ListUnreadMessages", []any{[]storagev1.Message{{Namespace: "n", Content: "a\x00b"}}}, nil)
	messages, err := client.ListUnreadMessages(t.Context(), "n", "t", "p", 0)
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Equal(t, "a\x00b", messages[0].Content)
}
