package wire_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

func TestSealedNativeSessionsCrossAsBlobs(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)

	ciphertext := bytes.Repeat([]byte{0xa5, 0x5a, 0x00}, wire.MaxMessageBytes/3+1)
	native := &storagev1.SealedNativeSession{
		Namespace: "n", SessionName: "s", SessionUID: "uid", RecordDigest: "record", DataDigest: "data",
		SourceOperationID: "op", RuntimeSessionGeneration: 3, MessageCount: 2, ThroughMessageID: "m2",
		Nonce: []byte("nonce"), Ciphertext: ciphertext,
	}
	basis := &storagev1.SessionTurnFinalizationBasis{
		Turn: storagev1.SessionTurn{ID: "turn"}, MessageCount: 2, LastMessageID: "m2", NativeSession: native,
	}
	provider.set("ReadSessionTurnFinalizationBasis", []any{basis}, nil)
	before := counter.messages.Load()
	got, err := client.ReadSessionTurnFinalizationBasis(t.Context(), "turn", "n", "s")
	require.NoError(t, err)
	require.Equal(t, basis, got, "the basis crosses whole, its native state included")
	require.Greater(t, counter.messages.Load()-before, int64(1), "a ciphertext over the message limit crosses in parts")

	provider.set("ReadSessionTurnFinalizationBasis", []any{&storagev1.SessionTurnFinalizationBasis{
		Turn: storagev1.SessionTurn{ID: "turn"},
	}}, nil)
	got, err = client.ReadSessionTurnFinalizationBasis(t.Context(), "turn", "n", "s")
	require.NoError(t, err)
	require.Nil(t, got.NativeSession, "a basis without native state crosses without it")

	provider.set("CommitSealedSessionTurnFinalization", []any{&storagev1.SessionTurn{ID: "turn"}}, nil)
	finalization := storagev1.SealedSessionTurnFinalization{
		Namespace: "n", SessionName: "s", FinalizationDigest: "final", NativeSessionDigest: "record",
		NativeSession: &storagev1.SealedNativeSessionFinalization{Record: *native, RequestDigest: "request"},
	}
	before = counter.inbound.Load()
	turn, err := client.CommitSealedSessionTurnFinalization(t.Context(), finalization)
	require.NoError(t, err)
	require.Equal(t, "turn", turn.ID)
	require.Greater(t, counter.inbound.Load()-before, int64(1), "the upload crosses in parts")
	calls := provider.callsTo("CommitSealedSessionTurnFinalization")
	require.Len(t, calls, 1)
	sent, ok := calls[0].args[0].(storagev1.SealedSessionTurnFinalization)
	require.True(t, ok)
	require.NotNil(t, sent.NativeSession)
	require.Equal(t, *native, sent.NativeSession.Record, "the provider receives the sealed record whole")
	require.Equal(t, "request", sent.NativeSession.RequestDigest)
}
