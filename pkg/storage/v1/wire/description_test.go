package wire_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
)

func TestServerChecksReadsAgainstAFreshDescription(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(wire.ServerConfig{State: provider, Artifacts: provider, DescriptionMaxAge: time.Hour})
	require.NoError(t, err)
	conn := serveInsecure(t, server)
	client := wire.NewClient(conn, boundConfig)

	for range 3 {
		_, err := client.GetPlan(t.Context(), "n", "t")
		require.NoError(t, err)
	}
	require.Len(t, provider.callsTo("GetPlan"), 3)
	require.Len(t, provider.callsTo("Describe"), 1,
		"reads reuse a fresh description, and a provider serving both contracts is described once")

	moved := describeDefault()
	moved.DatasetID = "replacement-dataset"
	provider.set("Describe", []any{moved}, nil)
	require.NoError(t, server.Refresh(t.Context()))
	_, err = client.GetPlan(t.Context(), "n", "t")
	require.ErrorIs(t, err, storagev1.ErrDatasetMismatch, "a refresh that finds another dataset refuses reads for the old one")

	provider.set("Describe", nil, errors.New("the dataset is not open"))
	require.Error(t, server.Refresh(t.Context()))
	_, err = wire.NewClient(conn, wire.ClientConfig{Dataset: "replacement-dataset"}).GetPlan(t.Context(), "n", "t")
	require.ErrorIs(t, err, storagev1.ErrUnavailable, "a read after a failed description describes again")
	require.Len(t, provider.callsTo("GetPlan"), 3)
}

func TestServerDescribesAgainOnceTheDescriptionIsOld(t *testing.T) {
	provider := newRecordingProvider()
	server, err := wire.NewServer(wire.ServerConfig{State: provider, DescriptionMaxAge: 500 * time.Millisecond})
	require.NoError(t, err)
	client := wire.NewClient(serveInsecure(t, server), boundConfig)
	for range 2 {
		_, err := client.GetPlan(t.Context(), "n", "t")
		require.NoError(t, err)
	}
	require.Len(t, provider.callsTo("Describe"), 1)

	time.Sleep(600 * time.Millisecond)
	_, err = client.GetPlan(t.Context(), "n", "t")
	require.NoError(t, err)
	require.Len(t, provider.callsTo("Describe"), 2, "a read past the description's age describes again")
}

type abandonedDescriber struct {
	*recordingProvider
	entered chan struct{}
}

func (p abandonedDescriber) Describe(ctx context.Context) (storagev1.ProviderInfo, error) {
	p.entered <- struct{}{}
	<-ctx.Done()
	return describeDefault(), nil
}

type callRecorder chan wire.CallInfo

func (r callRecorder) ObserveCall(info wire.CallInfo) { r <- info }

func TestServerReportsACallTheClientAbandonedAsCancelled(t *testing.T) {
	provider := abandonedDescriber{recordingProvider: newRecordingProvider(), entered: make(chan struct{}, 1)}
	observed := make(callRecorder, 4)
	var logs bytes.Buffer
	server, err := wire.NewServer(wire.ServerConfig{
		State: provider, Observer: observed, Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	require.NoError(t, err)
	conn := serveInsecure(t, server)

	ctx, cancel := context.WithCancel(metadata.AppendToOutgoingContext(t.Context(),
		wire.HeaderContract, storagev1.ContractVersion, wire.HeaderRevision, "1"))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := storagepb.NewDatasetClient(conn).Describe(ctx, &storagepb.DescribeRequest{})
		done <- err
	}()
	select {
	case <-provider.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the provider was never asked to describe")
	}
	cancel()
	require.Equal(t, codes.Canceled, status.Code(<-done))

	select {
	case call := <-observed:
		require.Equal(t, "Describe", call.Method)
		require.Equal(t, codes.Canceled, call.Code, "a call the client abandoned is not a provider error")
	case <-time.After(5 * time.Second):
		t.Fatal("the abandoned call was never reported")
	}
	require.NotContains(t, logs.String(), "level=ERROR")
}

type sequencedDescriber struct {
	*recordingProvider
	calls        atomic.Int32
	firstEntered chan struct{}
	releaseFirst chan struct{}
}

func (p *sequencedDescriber) Describe(context.Context) (storagev1.ProviderInfo, error) {
	switch p.calls.Add(1) {
	case 1:
		p.firstEntered <- struct{}{}
		<-p.releaseFirst
		return describeDefault(), nil
	case 2:
		return storagev1.ProviderInfo{}, errors.New("the dataset is not open")
	default:
		return describeDefault(), nil
	}
}

func TestServerKeepsADescriptionThatFailedLaterStale(t *testing.T) {
	provider := &sequencedDescriber{recordingProvider: newRecordingProvider(),
		firstEntered: make(chan struct{}, 1), releaseFirst: make(chan struct{})}
	server, err := wire.NewServer(wire.ServerConfig{State: provider, DescriptionMaxAge: time.Hour})
	require.NoError(t, err)
	client := wire.NewClient(serveInsecure(t, server), boundConfig)

	first := make(chan error, 1)
	go func() {
		_, err := client.GetPlan(t.Context(), "n", "t")
		first <- err
	}()
	select {
	case <-provider.firstEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first read never described the provider")
	}
	require.Error(t, server.Refresh(t.Context()))
	close(provider.releaseFirst)
	require.ErrorIs(t, <-first, storagev1.ErrUnavailable, "a description older than a failed one admits nothing")

	_, err = client.GetPlan(t.Context(), "n", "t")
	require.NoError(t, err)
	require.EqualValues(t, 3, provider.calls.Load(), "the next read describes again instead of trusting the older description")
}
