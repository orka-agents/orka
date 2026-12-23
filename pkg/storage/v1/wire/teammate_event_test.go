package wire_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

const (
	teammateEventID   = "delivery-4127"
	teammateEventText = `Event subscription "builds" fired. Follow your charter.`
)

func teammateEventInput() storagev1.TeammateInput {
	return storagev1.TeammateInput{
		TeammateScope: filled[storagev1.TeammateScope]("event"), Kind: "event",
		EventActiveUntil: time.Unix(1800000000, 0).UTC(),
		Text:             teammateEventText,
		Key:              storagev1.CanonicalControlID("teammate-event", "builds.example.org", "build.failed", teammateEventID),
	}
}

func TestTeammateEventsRoundTripWithoutASchedule(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	ctx := storagev1.WithWriteEnvelope(t.Context(), storagev1.WriteEnvelope{DatasetID: testDataset, OperationID: "operation-1"})
	input := teammateEventInput()
	receipt := storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"}
	provider.set("AdmitTeammateInput", []any{receipt}, nil)
	for range 2 {
		got, err := client.AdmitTeammateInput(ctx, input)
		require.NoError(t, err)
		require.Equal(t, receipt, got)
	}

	calls := provider.callsTo("AdmitTeammateInput")
	require.Len(t, calls, 2, "the provider decides whether an event is a duplicate")
	for _, call := range calls {
		received, ok := call.args[0].(storagev1.TeammateInput)
		require.True(t, ok)
		require.Equal(t, wire.NormalizeValue(input), wire.NormalizeValue(received))
		require.True(t, received.ScheduledAt.IsZero())
		require.NotContains(t, received.Key, teammateEventID)
		require.False(t, call.hasEnvelope, "an event leaves no generic operation receipt")
	}
}

func TestTeammateEventsCarryNoCallerMetadata(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	receipt := storagev1.TeammateReceipt{EntryID: "entry-1", State: "Queued"}
	provider.set("AdmitTeammateInput", []any{receipt}, nil)
	conn := wiretest.Dial(t, wire.ServerConfig{State: provider})
	input := teammateEventInput()
	body := map[string]any{
		"scope": map[string]any{"namespace": input.Namespace, "uid": input.UID},
		"kind":  input.Kind, "key": input.Key, "text": input.Text,
	}
	admit := func(body map[string]any) (*storagepb.JSONValue, error) {
		encoded, err := json.Marshal(body)
		require.NoError(t, err)
		response := new(storagepb.JSONValue)
		err = conn.Invoke(contractContext(t.Context()), admitTeammatePath, &storagepb.JSONValue{Json: encoded}, response)
		return response, err
	}

	response, err := admit(body)
	require.NoError(t, err)
	var got storagev1.TeammateReceipt
	require.NoError(t, json.Unmarshal(response.GetJson(), &got))
	require.Equal(t, receipt, got)
	calls := provider.callsTo("AdmitTeammateInput")
	require.Len(t, calls, 1)
	require.Equal(t, storagev1.TeammateInput{
		TeammateScope: storagev1.TeammateScope{Namespace: input.Namespace, UID: input.UID},
		Kind:          input.Kind, Key: input.Key, Text: input.Text,
	}, calls[0].args[0])

	for _, field := range []string{"source", "type", "id", "time", "serviceAccountName", "data", "message"} {
		t.Run(field, func(t *testing.T) {
			extended := maps.Clone(body)
			extended[field] = privateTeammateRow
			_, err := admit(extended)
			code, reason := reasonOf(t, err)
			require.Equal(t, codes.InvalidArgument, code)
			require.Equal(t, wire.ReasonUnsupportedField, reason)
			require.NotContains(t, err.Error(), privateTeammateRow)
		})
	}
	require.Len(t, provider.callsTo("AdmitTeammateInput"), 1)
}

func TestTeammateEventRefusalsAreDefinite(t *testing.T) {
	for name, tc := range map[string]struct {
		refusal, want error
	}{
		"a taken slot or spent limit": {fmt.Errorf("%s: %w", privateTeammateRow, storagev1.ErrCapacity), storagev1.ErrCapacity},
		"a suspended Teammate":        {fmt.Errorf("%s: %w", privateTeammateRow, storagev1.ErrConflict), storagev1.ErrConflict},
		"a changed duplicate":         {fmt.Errorf("%s: %w", privateTeammateRow, storagev1.ErrDuplicateMismatch), storagev1.ErrDuplicateMismatch},
		"a store without events":      {storagev1.ValidationErrorf("unknown input kind %s", privateTeammateRow), storagev1.ErrValidation},
	} {
		t.Run(name, func(t *testing.T) {
			provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
			client := wiretest.Serve(t, wire.ServerConfig{State: provider})
			provider.set("AdmitTeammateInput", nil, tc.refusal)
			receipt, err := client.AdmitTeammateInput(t.Context(), teammateEventInput())
			require.ErrorIs(t, err, tc.want)
			require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)
			require.NotErrorIs(t, err, storagev1.ErrFenced)
			require.NotContains(t, err.Error(), privateTeammateRow)
			require.Zero(t, receipt)
			require.Len(t, provider.callsTo("AdmitTeammateInput"), 1, "the client does not retry a refused event")
		})
	}
}

func TestTeammateEventReceiptsNameAnEntry(t *testing.T) {
	provider := newTeammateEventsProvider(storagev1.TeammateInboxCapability, storagev1.TeammateEventsCapability)
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	for _, state := range []string{"", "Queued", "SkippedWaiting", "SkippedSuspended", "SkippedHourlyLimit"} {
		provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{State: state}}, nil)
		receipt, err := client.AdmitTeammateInput(t.Context(), teammateEventInput())
		require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown, "only a scheduled wake can be skipped: %q", state)
		require.Zero(t, receipt)
	}
}
