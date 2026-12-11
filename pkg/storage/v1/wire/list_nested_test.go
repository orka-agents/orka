package wire_test

import (
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func TestNestedListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)

	pad := strings.Repeat("x", 960)
	created := time.Unix(1_700_000_000, 0).UTC()
	session := &storagev1.SessionRecord{
		Namespace: "n", Name: "s", SessionType: "chat", ActiveTask: "t", ActiveTaskUID: "uid",
		MessageCount: 20_000, InputTokens: 7, OutputTokens: 9, CreatedAt: created, UpdatedAt: created,
	}
	for index := range 20_000 {
		session.Messages = append(session.Messages, storagev1.SessionMessage{
			ID: strconv.Itoa(index), Order: int64(index), Role: "user", Content: pad, Timestamp: created,
		})
	}
	provider.set("GetSession", []any{session}, nil)
	got, err := client.GetSession(t.Context(), "n", "s")
	require.NoError(t, err)
	require.Equal(t, session, got, "the session crosses whole, its messages in order")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"a transcript over the message limit crosses in several messages")

	provider.set("GetSession", []any{(*storagev1.SessionRecord)(nil)}, nil)
	got, err = client.GetSession(t.Context(), "n", "s")
	require.NoError(t, err)
	require.Nil(t, got, "a nil session crosses as nil, not as an empty record")
}

type rawSessions struct {
	storagepb.UnimplementedSessionsServer
	serve func(grpc.ServerStreamingServer[storagepb.GetSessionResponse]) error
}

func (s rawSessions) GetSession(_ *storagepb.GetSessionRequest, stream grpc.ServerStreamingServer[storagepb.GetSessionResponse]) error {
	return s.serve(stream)
}

func TestNestedListsWithoutTheirRecordFailClosed(t *testing.T) {
	part := &storagepb.GetSessionResponse{Session: &storagepb.SessionRecord{
		Messages: []*storagepb.SessionMessage{{Id: "a", Role: "user"}},
	}}
	for _, tc := range []struct {
		name  string
		count string
		parts []*storagepb.GetSessionResponse
	}{
		{"declares items", "1", []*storagepb.GetSessionResponse{{}}},
		{"a part follows", "0", []*storagepb.GetSessionResponse{{}, part}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			server := grpc.NewServer()
			storagepb.RegisterSessionsServer(server, rawSessions{serve: func(stream grpc.ServerStreamingServer[storagepb.GetSessionResponse]) error {
				if err := stream.SetHeader(listHeader(tc.count)); err != nil {
					return err
				}
				for _, message := range tc.parts {
					if err := stream.Send(message); err != nil {
						return err
					}
				}
				return nil
			}})
			go func() { _ = server.Serve(listener) }()
			t.Cleanup(server.Stop)
			client := wire.NewClient(dialInsecure(t, listener.Addr().String()), boundConfig)

			got, err := client.GetSession(t.Context(), "n", "s")
			require.ErrorIs(t, err, storagev1.ErrIncompatible)
			require.Nil(t, got)
		})
	}
}
