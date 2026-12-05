package storageclient_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

func TestClientReplacesU0000InFreeText(t *testing.T) {
	client := newEmbeddedClient(t)
	ctx := t.Context()

	require.NoError(t, client.CreateSession(ctx, &store.SessionRecord{Namespace: "tenant", Name: "session", SessionType: "task"}))
	metadata := map[string]string{"path": "bin\x00ary"}
	transcript := []store.SessionMessage{
		{ID: "m1", Role: "tool", Name: "file\x00read", Content: "\x7fELF\x00\x00", Metadata: metadata},
	}
	require.NoError(t, client.AppendMessages(ctx, "tenant", "session", transcript))
	require.Equal(t, "\x7fELF\x00\x00", transcript[0].Content, "the caller's transcript is unchanged")
	require.Equal(t, "bin\x00ary", metadata["path"], "the caller's metadata is unchanged")
	stored, err := client.LoadTranscript(ctx, "tenant", "session", 0)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, "\x7fELF��", stored[0].Content)
	require.Equal(t, map[string]string{"path": "bin�ary"}, stored[0].Metadata)
	require.Equal(t, "file\x00read", stored[0].Name, "an identifier keeps U+0000")

	sent := &store.Message{Namespace: "tenant", FromTask: "writer", ToTask: "reader", ParentTask: "parent", Content: "a\x00b"}
	require.NoError(t, client.SendMessage(ctx, sent))
	require.Equal(t, "a�b", sent.Content, "the stored content is written back")
	inbox, err := client.ListUnreadMessages(ctx, "tenant", "reader", "parent", 0)
	require.NoError(t, err)
	require.Len(t, inbox, 1)
	require.Equal(t, "a�b", inbox[0].Content)

	memory := &store.Memory{Namespace: "tenant", Content: "a\x00b"}
	require.NoError(t, client.CreateMemory(ctx, memory))
	got, err := client.GetMemory(ctx, "tenant", memory.ID)
	require.NoError(t, err)
	require.Equal(t, "a�b", got.Content)

	proposal := &store.MemoryProposal{Namespace: "tenant", Title: "t\x00itle", Content: "c\x00ontent"}
	require.NoError(t, client.CreateMemoryProposal(ctx, proposal))
	gotProposal, err := client.GetMemoryProposal(ctx, "tenant", proposal.ID)
	require.NoError(t, err)
	require.Equal(t, "t�itle", gotProposal.Title)
	require.Equal(t, "c�ontent", gotProposal.Content)

	event, err := client.AppendExecutionEvent(ctx, &store.ExecutionEvent{
		Namespace: "tenant", StreamType: store.ExecutionEventStreamTypeTask, StreamID: "task", TaskName: "task",
		Type: events.ExecutionEventTypeModelMessage, Summary: "s\x00ummary", ContentText: "t\x00ext",
	})
	require.NoError(t, err)
	require.Equal(t, "s�ummary", event.Summary)
	require.Equal(t, "t�ext", event.ContentText)
}
