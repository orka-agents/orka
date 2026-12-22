package wire_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

func advertiseCapabilities(provider *recordingProvider, capabilities ...string) {
	info := describeDefault()
	info.Capabilities = capabilities
	provider.set("Describe", []any{info}, nil)
}

func newTeammateEventsProvider(capabilities ...string) *teammateProvider {
	provider := &teammateProvider{recordingProvider: newRecordingProvider()}
	advertiseCapabilities(provider.recordingProvider, capabilities...)
	provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"}}, nil)
	return provider
}

func capabilityEventInput() storagev1.TeammateInput {
	return storagev1.TeammateInput{
		TeammateScope: storagev1.TeammateScope{Namespace: "tenant", UID: "uid-1", Issuer: "issuer", Subject: "subject", Generation: 2},
		Kind:          storagev1.TeammateInputKindEvent, Key: "event-key", Text: "Event subscription \"deploys\" fired. Follow your charter.",
	}
}

func TestTeammateEventsReachAnAdvertisingProvider(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	require.True(t, client.TeammateEventsAvailable())

	input := capabilityEventInput()
	receipt, err := client.AdmitTeammateInput(t.Context(), input)
	require.NoError(t, err)
	require.Equal(t, storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"}, receipt)
	requireTeammateCall(t, provider, "AdmitTeammateInput", input)

	provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{State: "SkippedWaiting"}}, nil)
	_, err = client.AdmitTeammateInput(t.Context(), input)
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown, "an event is never acknowledged without an entry")
}

func TestTeammateEventsAreNotSentToAnOlderProvider(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability)
	conn := wiretest.Dial(t, wire.ServerConfig{State: provider})
	negotiated := wire.NewClient(conn, wire.ClientConfig{
		Dataset: testDataset, Capabilities: []string{storagev1.TeammateInboxCapability},
	})
	require.True(t, negotiated.TeammateInboxAvailable())
	require.False(t, negotiated.TeammateEventsAvailable())
	_, err := negotiated.AdmitTeammateInput(t.Context(), capabilityEventInput())
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.ErrorContains(t, err, storagev1.TeammateEventsCapability)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)

	assuming := wire.NewClient(conn, wire.ClientConfig{
		Dataset: testDataset, Capabilities: []string{storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability},
	})
	require.True(t, assuming.TeammateEventsAvailable())
	_, err = assuming.AdmitTeammateInput(t.Context(), capabilityEventInput())
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.Empty(t, provider.callsTo("AdmitTeammateInput"))

	for _, input := range []storagev1.TeammateInput{
		{Kind: "message", Key: "key-1", Text: "hello"},
		{Kind: "wake", ScheduledAt: time.Now().UTC()},
	} {
		_, err := negotiated.AdmitTeammateInput(t.Context(), input)
		require.NoError(t, err, "existing kinds keep working")
	}
	require.Len(t, provider.callsTo("AdmitTeammateInput"), 2)
}

func TestTeammateEventsNeedTheInbox(t *testing.T) {
	eventsOnly := newTeammateEventsProvider(storagev1.ExportCapability, storagev1.TeammateEventsCapability)
	unimplemented := newRecordingProvider()
	advertiseCapabilities(unimplemented, storagev1.ExportCapability, storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	stubbed := stubbedTeammateProvider{
		teammateProvider: newTeammateEventsProvider(storagev1.ExportCapability, storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability),
	}
	for _, tc := range []struct {
		name     string
		config   wire.ServerConfig
		recorder *recordingProvider
	}{
		{name: "events without the inbox capability", config: wire.ServerConfig{State: eventsOnly}, recorder: eventsOnly.recordingProvider},
		{name: "capabilities without the methods", config: serveBoth(unimplemented), recorder: unimplemented},
		{name: "a stubbed method", config: wire.ServerConfig{State: stubbed}, recorder: stubbed.recordingProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := wiretest.Dial(t, tc.config)
			info, _, err := wire.NewClient(conn, wire.ClientConfig{}).DescribeServer(t.Context())
			require.NoError(t, err)
			require.Equal(t, []string{storagev1.ExportCapability}, info.Capabilities, "unrelated capabilities survive")
			for _, capabilities := range [][]string{
				info.Capabilities,
				{storagev1.TeammateEventsCapability},
				{storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability},
			} {
				client := wire.NewClient(conn, wire.ClientConfig{Dataset: testDataset, Capabilities: capabilities})
				_, err := client.AdmitTeammateInput(t.Context(), capabilityEventInput())
				require.ErrorIs(t, err, storagev1.ErrIncompatible)
				require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)
			}
			require.Empty(t, tc.recorder.callsTo("AdmitTeammateInput"))
		})
	}
}

func TestTeammateEventsNeedTheDeclaredFamilyAndRevision(t *testing.T) {
	capabilities := []string{storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability}
	provider := newTeammateEventsProvider(capabilities...)
	conn := wiretest.Dial(t, wire.ServerConfig{State: provider})
	for name, config := range map[string]wire.ClientConfig{
		"undeclared family": {Dataset: testDataset, Families: wire.WiredFamilies(), Capabilities: capabilities},
		"older revision": {
			Dataset: testDataset, ServerRevision: 13, Families: []string{wire.TeammateInboxFamily}, Capabilities: capabilities,
		},
	} {
		t.Run(name, func(t *testing.T) {
			client := wire.NewClient(conn, config)
			require.False(t, client.TeammateEventsAvailable())
			_, err := client.AdmitTeammateInput(t.Context(), capabilityEventInput())
			require.ErrorIs(t, err, storagev1.ErrIncompatible)
		})
	}
	require.Empty(t, provider.callsTo("AdmitTeammateInput"))
}

func TestTeammateEventsCapabilityLossKeepsTheInbox(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	advertiseCapabilities(provider.recordingProvider, storagev1.TeammateInboxCapability)

	_, err := client.AdmitTeammateInput(t.Context(), capabilityEventInput())
	require.ErrorIs(t, err, storagev1.ErrIncompatible)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.Empty(t, provider.callsTo("AdmitTeammateInput"))

	_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: "message", Key: "key-1", Text: "hello"})
	require.NoError(t, err)
}

func TestTeammateEventsAddNoRequestFields(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	conn := wiretest.Dial(t, wire.ServerConfig{State: provider})
	response := new(storagepb.JSONValue)
	require.NoError(t, conn.Invoke(contractContext(t.Context()), admitTeammatePath,
		&storagepb.JSONValue{Json: []byte(`{"scope":{},"kind":"event","key":"event-key","text":"fixed"}`)}, response))
	require.JSONEq(t, `{"entryID":"entry-1","state":"Queued"}`, string(response.GetJson()))

	err := conn.Invoke(contractContext(t.Context()), admitTeammatePath,
		&storagepb.JSONValue{Json: []byte(`{"scope":{},"kind":"event","source":"private"}`)}, new(storagepb.JSONValue))
	code, reason := reasonOf(t, err)
	require.Equal(t, codes.InvalidArgument, code)
	require.Equal(t, wire.ReasonUnsupportedField, reason)
	require.Len(t, provider.callsTo("AdmitTeammateInput"), 1)
}
