package wire_test

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func sealedSnapshotPage(sizes ...int) *storagev1.SealedAgentExecutionSnapshotPage {
	page := &storagev1.SealedAgentExecutionSnapshotPage{NextCursor: "next"}
	created := time.Unix(1_700_000_000, 5).UTC()
	for index, size := range sizes {
		page.Snapshots = append(page.Snapshots, storagev1.SealedAgentExecutionSnapshot{
			Key:           storagev1.AgentExecutionSnapshotKey{TaskUID: fmt.Sprintf("task-%02d", index), Digest: "sha256:" + strconv.Itoa(index)},
			SchemaVersion: 1, Nonce: []byte("nonce-" + strconv.Itoa(index)), Ciphertext: pattern(size), CreatedAt: created,
		})
	}
	return page
}

func requireSameSnapshotPage(t *testing.T, want, got *storagev1.SealedAgentExecutionSnapshotPage) {
	t.Helper()
	require.NotNil(t, got)
	require.Equal(t, want.NextCursor, got.NextCursor)
	require.Len(t, got.Snapshots, len(want.Snapshots))
	for index := range want.Snapshots {
		wantRecord, gotRecord := want.Snapshots[index], got.Snapshots[index]
		require.True(t, bytes.Equal(wantRecord.Ciphertext, gotRecord.Ciphertext), "item %d's ciphertext crosses whole", index)
		wantRecord.Ciphertext, gotRecord.Ciphertext = nil, nil
		require.Equal(t, wantRecord, gotRecord, "item %d", index)
	}
}

func TestListItemsCarryTheirBlobs(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)

	page := sealedSnapshotPage(0, 5, wire.MaxChunkBytes, 7, wire.MaxChunkBytes+1, 0, 3*wire.MaxChunkBytes+7, 300, 400)
	provider.set("ListSealedAgentExecutionSnapshots", []any{page}, nil)
	got, err := client.ListSealedAgentExecutionSnapshots(t.Context(), "cursor-1", 9)
	require.NoError(t, err)
	requireSameSnapshotPage(t, page, got)
	calls := provider.callsTo("ListSealedAgentExecutionSnapshots")
	require.Len(t, calls, 1)
	require.Equal(t, []any{"cursor-1", 9}, calls[0].args)
	require.LessOrEqual(t, counter.largest.Load(), int64(wire.MaxChunkBytes+1024), "no message carries more than a chunk of blobs")

	small := sealedSnapshotPage(0, 10, 20, 0, 30)
	provider.set("ListSealedAgentExecutionSnapshots", []any{small}, nil)
	before := counter.messages.Load()
	got, err = client.ListSealedAgentExecutionSnapshots(t.Context(), "", 5)
	require.NoError(t, err)
	requireSameSnapshotPage(t, small, got)
	require.Equal(t, int64(1), counter.messages.Load()-before, "small items share one message")

	for _, empty := range []*storagev1.SealedAgentExecutionSnapshotPage{{}, nil} {
		provider.set("ListSealedAgentExecutionSnapshots", []any{empty}, nil)
		got, err = client.ListSealedAgentExecutionSnapshots(t.Context(), "", 5)
		require.NoError(t, err)
		if empty == nil {
			require.Nil(t, got, "a nil page crosses as nil")
			continue
		}
		require.NotNil(t, got)
		require.Empty(t, got.Snapshots)
	}
}

type pagedNativeSessions struct {
	*recordingProvider
	records []storagev1.SealedNativeSession
}

func (p pagedNativeSessions) ListSealedNativeSessions(_ context.Context, cursor string, limit int) (*storagev1.SealedNativeSessionPage, error) {
	start := 0
	if cursor != "" {
		parsed, err := strconv.Atoi(cursor)
		if err != nil {
			return nil, storagev1.ValidationErrorf("invalid cursor")
		}
		start = parsed
	}
	end := min(start+limit, len(p.records))
	page := &storagev1.SealedNativeSessionPage{Sessions: p.records[start:end]}
	if end < len(p.records) {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func sealedNativeSession(name string, size int) storagev1.SealedNativeSession {
	return storagev1.SealedNativeSession{
		Namespace: "n", SessionName: name, SessionUID: "uid-" + name, RecordDigest: "record-" + name, DataDigest: "data-" + name,
		SourceOperationID: "op-" + name, RuntimeSessionGeneration: 2, MessageCount: 1, ThroughMessageID: "m1",
		Nonce: []byte("nonce-" + name), Ciphertext: pattern(size),
	}
}

func TestListItemBlobsPageByCursor(t *testing.T) {
	provider := pagedNativeSessions{recordingProvider: newRecordingProvider()}
	for index, size := range []int{2*wire.MaxChunkBytes + 1, 0, 10, wire.MaxChunkBytes, 7} {
		provider.records = append(provider.records, sealedNativeSession("s"+strconv.Itoa(index), size))
	}
	server, err := wire.NewServer(wire.ServerConfig{State: provider})
	require.NoError(t, err)
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server)), boundConfig)

	var listed []storagev1.SealedNativeSession
	cursor := ""
	for pages := 0; ; pages++ {
		require.Less(t, pages, 3, "listing did not finish")
		page, err := client.ListSealedNativeSessions(t.Context(), cursor, 2)
		require.NoError(t, err)
		require.LessOrEqual(t, len(page.Sessions), 2)
		listed = append(listed, page.Sessions...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, listed, len(provider.records))
	for index, record := range provider.records {
		require.True(t, bytes.Equal(record.Ciphertext, listed[index].Ciphertext), "record %d's ciphertext crosses whole", index)
		record.Ciphertext, listed[index].Ciphertext = nil, nil
		require.Equal(t, record, listed[index])
	}

	_, err = client.ListSealedNativeSessions(t.Context(), "not a cursor", 2)
	require.ErrorIs(t, err, storagev1.ErrValidation)
}

func TestListedNativeSessionsHaveTheirOwnBound(t *testing.T) {
	provider := newRecordingProvider()
	client := wire.NewClient(
		dialInsecure(t, serveInsecureWith(t, mustServer(t, wire.ServerConfig{State: provider, MaxBlobBytes: storagev1.MaxResultBytes}))),
		boundConfig)
	page := &storagev1.SealedNativeSessionPage{Sessions: []storagev1.SealedNativeSession{
		sealedNativeSession("before", 3), sealedNativeSession("bound", storagev1.MaxSealedNativeSessionBytes), sealedNativeSession("after", 0),
	}}
	provider.set("ListSealedNativeSessions", []any{page}, nil)
	got, err := client.ListSealedNativeSessions(t.Context(), "", 3)
	require.NoError(t, err)
	require.Len(t, got.Sessions, 3)
	for index := range page.Sessions {
		require.True(t, bytes.Equal(page.Sessions[index].Ciphertext, got.Sessions[index].Ciphertext), "item %d crosses whole", index)
	}

	small := wire.NewClient(dialInsecure(t, serveInsecureWith(t, mustServer(t, wire.ServerConfig{State: provider}))),
		wire.ClientConfig{Dataset: testDataset, MaxBlobBytes: wire.MaxChunkBytes})
	provider.set("ListSealedAgentExecutionSnapshots", []any{sealedSnapshotPage(1, wire.MaxChunkBytes+1)}, nil)
	_, err = small.ListSealedAgentExecutionSnapshots(t.Context(), "", 2)
	var tooLarge storagev1.TooLargeError
	require.ErrorAs(t, err, &tooLarge, "another item's blob keeps the client's general limit")
	require.EqualValues(t, wire.MaxChunkBytes, tooLarge.Limit)
}

func mustServer(t *testing.T, config wire.ServerConfig) *wire.Server {
	t.Helper()
	server, err := wire.NewServer(config)
	require.NoError(t, err)
	return server
}

type rawSealedSessions struct {
	storagepb.UnimplementedSessionsServer
	serve func(grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error
}

func (s rawSealedSessions) ListSealedNativeSessions(_ *storagepb.ListSealedNativeSessionsRequest,
	stream grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error {
	return s.serve(stream)
}

func rawSealedClient(t *testing.T, header metadata.MD,
	serve func(grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error) *wire.Client {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	storagepb.RegisterSessionsServer(server, rawSealedSessions{serve: func(stream grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error {
		if err := stream.SendHeader(header); err != nil {
			return err
		}
		return serve(stream)
	}})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return wire.NewClient(dialInsecure(t, listener.Addr().String()), boundConfig)
}

func itemBlobHeader(count int, blobs ...[]byte) metadata.MD {
	header := listHeader(strconv.Itoa(count))
	for _, data := range blobs {
		header.Append(wire.HeaderBlobSize, strconv.Itoa(len(data)))
		header.Append(wire.HeaderBlobSHA256, hex.EncodeToString(digestOf(data)))
	}
	return header
}

func sealedItems(items ...*storagepb.SealedNativeSession) *storagepb.ListSealedNativeSessionsResponse {
	return &storagepb.ListSealedNativeSessionsResponse{Page: &storagepb.SealedNativeSessionPage{Sessions: items}}
}

func itemPart(data []byte) *storagepb.ListSealedNativeSessionsResponse {
	return sealedItems(&storagepb.SealedNativeSession{Ciphertext: data})
}

func wireSealed(name string, ciphertext []byte) *storagepb.SealedNativeSession {
	return &storagepb.SealedNativeSession{Namespace: "n", SessionName: name, Nonce: []byte("nonce"), Ciphertext: ciphertext}
}

func TestListItemBlobsOverTheBoundAreRefusedBeforeReading(t *testing.T) {
	header := itemBlobHeader(2, nil, nil)
	header.Set(wire.HeaderBlobSize, "3", strconv.Itoa(storagev1.MaxSealedNativeSessionBytes+1))
	client := rawSealedClient(t, header, func(stream grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error {
		<-stream.Context().Done()
		return nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err := client.ListSealedNativeSessions(ctx, "", 2)
	var tooLarge storagev1.TooLargeError
	require.ErrorAs(t, err, &tooLarge)
	require.EqualValues(t, storagev1.MaxSealedNativeSessionBytes, tooLarge.Limit)
	require.EqualValues(t, storagev1.MaxSealedNativeSessionBytes+1, tooLarge.Size)
	require.NoError(t, ctx.Err(), "the client refuses without waiting for an item")
}

func TestListItemBlobsFailClosed(t *testing.T) {
	head, tail := pattern(wire.MaxChunkBytes), []byte("tail")
	whole := append(append([]byte(nil), head...), tail...)
	wrongDigest := itemBlobHeader(1, whole)
	wrongDigest.Set(wire.HeaderBlobSHA256, hex.EncodeToString(digestOf(head)))
	for _, tc := range []struct {
		name   string
		header metadata.MD
		parts  []*storagepb.ListSealedNativeSessionsResponse
		end    error
		want   error
	}{
		{"digest mismatch", wrongDigest, []*storagepb.ListSealedNativeSessionsResponse{
			sealedItems(wireSealed("a", head)), itemPart(tail)}, nil, storagev1.ErrIncompatible},
		{"cut mid-item", itemBlobHeader(1, whole), []*storagepb.ListSealedNativeSessionsResponse{sealedItems(wireSealed("a", head))},
			status.Error(codes.Unavailable, "connection lost"), storagev1.ErrUnavailable},
		{"ends mid-item", itemBlobHeader(1, whole), []*storagepb.ListSealedNativeSessionsResponse{sealedItems(wireSealed("a", head))},
			nil, storagev1.ErrIncompatible},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := rawSealedClient(t, tc.header, func(stream grpc.ServerStreamingServer[storagepb.ListSealedNativeSessionsResponse]) error {
				for _, part := range tc.parts {
					if err := stream.Send(part); err != nil {
						return err
					}
				}
				return tc.end
			})
			got, err := client.ListSealedNativeSessions(t.Context(), "", 2)
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, "a read never has an unknown outcome")
			require.Nil(t, got, "no partial list")
		})
	}
}
