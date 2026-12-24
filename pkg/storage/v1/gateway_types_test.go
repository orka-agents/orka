package v1_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func TestGatewayReplyPinsStayOutOfJSONAndTheEnvelopeDigest(t *testing.T) {
	event := storagev1.GatewayEvent{ID: "event-1", Namespace: "tenant", ExternalEventID: "external-1", Text: "hello"}
	pinned := event
	pinned.ExplicitRepliesOnly, pinned.RoomLinkDigest = true, "sha256:room-link"

	plain, err := json.Marshal(event)
	require.NoError(t, err)
	encoded, err := json.Marshal(pinned)
	require.NoError(t, err)
	require.JSONEq(t, string(plain), string(encoded), "the pins are never served")

	var decoded storagev1.GatewayEvent
	require.NoError(t, json.Unmarshal(
		[]byte(`{"id":"event-1","ExplicitRepliesOnly":true,"explicitRepliesOnly":true,"RoomLinkDigest":"x","roomLinkDigest":"x"}`), &decoded))
	require.False(t, decoded.ExplicitRepliesOnly, "JSON input cannot set a pin")
	require.Empty(t, decoded.RoomLinkDigest)

	require.Equal(t, storagev1.GatewayEventEnvelopeDigest(&event), storagev1.GatewayEventEnvelopeDigest(&pinned),
		"a redelivery after the binding changed is still the same event")
}

func TestRequestDigestCoversGatewayReplyPolicy(t *testing.T) {
	event := storagev1.GatewayEvent{ID: "event-1", Namespace: "tenant"}
	admission := func(change func(*storagev1.GatewayEvent)) storagev1.GatewayEventAdmission {
		changed := event
		change(&changed)
		return storagev1.GatewayEventAdmission{Event: changed}
	}
	base := requestDigest(t, "AdmitGatewayEvent", admission(func(*storagev1.GatewayEvent) {}))
	require.NotEqual(t, base, requestDigest(t, "AdmitGatewayEvent",
		admission(func(event *storagev1.GatewayEvent) { event.ExplicitRepliesOnly = true })))
	require.NotEqual(t, base, requestDigest(t, "AdmitGatewayEvent",
		admission(func(event *storagev1.GatewayEvent) { event.RoomLinkDigest = "sha256:room-link" })))

	type earlierProjection struct {
		EventID     string
		Message     storagev1.SessionMessage
		Delivery    storagev1.GatewayDelivery
		CompletedAt time.Time
	}
	earlier := earlierProjection{EventID: "event-1", CompletedAt: time.Unix(5, 7)}
	projection := storagev1.GatewayTerminalProjection{EventID: earlier.EventID, CompletedAt: earlier.CompletedAt}
	require.Equal(t, requestDigest(t, "ProjectGatewayTerminal", earlier), requestDigest(t, "ProjectGatewayTerminal", projection),
		"a projection that delivers keeps the digest it had")
	projection.SuppressDelivery = true
	require.NotEqual(t, requestDigest(t, "ProjectGatewayTerminal", earlier), requestDigest(t, "ProjectGatewayTerminal", projection))
}

func TestGatewayEventExportCarriesReplyPins(t *testing.T) {
	schema, ok := storagev1.LookupExportSchema("gateway_events")
	require.True(t, ok)
	fields := map[string]storagev1.ExportField{}
	for _, field := range schema.Fields {
		fields[field.Name] = field
	}
	require.Equal(t, storagev1.ExportField{Name: "explicit_replies_only", Kind: storagev1.ExportBool}, fields["explicit_replies_only"])
	require.Equal(t, storagev1.ExportField{Name: "room_link_digest", Kind: storagev1.ExportString}, fields["room_link_digest"])

	record, err := schema.Encode(exampleValues(schema, 1))
	require.NoError(t, err)
	record.Encoding = "orka.storage.v1/export/gateway_events/v1"
	_, err = schema.Decode(record)
	require.ErrorIs(t, err, storagev1.ErrValidation, "a record without the pins is refused, not imported as unpinned")
}
