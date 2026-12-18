package wire_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func securityClient(t *testing.T, provider *recordingProvider) (*chunkCounter, *wire.Client) {
	t.Helper()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	return counter, wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)
}

func TestSecurityScanListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	reviewed := at.Add(time.Minute)
	slices := make([]storagev1.ReviewSlice, 20_000)
	for index := range slices {
		slices[index] = storagev1.ReviewSlice{SchemaVersion: 1, ID: "slice-" + strconv.Itoa(index), Namespace: "n",
			RepositoryScan: "scan", Source: "deterministic", Title: "title", Summary: pad, Kind: "api",
			OwnedFiles:        []storagev1.ReviewSliceFile{{Path: "api/handler.go", Reason: "entrypoint"}},
			ChangedLineRanges: []storagev1.ChangedLineRange{{Path: "api/handler.go", StartLine: 3, EndLine: 9}},
			Tags:              []string{"auth"}, Confidence: "high", Status: "pending", LastReviewedAt: &reviewed,
			CreatedAt: at, UpdatedAt: at}
	}
	provider.set("ListReviewSlices", []any{slices, "20000"}, nil)
	filter := storagev1.ReviewSliceFilter{Namespace: "n", RepositoryScan: "scan", Limit: 20_000, Cursor: "0"}
	got, next, err := client.ListReviewSlices(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, slices, got, "the slices cross whole and in order")
	require.Equal(t, "20000", next, "the next cursor crosses with the list")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"a list over the message limit crosses in several messages")
	require.LessOrEqual(t, counter.largest.Load(), int64(wire.MaxListPartBytes))
	calls := provider.callsTo("ListReviewSlices")
	require.Len(t, calls, 1)
	require.Equal(t, filter, calls[0].args[0])

	provider.set("ListReviewSlices", []any{[]storagev1.ReviewSlice(nil), ""}, nil)
	got, next, err = client.ListReviewSlices(t.Context(), filter)
	require.NoError(t, err)
	require.Empty(t, got, "an empty last page crosses as one message")
	require.Empty(t, next)
}

func TestSecurityScanRunListsStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	counter, client := securityClient(t, provider)

	pad := strings.Repeat("x", 960)
	at := time.Unix(1_700_000_000, 7).UTC()
	done := at.Add(time.Hour)
	runs := make([]storagev1.ScanRun, 20_000)
	for index := range runs {
		runs[index] = storagev1.ScanRun{ID: "run-" + strconv.Itoa(index), Namespace: "n", RepositoryScan: "scan",
			Mode: "full", Phase: "running", StartedAt: at, CompletedAt: &done, Summary: pad,
			CancellationVersion: 2, CancellationPending: true}
	}
	for _, method := range []string{"ListActiveScanRuns", "ListScanRunsPendingCancellation"} {
		provider.set(method, []any{runs}, nil)
	}
	got, err := client.ListActiveScanRuns(t.Context(), "n", "scan")
	require.NoError(t, err)
	require.Equal(t, runs, got)
	got, err = client.ListScanRunsPendingCancellation(t.Context(), "n", "scan")
	require.NoError(t, err)
	require.Equal(t, runs, got, "the hidden cancellation fields cross with the run")
	require.Greater(t, counter.messages.Load(), int64(2*wire.MaxMessageBytes/wire.MaxListPartBytes))

	provider.set("ListScanRuns", []any{runs[:3], "3"}, nil)
	page, next, err := client.ListScanRuns(t.Context(), "n", "scan", 3, "")
	require.NoError(t, err)
	require.Equal(t, runs[:3], page)
	require.Equal(t, "3", next)
}

func TestSecurityScanWritesWriteTheRecordBack(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	started := time.Date(2026, 12, 8, 1, 2, 3, 4, time.UTC)
	provider.setWritten("CreateScanRun", []any{storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan",
		Phase: "pending", StartedAt: started}})
	provider.setWritten("UpsertReviewSlice", []any{storagev1.ReviewSlice{SchemaVersion: 1, ID: "slice", Namespace: "n",
		RepositoryScan: "scan", Kind: "unknown", Confidence: "medium", Status: "pending", CreatedAt: started, UpdatedAt: started}})

	run := &storagev1.ScanRun{ID: "run", Namespace: "n", RepositoryScan: "scan", Phase: "pending"}
	require.NoError(t, client.CreateScanRun(t.Context(), run))
	require.True(t, started.Equal(run.StartedAt), "the start time the provider chose reaches the caller's run")

	slice := &storagev1.ReviewSlice{ID: "slice", Namespace: "n", RepositoryScan: "scan"}
	require.NoError(t, client.UpsertReviewSlice(t.Context(), slice))
	require.Equal(t, 1, slice.SchemaVersion)
	require.Equal(t, "unknown", slice.Kind)
	require.Equal(t, "medium", slice.Confidence)
	require.Equal(t, "pending", slice.Status)
	require.True(t, started.Equal(slice.UpdatedAt))
}
