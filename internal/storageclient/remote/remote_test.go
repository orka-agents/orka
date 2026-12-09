package remote_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/storageclient/remote"
	"github.com/orka-agents/orka/internal/storageclient/remote/remotetest"
	"github.com/orka-agents/orka/internal/storageconfig"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
)

type describing struct {
	*sqlite.Store
	change func(*storagev1.ProviderInfo)
}

func (d describing) Describe(ctx context.Context) (storagev1.ProviderInfo, error) {
	info, err := d.Store.Describe(ctx)
	if err == nil {
		d.change(&info)
	}
	return info, err
}

func gaugeValue(t *testing.T, gauge prometheus.Gauge) float64 {
	t.Helper()
	var metric dto.Metric
	require.NoError(t, gauge.Write(&metric))
	return metric.GetGauge().GetValue()
}

func serveSQLite(t *testing.T) (*sqlite.Store, *remotetest.Adapter) {
	t.Helper()
	store := remotetest.OpenSQLite(t)
	return store, remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store})
}

func open(t *testing.T, options remote.Options) *remote.Connection {
	t.Helper()
	connection, err := remote.Open(t.Context(), options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = connection.Close() })
	return connection
}

func partial(options remote.Options) remote.Options {
	options.AllowPartialWire = true
	return options
}

func requireReason(t *testing.T, err error, want storageconfig.Reason) *storageconfig.Error {
	t.Helper()
	require.Error(t, err)
	reason, ok := storageconfig.ReasonOf(err)
	require.True(t, ok, "error %v carries no storage configuration reason", err)
	require.Equal(t, want, reason, "error: %v", err)
	configErr, _ := errors.AsType[*storageconfig.Error](err)
	require.Equal(t, "remotetest", configErr.Backend)
	return configErr
}

func TestOpenConnectsToTheAdapter(t *testing.T) {
	store, adapter := serveSQLite(t)
	connection := open(t, partial(adapter.Options()))

	described, err := store.Describe(t.Context())
	require.NoError(t, err)
	require.Equal(t, described.DatasetID, connection.Info().DatasetID)
	require.Equal(t, "remotetest", connection.Server().AdapterName)
	require.EqualValues(t, wire.ProtocolRevision, connection.Server().ProtocolRevision)
	require.Equal(t, wire.UnservedFamilies(0), connection.UnservedFamilies())
	require.True(t, connection.Serves("ResultStore"))
	require.False(t, connection.Serves("MemoryStore"))
	require.Equal(t, 1.0, gaugeValue(t, metrics.StorageAdapterUp.WithLabelValues(storagev1.StateContract, "remotetest")))

	provider := connection.Provider()
	require.NoError(t, provider.HealthCheck(t.Context()))
	info, err := provider.Describe(t.Context())
	require.NoError(t, err)
	require.Equal(t, described.DatasetID, info.DatasetID)
	_, err = provider.GetMemory(t.Context(), "tenant-a", "memory-1")
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
	require.True(t, ok)
	require.Equal(t, "MemoryStore", refusal.Family)
}

func TestOpenRefusesAnIncompleteWireWithoutTheFlag(t *testing.T) {
	_, adapter := serveSQLite(t)
	_, err := remote.Open(t.Context(), adapter.Options())
	_ = requireReason(t, err, storageconfig.ReasonAdapterWireIncomplete)
	for _, family := range wire.UnservedFamilies(0) {
		require.Contains(t, err.Error(), family)
	}
	require.Contains(t, err.Error(), "--storage-allow-partial-wire")
}

func TestOpenFailureReasons(t *testing.T) {
	describedAs := func(change func(*storagev1.ProviderInfo)) func(t *testing.T) remote.Options {
		return func(t *testing.T) remote.Options {
			store := remotetest.OpenSQLite(t)
			served := describing{Store: store, change: change}
			return partial(remotetest.Serve(t, remotetest.Config{State: served, Artifacts: served}).Options())
		}
	}
	atRevision := func(revision int64, partialWire bool) func(t *testing.T) remote.Options {
		return func(t *testing.T) remote.Options {
			store := remotetest.OpenSQLite(t)
			options := remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store, ProtocolRevision: revision}).Options()
			options.AllowPartialWire = partialWire
			return options
		}
	}
	for _, tc := range []struct {
		name    string
		options func(t *testing.T) remote.Options
		reason  storageconfig.Reason
		mention string
	}{
		{name: "server name mismatch", reason: storageconfig.ReasonAdapterTLSFailed, mention: "certificate",
			options: func(t *testing.T) remote.Options {
				_, adapter := serveSQLite(t)
				options := partial(adapter.Options())
				options.ServerName = "another-adapter.remotetest.invalid"
				return options
			}},
		{name: "unknown certificate authority", reason: storageconfig.ReasonAdapterTLSFailed, mention: "certificate",
			options: func(t *testing.T) remote.Options {
				_, adapter := serveSQLite(t)
				options := partial(adapter.Options())
				options.CABundle = remotetest.NewCABundle(t)
				return options
			}},
		{name: "peer without TLS 1.3", reason: storageconfig.ReasonAdapterTLSFailed, mention: "protocol version",
			options: func(t *testing.T) remote.Options {
				store := remotetest.OpenSQLite(t)
				return partial(remotetest.Serve(t, remotetest.Config{
					State: store, Artifacts: store, TLSMaxVersion: tls.VersionTLS12,
				}).Options())
			}},
		{name: "credentials refused", reason: storageconfig.ReasonAdapterAuthRefused,
			options: func(t *testing.T) remote.Options {
				_, adapter := serveSQLite(t)
				options := partial(adapter.Options())
				options.Token = remote.StaticToken(strings.Repeat("x", 64))
				return options
			}},
		{name: "another contract version", reason: storageconfig.ReasonAdapterIncompatible, mention: "orka.storage.v2",
			options: describedAs(func(info *storagev1.ProviderInfo) { info.ContractVersion = "orka.storage.v2" })},
		{name: "older contract revision", reason: storageconfig.ReasonAdapterIncompatible, mention: "contract revision",
			options: describedAs(func(info *storagev1.ProviderInfo) { info.ContractRevision = storagev1.ContractRevision - 1 })},
		{name: "incompatible dataset", reason: storageconfig.ReasonAdapterIncompatible, mention: "incompatible",
			options: describedAs(func(info *storagev1.ProviderInfo) { info.State = storagev1.DatasetIncompatible })},
		{name: "older protocol revision", reason: storageconfig.ReasonAdapterIncompatible, mention: "protocol revision",
			options: atRevision(wire.ProtocolRevision-1, false)},
		{name: "protocol revision below what a partial wire requires", reason: storageconfig.ReasonAdapterIncompatible,
			mention: "ControllerEpochAdvancer", options: atRevision(3, true)},
		{name: "older protocol revision without a family every controller needs", reason: storageconfig.ReasonAdapterIncompatible,
			mention: "ScanIngestionStore", options: atRevision(wire.ProtocolRevision-1, true)},
		{name: "no declared families", reason: storageconfig.ReasonAdapterIncompatible, mention: "declares no contract families",
			options: func(t *testing.T) remote.Options {
				store := remotetest.OpenSQLite(t)
				return partial(remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store, DeclareNoFamilies: true}).Options())
			}},
		{name: "stubbed family every controller needs", reason: storageconfig.ReasonAdapterWireIncomplete,
			mention: "does not implement the families every controller needs: OutboxPersistenceStore",
			options: func(t *testing.T) remote.Options {
				store := remotetest.OpenSQLite(t)
				return partial(remotetest.Serve(t, remotetest.Config{
					State: store, Artifacts: store, Unimplemented: []string{"EnqueueOutboxProjectionRecord"},
				}).Options())
			}},
		{name: "contract part not served", reason: storageconfig.ReasonAdapterContractMissing, mention: storagev1.StateContract,
			options: describedAs(func(info *storagev1.ProviderInfo) { info.Contracts = []string{storagev1.ArtifactsContract} })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := time.Now()
			_, err := remote.Open(t.Context(), tc.options(t))
			configErr := requireReason(t, err, tc.reason)
			require.Contains(t, err.Error(), tc.mention)
			require.Less(t, time.Since(started), 4*time.Second, "a refusal is not retried until the connect timeout")
			if tc.reason == storageconfig.ReasonAdapterContractMissing {
				require.Equal(t, storagev1.StateContract, configErr.Contract)
			}
		})
	}
}

func TestOpenAcceptsAStubbedOptionalFamilyOnlyOnAPartialWire(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	adapter := remotetest.Serve(t, remotetest.Config{
		State: store, Artifacts: store, Unimplemented: []string{"GetGatewayDelivery"},
	})
	_, err := remote.Open(t.Context(), adapter.Options())
	_ = requireReason(t, err, storageconfig.ReasonAdapterWireIncomplete)
	require.ErrorContains(t, err, "GatewayDeliveryStore")

	connection := open(t, partial(adapter.Options()))
	unserved := connection.UnservedFamilies()
	require.Contains(t, unserved, "GatewayDeliveryStore")
	require.Subset(t, unserved, wire.UnservedFamilies(0))
	require.Len(t, unserved, len(wire.UnservedFamilies(0))+1)
	require.False(t, connection.Serves("GatewayDeliveryStore"))
	require.True(t, connection.Serves("GatewayEventStore"))

	_, err = connection.Provider().GetGatewayDelivery(t.Context(), "tenant-a", "delivery-1")
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
	require.True(t, ok, "error %v", err)
	require.Equal(t, wire.UnservedFamilyError{Family: "GatewayDeliveryStore", Method: "GetGatewayDelivery", Undeclared: true}, refusal)
}

func TestRequiredFamiliesCoverEveryWiredFamilyButTheOptionalOnes(t *testing.T) {
	required, optional := remote.RequiredFamilies(), remote.OptionalFamilies()
	for _, family := range wire.WiredFamilies() {
		require.NotEqual(t, slices.Contains(required, family), slices.Contains(optional, family), family)
	}
	for _, family := range []string{
		"OutboxPersistenceStore", "GatewayEventStore", "SessionTurnRecordStore", "TaskDataFenceStore",
		"RepositoryMonitorStore", "ArtifactStore", "DatasetBindingStore", "SecurityScanStore", "SecurityFindingStore",
		"ScanIngestionStore",
	} {
		require.Contains(t, required, family)
	}
	require.Subset(t, wire.WiredFamilies(), optional)
}

func TestOpenGivesUpOnAnUnreachableAdapter(t *testing.T) {
	_, adapter := serveSQLite(t)
	options := partial(adapter.Options())
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	options.Target = "dns:///" + listener.Addr().String()
	require.NoError(t, listener.Close())
	options.ConnectTimeout = 1500 * time.Millisecond

	started := time.Now()
	_, err = remote.Open(t.Context(), options)
	_ = requireReason(t, err, storageconfig.ReasonAdapterUnavailable)
	require.GreaterOrEqual(t, time.Since(started), time.Second, "Open retries before it gives up")
	require.Contains(t, err.Error(), "attempts")
}

func TestOpenReportsAnUnreadableToken(t *testing.T) {
	_, adapter := serveSQLite(t)
	options := partial(adapter.Options())
	options.Token = remote.FileToken(filepath.Join(t.TempDir(), "missing"))
	options.ConnectTimeout = 500 * time.Millisecond
	_, err := remote.Open(t.Context(), options)
	_ = requireReason(t, err, storageconfig.ReasonAdapterUnavailable)
	require.Contains(t, err.Error(), "token")
}

func TestOpenRetriesUntilTheAdapterAnswers(t *testing.T) {
	store := remotetest.OpenSQLite(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	refusing := &refusingListener{Listener: listener, until: time.Now().Add(1500 * time.Millisecond)}
	adapter := remotetest.Serve(t, remotetest.Config{State: store, Artifacts: store, Listener: refusing})
	options := partial(adapter.Options())
	options.ConnectTimeout = 20 * time.Second

	started := time.Now()
	connection := open(t, options)
	require.NotEmpty(t, connection.Info().DatasetID)
	require.Less(t, time.Since(started), 15*time.Second)
}

type refusingListener struct {
	net.Listener
	until time.Time
}

func (l *refusingListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil || time.Now().After(l.until) {
			return conn, err
		}
		_ = conn.Close()
	}
}

func TestFileTokenIsReadForEveryCall(t *testing.T) {
	_, adapter := serveSQLite(t)
	path := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(path, append(adapter.Token, '\n'), 0o600))
	options := partial(adapter.Options())
	options.Token = remote.FileToken(path)
	connection := open(t, options)
	require.NoError(t, connection.Provider().HealthCheck(t.Context()))

	require.NoError(t, os.WriteFile(path, []byte(strings.Repeat("y", 64)), 0o600))
	require.ErrorIs(t, connection.Provider().HealthCheck(t.Context()), storagev1.ErrUnauthenticated)
	require.NoError(t, os.WriteFile(path, adapter.Token, 0o600))
	require.NoError(t, connection.Provider().HealthCheck(t.Context()))
}

func TestConnectionReportsHealthAndClosesOnShutdown(t *testing.T) {
	_, adapter := serveSQLite(t)
	options := partial(adapter.Options())
	options.HealthInterval = 20 * time.Millisecond
	connection := open(t, options)
	gauge := metrics.StorageAdapterUp.WithLabelValues(storagev1.ArtifactsContract, "remotetest")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- connection.Start(ctx) }()
	require.Eventually(t, func() bool { return gaugeValue(t, gauge) == 1 }, 5*time.Second, 10*time.Millisecond)
	adapter.Stop()
	require.Eventually(t, func() bool { return gaugeValue(t, gauge) == 0 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	require.NoError(t, <-done)
	require.ErrorIs(t, connection.Provider().HealthCheck(t.Context()), storagev1.ErrUnavailable, "the connections are closed")
}

func TestASecondInstallationCannotAdvanceTheDataset(t *testing.T) {
	_, adapter := serveSQLite(t)
	first := open(t, partial(adapter.Options()))
	second := open(t, partial(adapter.Options()))
	dataset := first.Info().DatasetID
	digest := sha256.Sum256([]byte("epoch"))
	epoch := storagev1.ControllerEpoch{
		Name: "orka-controller", Epoch: 1, HolderID: "controller-a", RequestDigest: "sha256:" + hex.EncodeToString(digest[:]),
		Version: 1, AcquiredAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
	}
	state, err := first.Provider().AdvanceControllerEpoch(t.Context(), storagev1.AdvanceControllerEpochRequest{
		DatasetID: dataset, Epoch: epoch, InstallationID: "installation-a",
	})
	require.NoError(t, err)
	require.Equal(t, "installation-a", state.InstallationID)

	newer := epoch
	newer.Epoch, newer.HolderID, newer.Version = 2, "controller-b", 2
	_, err = second.Provider().AdvanceControllerEpoch(t.Context(), storagev1.AdvanceControllerEpochRequest{
		DatasetID: dataset, Epoch: newer, InstallationID: "installation-b",
	})
	require.ErrorIs(t, err, storagev1.ErrFenced, "the dataset belongs to another installation")
	binding, err := second.Provider().GetDatasetBinding(t.Context(), dataset)
	require.NoError(t, err)
	require.Equal(t, "installation-a", binding.InstallationID)
}

func TestSnapshotKeyActivationSkipsUnservedFamiliesOnlyOnAPartialWire(t *testing.T) {
	_, adapter := serveSQLite(t)
	provider := open(t, partial(adapter.Options())).Provider()
	key := make([]byte, storageclient.SnapshotKeyBytes)

	strict, err := storageclient.New(storageclient.Options{State: provider, Artifacts: provider, Embedded: provider})
	require.NoError(t, err)
	err = strict.ActivateSnapshotKey(t.Context(), key)
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	requireNamesAnUnservedFamily(t, err)

	partialClient, err := storageclient.New(storageclient.Options{
		State: provider, Artifacts: provider, Embedded: provider, PartialWire: true,
	})
	require.NoError(t, err)
	require.NoError(t, partialClient.ActivateSnapshotKey(t.Context(), key))
}

func requireNamesAnUnservedFamily(t *testing.T, err error) {
	t.Helper()
	for _, family := range wire.UnservedFamilies(0) {
		if strings.Contains(err.Error(), family) {
			return
		}
	}
	t.Fatalf("error %v names none of the families the wire does not carry: %v", err, wire.UnservedFamilies(0))
}
