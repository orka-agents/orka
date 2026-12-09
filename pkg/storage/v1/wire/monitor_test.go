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

func TestMonitorPagesStreamPastOneMessage(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(serveBoth(provider))
	require.NoError(t, err)
	counter := &chunkCounter{}
	client := wire.NewClient(dialInsecure(t, serveInsecureWith(t, server, grpc.StatsHandler(counter))), boundConfig)

	body := strings.Repeat("x", 64<<10)
	seen := time.Unix(1_700_000_000, 7).UTC()
	items := make([]storagev1.MonitorItem, 400)
	for index := range items {
		number := int64(index + 1)
		items[index] = storagev1.MonitorItem{MonitorNamespace: "n", MonitorName: "m", Kind: "issue",
			ItemKey: strconv.FormatInt(number, 10), Number: number, Body: body, UpdatedAt: seen, LastSeenAt: seen}
	}
	provider.set("ListMonitorItems", []any{items, "400"}, nil)

	filter := storagev1.MonitorItemFilter{Namespace: "n", MonitorName: "m", Kind: "issue", Limit: 400, Cursor: "0"}
	got, next, err := client.ListMonitorItems(t.Context(), filter)
	require.NoError(t, err)
	require.Equal(t, items, got, "the page crosses whole and in order")
	require.Equal(t, "400", next, "the next cursor crosses with the page")
	require.Greater(t, counter.messages.Load(), int64(wire.MaxMessageBytes/wire.MaxListPartBytes),
		"a page over the message limit crosses in several messages")
	calls := provider.callsTo("ListMonitorItems")
	require.Len(t, calls, 1)
	require.Equal(t, filter, calls[0].args[0])

	provider.set("ListMonitorItems", []any{[]storagev1.MonitorItem(nil), ""}, nil)
	got, next, err = client.ListMonitorItems(t.Context(), filter)
	require.NoError(t, err)
	require.Empty(t, got, "an empty last page crosses as one message")
	require.Empty(t, next)
}

func TestUpsertMonitorItemWritesTheItemBack(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	seen := time.Date(2026, 11, 26, 1, 2, 3, 4, time.UTC)
	provider.setWritten("UpsertMonitorItem", []any{storagev1.MonitorItem{MonitorNamespace: "n", MonitorName: "m",
		Kind: "pull_request", ItemKey: "12", Number: 12, UpdatedAt: seen, LastSeenAt: seen}})

	item := &storagev1.MonitorItem{MonitorNamespace: "n", MonitorName: "m", Kind: "pull_request", Number: 12}
	require.NoError(t, client.UpsertMonitorItem(t.Context(), item))
	require.Equal(t, "12", item.ItemKey)
	require.True(t, seen.Equal(item.UpdatedAt))
	require.True(t, seen.Equal(item.LastSeenAt))
}

func TestServerRefusesAnOmittedWriteBackRecord(t *testing.T) {
	provider := newRecordingProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	calls := map[string]func() error{
		"CreateCommandEvent": func() error { return client.CreateCommandEvent(t.Context(), nil) },
		"UpdateMonitorRun":   func() error { return client.UpdateMonitorRun(t.Context(), nil) },
		"CreateReviewRecord": func() error { return client.CreateReviewRecord(t.Context(), nil) },
		"UpdateRepairJob":    func() error { return client.UpdateRepairJob(t.Context(), nil) },
		"SendMessage":        func() error { return client.SendMessage(t.Context(), nil) },
	}
	for method, call := range calls {
		err := call()
		require.ErrorIs(t, err, storagev1.ErrValidation, method)
		require.Contains(t, err.Error(), "is required", method)
		require.Empty(t, provider.callsTo(method), "%s never reaches the provider without its record", method)
	}
}
