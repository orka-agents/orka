package wire_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

type stubbingProvider struct {
	*recordingProvider
	unimplemented []string
}

func (p stubbingProvider) UnimplementedMethods() []string { return p.unimplemented }

func declaredFamilies(t *testing.T, config wire.ServerConfig) []string {
	t.Helper()
	_, server, err := wire.NewClient(wiretest.Dial(t, config), wire.ClientConfig{}).DescribeServer(t.Context())
	require.NoError(t, err)
	return server.Families
}

func without(families []string, drop ...string) []string {
	return slices.DeleteFunc(slices.Clone(families), func(family string) bool { return slices.Contains(drop, family) })
}

func TestServerDeclaresTheFamiliesItsProvidersImplement(t *testing.T) {
	complete := newRecordingProvider()
	require.Equal(t, wire.WiredFamilies(), declaredFamilies(t, serveBoth(complete)))

	stubbed := stubbingProvider{recordingProvider: newRecordingProvider(),
		unimplemented: []string{"EnqueueOutboxProjectionRecord", "GetMemory"}}
	require.Equal(t, without(wire.WiredFamilies(), "OutboxPersistenceStore"),
		declaredFamilies(t, wire.ServerConfig{State: stubbed, Artifacts: stubbed.recordingProvider}),
		"one stubbed method withholds its whole family; a method the wire does not carry changes nothing")

	stubbedArtifacts := stubbingProvider{recordingProvider: newRecordingProvider(), unimplemented: []string{"SaveArtifact"}}
	require.Equal(t, without(wire.WiredFamilies(), "ArtifactStore"),
		declaredFamilies(t, wire.ServerConfig{State: stubbedArtifacts.recordingProvider, Artifacts: stubbedArtifacts}))

	artifactsOnly := declaredFamilies(t, wire.ServerConfig{Artifacts: newRecordingProvider()})
	require.Contains(t, artifactsOnly, "ArtifactStore")
	require.Contains(t, artifactsOnly, "DatasetBindingStore")
	require.Contains(t, artifactsOnly, "HealthChecker")
	require.NotContains(t, artifactsOnly, "ResultStore")
	require.NotContains(t, artifactsOnly, "SessionStore")

	require.NotContains(t, declaredFamilies(t, wire.ServerConfig{State: newRecordingProvider()}), "ArtifactStore")
}

func TestServerCountsEachProvidersStubsOnlyForTheMethodsItServes(t *testing.T) {
	stubbedArtifacts := stubbingProvider{recordingProvider: newRecordingProvider(),
		unimplemented: []string{"BindDataset", "SavePlan"}}
	require.Equal(t, wire.WiredFamilies(),
		declaredFamilies(t, wire.ServerConfig{State: newRecordingProvider(), Artifacts: stubbedArtifacts}),
		"the state provider serves the state and dataset methods a separate artifacts provider stubs")

	stubbedState := stubbingProvider{recordingProvider: newRecordingProvider(),
		unimplemented: []string{"BindDataset", "SaveArtifact"}}
	require.Equal(t, without(wire.WiredFamilies(), "DatasetBindingStore"),
		declaredFamilies(t, wire.ServerConfig{State: stubbedState, Artifacts: newRecordingProvider()}),
		"the state provider owns the dataset, and a separate artifacts provider serves artifacts")

	healthless := stubbingProvider{recordingProvider: newRecordingProvider(), unimplemented: []string{"HealthCheck"}}
	require.Equal(t, without(wire.WiredFamilies(), "HealthChecker"),
		declaredFamilies(t, wire.ServerConfig{State: newRecordingProvider(), Artifacts: healthless}),
		"a health check asks both providers")

	undescribed := stubbingProvider{recordingProvider: newRecordingProvider(), unimplemented: []string{"Describe"}}
	require.Equal(t, without(wire.WiredFamilies(), "ProviderDescriber"),
		declaredFamilies(t, wire.ServerConfig{State: newRecordingProvider(), Artifacts: undescribed}),
		"Describe asks both providers")

	ownerless := stubbingProvider{recordingProvider: newRecordingProvider(), unimplemented: []string{"BindDataset"}}
	require.NotContains(t, declaredFamilies(t, wire.ServerConfig{Artifacts: ownerless}), "DatasetBindingStore",
		"without a state provider the artifacts provider owns the dataset")
}

func TestServerRefusesAnUnknownUnimplementedMethod(t *testing.T) {
	stubbed := stubbingProvider{recordingProvider: newRecordingProvider(), unimplemented: []string{"SaveEverything"}}
	_, err := wire.NewServer(wire.ServerConfig{State: stubbed, Artifacts: stubbed.recordingProvider})
	require.ErrorContains(t, err, `"SaveEverything"`)
}

func TestWiredFamiliesAreSortedAndExcludeUnservedOnes(t *testing.T) {
	families := wire.WiredFamilies()
	require.True(t, slices.IsSorted(families))
	require.Contains(t, families, "OutboxPersistenceStore")
	for _, family := range wire.UnservedFamilies(0) {
		require.NotContains(t, families, family)
	}
}

func TestClientRefusesFamiliesTheServerDoesNotDeclare(t *testing.T) {
	provider := newRecordingProvider()
	conn := wiretest.Dial(t, serveBoth(provider))
	client := wire.NewProvider(wire.NewClient(conn, wire.ClientConfig{
		Dataset: testDataset, Families: without(wire.WiredFamilies(), "PlanStore"),
	}))

	err := client.SavePlan(t.Context(), "tenant-a", "task-1", &storagev1.PlanState{})
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
	require.True(t, ok, "error %v", err)
	require.Equal(t, wire.UnservedFamilyError{Family: "PlanStore", Method: "SavePlan", Undeclared: true}, refusal)
	require.ErrorContains(t, err, "the storage adapter does not implement the PlanStore family")
	require.Empty(t, provider.callsTo("SavePlan"), "a refused call sends nothing")

	require.NoError(t, client.HealthCheck(t.Context()))
}
