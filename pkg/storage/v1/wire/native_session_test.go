package wire_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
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

func TestSealedNativeSessionsHaveTheirOwnBound(t *testing.T) {
	provider := newRecordingProvider()
	client := wire.NewClient(wiretest.Dial(t, wire.ServerConfig{State: provider, MaxBlobBytes: storagev1.MaxResultBytes}), boundConfig)

	native := storagev1.SealedNativeSession{
		Namespace: "n", SessionName: "s", SessionUID: "uid", RecordDigest: "record", DataDigest: "data",
		SourceOperationID: "op", RuntimeSessionGeneration: 1, Nonce: []byte("nonce"),
		Ciphertext: pattern(64<<20 + 1),
	}
	basis := &storagev1.SessionTurnFinalizationBasis{Turn: storagev1.SessionTurn{ID: "turn"}, NativeSession: &native}
	provider.set("ReadSessionTurnFinalizationBasis", []any{basis}, nil)
	got, err := client.ReadSessionTurnFinalizationBasis(t.Context(), "turn", "n", "s")
	require.NoError(t, err)
	require.NotNil(t, got.NativeSession)
	require.True(t, bytes.Equal(native.Ciphertext, got.NativeSession.Ciphertext), "a ciphertext over 64 MiB downloads whole")

	provider.set("CommitSealedSessionTurnFinalization", []any{&storagev1.SessionTurn{ID: "turn"}}, nil)
	finalization := storagev1.SealedSessionTurnFinalization{
		Namespace: "n", SessionName: "s", NativeSession: &storagev1.SealedNativeSessionFinalization{Record: native},
	}
	_, err = client.CommitSealedSessionTurnFinalization(t.Context(), finalization)
	require.NoError(t, err)
	calls := provider.callsTo("CommitSealedSessionTurnFinalization")
	require.Len(t, calls, 1)
	sent, ok := calls[0].args[0].(storagev1.SealedSessionTurnFinalization)
	require.True(t, ok)
	require.True(t, bytes.Equal(native.Ciphertext, sent.NativeSession.Record.Ciphertext), "a ciphertext over 64 MiB uploads whole")

	over := native
	over.Ciphertext = pattern(storagev1.MaxSealedNativeSessionBytes + 1)
	provider.set("ReadSessionTurnFinalizationBasis", []any{&storagev1.SessionTurnFinalizationBasis{NativeSession: &over}}, nil)
	_, err = client.ReadSessionTurnFinalizationBasis(t.Context(), "turn", "n", "s")
	var tooLarge storagev1.TooLargeError
	require.ErrorAs(t, err, &tooLarge, "the client refuses a download over the bound")
	require.EqualValues(t, storagev1.MaxSealedNativeSessionBytes, tooLarge.Limit)

	finalization.NativeSession.Record = over
	_, err = client.CommitSealedSessionTurnFinalization(t.Context(), finalization)
	require.ErrorAs(t, err, &tooLarge, "the client refuses an upload over the bound without sending it")
	require.EqualValues(t, storagev1.MaxSealedNativeSessionBytes, tooLarge.Limit)
	require.Len(t, provider.callsTo("CommitSealedSessionTurnFinalization"), 1)

	large := newRecordingProvider()
	conn := wiretest.Dial(t, wire.ServerConfig{State: large, MaxBlobBytes: 4 * storagev1.MaxSealedNativeSessionBytes})
	stream, err := storagepb.NewSessionsClient(conn).CommitSealedSessionTurnFinalization(
		uploadContext(t.Context(), storagev1.MaxSealedNativeSessionBytes+1, digestOf(nil)))
	require.NoError(t, err)
	_ = stream.Send(&storagepb.CommitSealedSessionTurnFinalizationRequest{})
	_, err = stream.CloseAndRecv()
	_, reason := reasonOf(t, err)
	require.Equal(t, wire.ReasonTooLarge, reason, "the server refuses an upload over the bound whatever its general limit")
	require.Empty(t, large.callsTo("CommitSealedSessionTurnFinalization"))
}
