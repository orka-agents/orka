package storageclient_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/storageclient/storageclienttest"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

func (r *recordingStore) AdmitGatewayEvent(ctx context.Context, admission store.GatewayEventAdmission) (*store.GatewayEvent, bool, error) {
	r.record("AdmitGatewayEvent", admission)
	return r.Store.AdmitGatewayEvent(ctx, admission)
}

func (r *recordingStore) GetGatewayEventDuplicate(ctx context.Context, candidate *store.GatewayEvent, now time.Time) (*store.GatewayEvent, error) {
	r.record("GetGatewayEventDuplicate", candidate)
	return r.Store.GetGatewayEventDuplicate(ctx, candidate, now)
}

func (r *recordingStore) RetryGatewayEvent(ctx context.Context, namespace, id, owner, reason string, nextAttemptAt time.Time) error {
	r.record("RetryGatewayEvent", reason)
	return r.Store.RetryGatewayEvent(ctx, namespace, id, owner, reason, nextAttemptAt)
}

func (r *recordingStore) ExpireGatewayEvent(ctx context.Context, namespace, id, owner, reason string, now time.Time) error {
	r.record("ExpireGatewayEvent", reason)
	return r.Store.ExpireGatewayEvent(ctx, namespace, id, owner, reason, now)
}

func (r *recordingStore) ExpireGatewayEventWithDelivery(ctx context.Context, projection store.GatewayExpiryProjection) (*store.GatewayDelivery, bool, error) {
	r.record("ExpireGatewayEventWithDelivery", projection)
	return r.Store.ExpireGatewayEventWithDelivery(ctx, projection)
}

func (r *recordingStore) MarkExpiredGatewayEventDeadLettered(ctx context.Context, namespace, id, reason string, now time.Time) error {
	r.record("MarkExpiredGatewayEventDeadLettered", reason)
	return r.Store.MarkExpiredGatewayEventDeadLettered(ctx, namespace, id, reason, now)
}

func (r *recordingStore) ProjectGatewayTerminal(ctx context.Context, projection store.GatewayTerminalProjection) (*store.GatewayDelivery, bool, error) {
	r.record("ProjectGatewayTerminal", projection)
	return r.Store.ProjectGatewayTerminal(ctx, projection)
}

func (r *recordingStore) CreateGatewayDelivery(ctx context.Context, delivery *store.GatewayDelivery) (*store.GatewayDelivery, bool, error) {
	r.record("CreateGatewayDelivery", delivery)
	return r.Store.CreateGatewayDelivery(ctx, delivery)
}

func (r *recordingStore) MarkGatewayDeliveryDelivered(ctx context.Context, namespace, id, owner, providerMessageID string, now time.Time) error {
	r.record("MarkGatewayDeliveryDelivered", providerMessageID)
	return r.Store.MarkGatewayDeliveryDelivered(ctx, namespace, id, owner, providerMessageID, now)
}

func (r *recordingStore) ScheduleGatewayDeliveryRetry(ctx context.Context, namespace, id, owner, reason string, nextAttemptAt time.Time) error {
	r.record("ScheduleGatewayDeliveryRetry", reason)
	return r.Store.ScheduleGatewayDeliveryRetry(ctx, namespace, id, owner, reason, nextAttemptAt)
}

func (r *recordingStore) MarkGatewayDeliveryTerminal(
	ctx context.Context, namespace, id, owner string, state store.GatewayDeliveryState, reason string, now time.Time,
) error {
	r.record("MarkGatewayDeliveryTerminal", reason)
	return r.Store.MarkGatewayDeliveryTerminal(ctx, namespace, id, owner, state, reason, now)
}

func (r *recordingStore) EnqueueGatewayMessage(ctx context.Context, request store.GatewayMessageEnqueue) (*store.GatewayDelivery, bool, error) {
	r.record("EnqueueGatewayMessage", request)
	return r.Store.EnqueueGatewayMessage(ctx, request)
}

func TestProviderReceivesOnlySanitizedGatewayText(t *testing.T) {
	secrets := protectedSecrets()
	openAI, github, bearer := secrets["OpenAI key"], secrets["GitHub token"], secrets["bearer value"]
	recorder := newRecordingStore(t)
	client := storageclienttest.NewEmbedded(t, recorder)
	ctx := t.Context()
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)

	event := store.GatewayEvent{
		ID: "gwe-1", Namespace: "tenant", NamespaceUID: "tenant-uid", GatewayUID: "gateway-uid", GatewayGeneration: 1,
		GatewayName: "chat", BindingName: "room", ExternalEventID: "external-1", ProtocolVersion: "v1",
		EventType: "message", AccountID: "account", ContextID: "context", SenderID: "sender",
		SenderDisplayName: "token is " + github, Text: "hello", SessionName: "session", TaskName: "task",
		StateMessage: "Authorization: Bearer " + bearer, Metadata: map[string]string{"note": "api_key=" + openAI},
		ExpiresAt: now.Add(time.Hour),
	}
	_, _, err := client.AdmitGatewayEvent(ctx, store.GatewayEventAdmission{Event: event, AppendUserMessage: true, PendingLimit: 10})
	require.NoError(t, err)
	_, err = client.GetGatewayEventDuplicate(ctx, &event, now)
	require.NoError(t, err)

	delivery := func(id string) store.GatewayDelivery {
		return store.GatewayDelivery{
			ID: id, IdempotencyID: id, Namespace: "tenant", NamespaceUID: "tenant-uid", GatewayUID: "gateway-uid",
			GatewayGeneration: 1, GatewayName: "chat", EventID: event.ID, Kind: "final", AccountID: "account",
			ContextID: "context", ReplyTarget: "target", Text: "reply", LastError: "token is " + github,
			ProviderMessageID: "api_key=" + openAI, Metadata: map[string]string{"note": "token is " + github},
			ExpiresAt: now.Add(time.Hour),
		}
	}
	created := delivery("gdl-created")
	_, _, _ = client.CreateGatewayDelivery(ctx, &created)
	require.Equal(t, "token is [REDACTED]", created.LastError, "the caller's record matches what the provider received")
	_ = client.RetryGatewayEvent(ctx, "tenant", event.ID, "owner", "api_key="+openAI, now)
	_ = client.ExpireGatewayEvent(ctx, "tenant", event.ID, "owner", "token is "+github, now)
	_, _, _ = client.ExpireGatewayEventWithDelivery(ctx, store.GatewayExpiryProjection{
		EventID: event.ID, Owner: "owner", Reason: "Authorization: Bearer " + bearer, Delivery: delivery("gdl-expired"), CompletedAt: now,
	})
	_ = client.MarkExpiredGatewayEventDeadLettered(ctx, "tenant", event.ID, "api_key="+openAI, now)
	_, _, _ = client.ProjectGatewayTerminal(ctx, store.GatewayTerminalProjection{
		EventID: event.ID, Delivery: delivery("gdl-final"), CompletedAt: now,
		Message: store.SessionMessage{ID: "message", Role: "assistant", Content: "done",
			Metadata: map[string]string{"note": "token is " + github}},
	})
	_ = client.MarkGatewayDeliveryDelivered(ctx, "tenant", "gdl-created", "owner", "api_key="+openAI, now)
	_ = client.ScheduleGatewayDeliveryRetry(ctx, "tenant", "gdl-created", "owner", "token is "+github, now)
	_ = client.MarkGatewayDeliveryTerminal(ctx, "tenant", "gdl-created", "owner", store.GatewayDeliveryFailed, "api_key="+openAI, now)
	_, _, _ = client.EnqueueGatewayMessage(ctx, store.GatewayMessageEnqueue{
		Namespace: "tenant", NamespaceUID: "tenant-uid", EventID: event.ID, TaskName: "task", TaskUID: "task-uid",
		RequestID: "request", Text: "progress: token is " + github, MaxMessages: 10, MaxAttempts: 3,
		Now: now, ExpiresAt: now.Add(time.Hour),
	})

	recorder.requireCalled(t,
		"AdmitGatewayEvent", "GetGatewayEventDuplicate", "CreateGatewayDelivery", "RetryGatewayEvent", "ExpireGatewayEvent",
		"ExpireGatewayEventWithDelivery", "MarkExpiredGatewayEventDeadLettered", "ProjectGatewayTerminal",
		"MarkGatewayDeliveryDelivered", "ScheduleGatewayDeliveryRetry", "MarkGatewayDeliveryTerminal",
		"EnqueueGatewayMessage",
	)
	recorder.requireNoSecret(t, secrets)
	recorder.requireReceived(t, "AdmitGatewayEvent", "Authorization:")
	recorder.requireReceived(t, "ProjectGatewayTerminal", "token is")
	recorder.requireReceived(t, "EnqueueGatewayMessage", "progress: token is")

	stored, err := client.GetGatewayEvent(ctx, "tenant", event.ID)
	require.NoError(t, err)
	require.Equal(t, "token is [REDACTED]", stored.SenderDisplayName)
	require.Equal(t, "api_key=[REDACTED]", stored.Metadata["note"])
}

type replyPolicyStore struct {
	*sqlite.Store
	admitted  store.GatewayEventAdmission
	candidate store.GatewayEvent
	projected store.GatewayTerminalProjection
}

func (s *replyPolicyStore) AdmitGatewayEvent(_ context.Context, admission store.GatewayEventAdmission) (*store.GatewayEvent, bool, error) {
	s.admitted = admission
	return &admission.Event, true, nil
}

func (s *replyPolicyStore) GetGatewayEventDuplicate(_ context.Context, candidate *store.GatewayEvent, _ time.Time) (*store.GatewayEvent, error) {
	s.candidate = *candidate
	return candidate, nil
}

func (s *replyPolicyStore) ProjectGatewayTerminal(_ context.Context, projection store.GatewayTerminalProjection) (*store.GatewayDelivery, bool, error) {
	s.projected = projection
	return nil, false, nil
}

func TestClientKeepsTheGatewayReplyPolicy(t *testing.T) {
	provider := &replyPolicyStore{Store: openSQLite(t)}
	client := storageclienttest.NewEmbedded(t, provider)
	secret := protectedSecrets()["GitHub token"]
	event := store.GatewayEvent{
		ID: "gwe-1", Namespace: "tenant", SenderDisplayName: "token is " + secret,
		ExplicitRepliesOnly: true, RoomLinkDigest: "sha256:" + strings.Repeat("a", 64),
	}
	requirePins := func(got store.GatewayEvent) {
		t.Helper()
		require.True(t, got.ExplicitRepliesOnly)
		require.Equal(t, event.RoomLinkDigest, got.RoomLinkDigest)
		require.Equal(t, "token is [REDACTED]", got.SenderDisplayName, "the event is still sanitized")
	}

	admitted, _, err := client.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{Event: event})
	require.NoError(t, err)
	requirePins(provider.admitted.Event)
	requirePins(*admitted)

	duplicate, err := client.GetGatewayEventDuplicate(t.Context(), &event, time.Now())
	require.NoError(t, err)
	requirePins(provider.candidate)
	requirePins(*duplicate)

	for _, suppress := range []bool{false, true} {
		delivery, _, err := client.ProjectGatewayTerminal(t.Context(), store.GatewayTerminalProjection{
			EventID: event.ID, SuppressDelivery: suppress,
			Message:  store.SessionMessage{ID: "message", Role: "assistant", Content: "done"},
			Delivery: store.GatewayDelivery{Namespace: "tenant", EventID: event.ID},
		})
		require.NoError(t, err)
		require.Nil(t, delivery, "a missing delivery passes through")
		require.Equal(t, suppress, provider.projected.SuppressDelivery)
	}
}

func TestClientRefusesInvalidGatewayMessageText(t *testing.T) {
	recorder := newRecordingStore(t)
	client := storageclienttest.NewEmbedded(t, recorder)
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	request := func(text string) store.GatewayMessageEnqueue {
		return store.GatewayMessageEnqueue{
			Namespace: "tenant", NamespaceUID: "tenant-uid", EventID: "gwe-1", TaskName: "task", TaskUID: "task-uid",
			RequestID: "request", Text: text, MaxMessages: 10, MaxAttempts: 3, Now: now, ExpiresAt: now.Add(time.Hour),
		}
	}
	for name, text := range map[string]string{
		"over the interim text limit": strings.Repeat("x", protocol.MaxInterimTextBytes+1),
		"not UTF-8":                   "progress \xff",
	} {
		_, _, err := client.EnqueueGatewayMessage(t.Context(), request(text))
		require.ErrorIs(t, err, store.ErrValidation, name)
	}
	require.Zero(t, recorder.calls["EnqueueGatewayMessage"], "refused text never reaches the provider")

	redacted := protocol.SanitizeMessage("progress: token is "+protectedSecrets()["GitHub token"], 0)
	_, _, _ = client.EnqueueGatewayMessage(t.Context(), request(redacted))
	require.Equal(t, 1, recorder.calls["EnqueueGatewayMessage"])
	var received []string
	for _, text := range recorder.texts {
		if text.method == "EnqueueGatewayMessage" {
			received = append(received, text.value)
		}
	}
	require.Contains(t, received, redacted, "text the service already redacted is unchanged")
}

func TestClientReplacesU0000InGatewayMessageText(t *testing.T) {
	recorder := newRecordingStore(t)
	client := storageclienttest.NewEmbedded(t, recorder)
	now := time.Date(2026, 6, 11, 10, 0, 0, 0, time.UTC)
	_, _, _ = client.EnqueueGatewayMessage(t.Context(), store.GatewayMessageEnqueue{
		Namespace: "tenant", NamespaceUID: "tenant-uid", EventID: "gwe-1", TaskName: "task", TaskUID: "task-uid",
		RequestID: "request", Text: "progress\x00done", MaxMessages: 10, MaxAttempts: 3, Now: now, ExpiresAt: now.Add(time.Hour),
	})
	var received []string
	for _, text := range recorder.texts {
		if text.method == "EnqueueGatewayMessage" {
			received = append(received, text.value)
		}
	}
	require.Contains(t, received, "progress\uFFFDdone")
}
