package wire_test

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func familyOf(t *testing.T, method string) string {
	t.Helper()
	for _, family := range contractFamilies {
		if _, ok := family.MethodByName(method); ok {
			return family.Name()
		}
	}
	t.Fatalf("no contract family declares %s", method)
	return ""
}

var contractFamilies = []reflect.Type{
	reflect.TypeFor[storagev1.HealthChecker](),
	reflect.TypeFor[storagev1.ProviderDescriber](),
	reflect.TypeFor[storagev1.ResultStore](),
	reflect.TypeFor[storagev1.PromptResultReceiptStore](),
	reflect.TypeFor[storagev1.PlanStore](),
	reflect.TypeFor[storagev1.MessageStore](),
	reflect.TypeFor[storagev1.SessionStore](),
	reflect.TypeFor[storagev1.SessionTypeReader](),
	reflect.TypeFor[storagev1.SessionCreationReader](),
	reflect.TypeFor[storagev1.SessionTurnCommitter](),
	reflect.TypeFor[storagev1.FencedSessionWriteStore](),
	reflect.TypeFor[storagev1.SessionSoulReader](),
	reflect.TypeFor[storagev1.SessionSoulWriter](),
	reflect.TypeFor[storagev1.SessionLineageStore](),
	reflect.TypeFor[storagev1.SessionCleanupPersistenceStore](),
	reflect.TypeFor[storagev1.SessionTurnRecordStore](),
	reflect.TypeFor[storagev1.SealedNativeSessionStore](),
	reflect.TypeFor[storagev1.SealedAgentExecutionSnapshotStore](),
	reflect.TypeFor[storagev1.AgentExecutionSnapshotLifecycleStore](),
	reflect.TypeFor[storagev1.SealedConnectorCustodyStore](),
	reflect.TypeFor[storagev1.SealedConnectorConsentStore](),
	reflect.TypeFor[storagev1.ControllerEpochMirror](),
	reflect.TypeFor[storagev1.ControllerEpochAdvancer](),
	reflect.TypeFor[storagev1.OperationReceiptStore](),
	reflect.TypeFor[storagev1.DatasetBindingStore](),
	reflect.TypeFor[storagev1.WriteWatermarkStore](),
	reflect.TypeFor[storagev1.OutboxPersistenceStore](),
	reflect.TypeFor[storagev1.OutboxBacklogReader](),
	reflect.TypeFor[storagev1.TaskJobAuthorityStore](),
	reflect.TypeFor[storagev1.TaskDataFenceStore](),
	reflect.TypeFor[storagev1.AtomicExecutionEventPlanStore](),
	reflect.TypeFor[storagev1.GroupedExecutionEventStore](),
	reflect.TypeFor[storagev1.GatewayEventStore](),
	reflect.TypeFor[storagev1.GatewayDeliveryStore](),
	reflect.TypeFor[storagev1.GatewayTaskCleanupReceiptStore](),
	reflect.TypeFor[storagev1.GatewayTaskCleanupReceiptMaintenanceStore](),
	reflect.TypeFor[storagev1.GatewaySessionCleanupCandidateStore](),
	reflect.TypeFor[storagev1.MemoryStore](),
	reflect.TypeFor[storagev1.MemoryProposalStore](),
	reflect.TypeFor[storagev1.MemoryConsolidationStore](),
	reflect.TypeFor[storagev1.ScanIngestionStore](),
	reflect.TypeFor[storagev1.SecurityScanStore](),
	reflect.TypeFor[storagev1.SecurityFindingStore](),
	reflect.TypeFor[storagev1.RepositoryMonitorStore](),
	reflect.TypeFor[storagev1.UsageStore](),
	reflect.TypeFor[storagev1.TaskUsageObservationReader](),
	reflect.TypeFor[storagev1.AHPStore](),
	reflect.TypeFor[storagev1.AuthSessionStore](),
	reflect.TypeFor[storagev1.ArtifactStore](),
}

func TestProviderRefusesFamiliesWithoutRPCs(t *testing.T) {
	provider := newRecordingProvider()
	served := wire.NewProvider(wiretest.Serve(t, serveBoth(provider)))
	unserved := wire.UnservedFamilies(0)
	value := reflect.ValueOf(served)
	sent := len(provider.calls)
	stubs := 0
	for _, part := range []reflect.Type{reflect.TypeFor[storagev1.StateProvider](), reflect.TypeFor[storagev1.ArtifactProvider]()} {
		for method := range part.Methods() {
			if slices.Contains(wireMethods, method.Name) {
				continue
			}
			stubs++
			fn := value.MethodByName(method.Name)
			args := make([]reflect.Value, fn.Type().NumIn())
			for index := range args {
				args[index] = reflect.Zero(fn.Type().In(index))
			}
			args[0] = reflect.ValueOf(t.Context())
			var results []reflect.Value
			if fn.Type().IsVariadic() {
				results = fn.CallSlice(args)
			} else {
				results = fn.Call(args)
			}
			err, _ := reflect.TypeAssert[error](results[len(results)-1])
			require.ErrorIs(t, err, storagev1.ErrIncompatible, method.Name)
			refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
			require.True(t, ok, method.Name)
			family := familyOf(t, method.Name)
			require.Equal(t, wire.UnservedFamilyError{Family: family, Method: method.Name}, refusal)
			require.Contains(t, unserved, family)
			require.Contains(t, err.Error(), family)
			for index, result := range results[:len(results)-1] {
				require.True(t, result.IsZero(), "%s result %d is not the zero value", method.Name, index)
			}
		}
	}
	require.NotZero(t, stubs, "some families are not on the wire yet")
	require.Len(t, provider.calls, sent, "a refused call sends nothing")

	require.NoError(t, served.SavePlan(t.Context(), "tenant-a", "task-1", &storagev1.PlanState{}))
	require.Len(t, provider.callsTo("SavePlan"), 1, "a method with an RPC goes through the client")
	for _, family := range unserved {
		require.NotContains(t, []string{"ResultStore", "ArtifactStore", "DatasetBindingStore", "ControllerEpochAdvancer"}, family)
	}
}

func TestProviderRefusesFamiliesNewerThanTheServer(t *testing.T) {
	provider := newRecordingProvider()
	conn := wiretest.Dial(t, serveBoth(provider))
	old := wire.NewProvider(wire.NewClient(conn, wire.ClientConfig{Dataset: testDataset, ServerRevision: 1}))

	_, err := old.ListSessions(t.Context(), "tenant-a")
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
	require.True(t, ok)
	require.Equal(t, wire.UnservedFamilyError{Family: "SessionStore", Method: "ListSessions", ServerRevision: 1}, refusal)
	require.Empty(t, provider.callsTo("ListSessions"))

	require.Contains(t, wire.UnservedFamilies(1), "SessionStore")
	require.NotContains(t, wire.UnservedFamilies(wire.ProtocolRevision), "SessionStore")
	require.NotContains(t, wire.UnservedFamilies(1), "PlanStore", "PlanStore is served from revision 1")
	require.Equal(t, wire.UnservedFamilies(0), wire.UnservedFamilies(wire.ProtocolRevision))
}
