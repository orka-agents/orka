package sqlite

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

const testRoomLinkDigest = "room-link-digest"

func pinnedGatewayEvent(now time.Time, suffix string) store.GatewayEvent {
	event := testGatewayEvent(now, suffix)
	event.BindingUID = testGatewayBindingUID
	event.ExplicitRepliesOnly = true
	event.RoomLinkDigest = testRoomLinkDigest
	return event
}

func startGatewayTurn(t *testing.T, s *Store, event store.GatewayEvent, now time.Time) store.GatewayEvent {
	t.Helper()
	ctx := t.Context()
	_, created, err := s.AdmitGatewayEvent(ctx, store.GatewayEventAdmission{Event: event, AppendUserMessage: true, PendingLimit: 100})
	require.NoError(t, err)
	require.True(t, created)
	claimed, err := s.ClaimNextGatewayEvent(ctx, event.Namespace, "dispatcher", now, time.Minute)
	require.NoError(t, err)
	require.Equal(t, event.ID, claimed.ID)
	require.Equal(t, event.ExplicitRepliesOnly, claimed.ExplicitRepliesOnly)
	require.Equal(t, event.RoomLinkDigest, claimed.RoomLinkDigest)
	require.NoError(t, s.MarkGatewayEventTaskCreated(ctx, event.Namespace, event.ID, event.TaskName, "uid-"+event.ID, "dispatcher", now))
	started, err := s.GetGatewayEvent(ctx, event.Namespace, event.ID)
	require.NoError(t, err)
	return *started
}

func gatewayTerminal(event store.GatewayEvent, now time.Time, kind string, suppress bool) store.GatewayTerminalProjection {
	projection := messageTerminal(event, now, kind)
	projection.Delivery.ID = "terminal-" + event.ID
	projection.Delivery.IdempotencyID = projection.Delivery.ID
	projection.Message.Metadata = map[string]string{
		"deliveryId": projection.Delivery.ID, "providerMessageId": "provider", "taskName": event.TaskName,
	}
	projection.SuppressDelivery = suppress
	return projection
}

func suppressGatewayTurn(t *testing.T, s *Store, event store.GatewayEvent, now time.Time) store.GatewayTerminalProjection {
	t.Helper()
	projection := gatewayTerminal(event, now, gatewayDeliveryKindFinal, true)
	delivery, created, err := s.ProjectGatewayTerminal(t.Context(), projection)
	require.NoError(t, err)
	require.False(t, created)
	require.Nil(t, delivery)
	return projection
}

func gatewayRowCount(t *testing.T, s *Store, table string) int {
	t.Helper()
	var count int
	require.NoError(t, s.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table).Scan(&count))
	return count
}

func requireGatewayTurnUntouched(t *testing.T, s *Store, event store.GatewayEvent) {
	t.Helper()
	after, err := s.GetGatewayEvent(t.Context(), event.Namespace, event.ID)
	require.NoError(t, err)
	require.Equal(t, event, *after)
	session, err := s.GetSession(t.Context(), event.Namespace, event.SessionName)
	require.NoError(t, err)
	require.Equal(t, event.TaskName, session.ActiveTask)
	require.Len(t, session.Messages, 1)
	require.Zero(t, gatewayRowCount(t, s, "gateway_deliveries"))
}

func TestGatewayExplicitRepliesPinIsStoredWithTheAdmittedEvent(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := pinnedGatewayEvent(now, "pinned")
	admission := store.GatewayEventAdmission{Event: event, AppendUserMessage: true, PendingLimit: 100}
	admitted, created, err := s.AdmitGatewayEvent(ctx, admission)
	require.NoError(t, err)
	require.True(t, created)
	require.True(t, admitted.ExplicitRepliesOnly)
	require.Equal(t, testRoomLinkDigest, admitted.RoomLinkDigest)

	admission.Event.ExplicitRepliesOnly = false
	admission.Event.RoomLinkDigest = "changed"
	duplicate, created, err := s.AdmitGatewayEvent(ctx, admission)
	require.NoError(t, err)
	require.False(t, created)
	require.True(t, duplicate.ExplicitRepliesOnly, "a redelivered event keeps the setting it was admitted with")
	require.Equal(t, testRoomLinkDigest, duplicate.RoomLinkDigest)

	listed, err := s.ListGatewayEvents(ctx, store.GatewayEventFilter{Namespace: event.Namespace})
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.True(t, listed[0].ExplicitRepliesOnly)
	require.Equal(t, testRoomLinkDigest, listed[0].RoomLinkDigest)

	plain := testGatewayEvent(now, "plain")
	plain.SessionName = "plain-session"
	stored, _, err := s.AdmitGatewayEvent(ctx, store.GatewayEventAdmission{Event: plain, AppendUserMessage: true, PendingLimit: 100})
	require.NoError(t, err)
	require.False(t, stored.ExplicitRepliesOnly)
	require.Empty(t, stored.RoomLinkDigest)
}

func TestGatewaySuppressedSuccessCompletesWithoutADelivery(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "hidden"), now)
	projection := suppressGatewayTurn(t, s, event, now)
	require.Equal(t, projection.Delivery.ID, projection.Message.Metadata["deliveryId"], "the caller's metadata is not modified")

	for range 2 {
		completed, err := s.GetGatewayEvent(ctx, event.Namespace, event.ID)
		require.NoError(t, err)
		require.Equal(t, store.GatewayEventCompleted, completed.State)
		require.NotNil(t, completed.CompletedAt)
		require.Empty(t, completed.DeliveryID)
		require.Empty(t, completed.ProviderMessageID)
		require.Zero(t, gatewayRowCount(t, s, "gateway_deliveries"))
		require.Zero(t, gatewayRowCount(t, s, "execution_events"))
		session, err := s.GetSession(ctx, event.Namespace, event.SessionName)
		require.NoError(t, err)
		require.Empty(t, session.ActiveTask)
		require.Empty(t, session.ActiveTaskUID)
		require.Equal(t, 2, session.MessageCount)
		require.Len(t, session.Messages, 2)
		require.Equal(t, projection.Message.Content, session.Messages[1].Content)
		require.Equal(t, map[string]string{
			"taskName": event.TaskName, gatewayDeliverySuppressedMetadataKey: gatewayDeliverySuppressedValue,
		}, session.Messages[1].Metadata)
		_, err = s.ClaimNextGatewayDelivery(ctx, event.Namespace, "sender", now, time.Minute)
		require.ErrorIs(t, err, store.ErrNotFound)

		delivery, created, err := s.ProjectGatewayTerminal(ctx, projection)
		require.NoError(t, err)
		require.False(t, created)
		require.Nil(t, delivery)
	}

	changed := projection
	changed.Message.Content = "different"
	changed.Delivery.Text = "different"
	_, _, err := s.ProjectGatewayTerminal(ctx, changed)
	require.ErrorIs(t, err, store.ErrDuplicateMismatch)

	startGatewayTurn(t, s, pinnedGatewayEvent(now, "next"), now)
}

func TestGatewaySuppressionRejectsUnsafeProjections(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		pinned   bool
		kind     string
		suppress bool
		want     error
	}{
		"suppressed success without a pin": {kind: gatewayDeliveryKindFinal, suppress: true, want: store.ErrValidation},
		"suppressed failure without a pin": {kind: gatewayDeliveryKindError, suppress: true, want: store.ErrValidation},
		"suppressed failure":               {pinned: true, kind: gatewayDeliveryKindError, suppress: true, want: store.ErrValidation},
		"stale writer exposes success":     {pinned: true, kind: gatewayDeliveryKindFinal, want: store.ErrConflict},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			input := pinnedGatewayEvent(now, "turn")
			input.ExplicitRepliesOnly = test.pinned
			event := startGatewayTurn(t, s, input, now)
			delivery, created, err := s.ProjectGatewayTerminal(t.Context(), gatewayTerminal(event, now, test.kind, test.suppress))
			require.ErrorIs(t, err, test.want)
			require.False(t, created)
			require.Nil(t, delivery)
			requireGatewayTurnUntouched(t, s, event)
		})
	}
}

func TestGatewaySuppressedResultCannotBeDeliveredLater(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "hidden"), now)
	final := gatewayTerminal(event, now, gatewayDeliveryKindFinal, false)
	_, _, err := s.CreateGatewayDelivery(ctx, &final.Delivery)
	require.ErrorIs(t, err, store.ErrConflict)
	requireGatewayTurnUntouched(t, s, event)

	suppressGatewayTurn(t, s, event, now)
	_, _, err = s.ProjectGatewayTerminal(ctx, gatewayTerminal(event, now, gatewayDeliveryKindFinal, false))
	require.ErrorIs(t, err, store.ErrConflict)
	failure := gatewayTerminal(event, now, gatewayDeliveryKindError, false)
	_, _, err = s.ProjectGatewayTerminal(ctx, failure)
	require.ErrorIs(t, err, store.ErrDuplicateMismatch)
	for _, kind := range []string{gatewayDeliveryKindFinal, gatewayDeliveryKindError} {
		projection := gatewayTerminal(event, now, kind, false)
		_, _, err = s.CreateGatewayDelivery(ctx, &projection.Delivery)
		require.ErrorIs(t, err, store.ErrConflict, kind)
	}
	require.Zero(t, gatewayRowCount(t, s, "gateway_deliveries"))
}

func TestGatewayPinnedFailureIsStillDelivered(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "failed"), now)
	projection := gatewayTerminal(event, now, gatewayDeliveryKindError, false)
	delivery, created, err := s.ProjectGatewayTerminal(ctx, projection)
	require.NoError(t, err)
	require.True(t, created)
	replay, created, err := s.ProjectGatewayTerminal(ctx, projection)
	require.NoError(t, err)
	require.False(t, created)
	require.Equal(t, delivery.ID, replay.ID)
	_, _, err = s.ProjectGatewayTerminal(ctx, gatewayTerminal(event, now, gatewayDeliveryKindFinal, true))
	require.ErrorIs(t, err, store.ErrDuplicateMismatch, "a delivered failure cannot be replayed as a hidden success")
	claimMessageDelivery(t, s, now, delivery.ID)
}

func TestGatewayUnpinnedSuccessIsStillDelivered(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, testGatewayEvent(now, "plain"), now)
	projection := gatewayTerminal(event, now, gatewayDeliveryKindFinal, false)
	delivery, created, err := s.ProjectGatewayTerminal(ctx, projection)
	require.NoError(t, err)
	require.True(t, created)
	completed, err := s.GetGatewayEvent(ctx, event.Namespace, event.ID)
	require.NoError(t, err)
	require.Equal(t, delivery.ID, completed.DeliveryID)
	session, err := s.GetSession(ctx, event.Namespace, event.SessionName)
	require.NoError(t, err)
	require.Len(t, session.Messages, 2)
	require.Equal(t, projection.Message.Metadata, session.Messages[1].Metadata)
	claimMessageDelivery(t, s, now, delivery.ID)
}

func TestGatewaySuppressionKeepsExplicitPostsAndClosesTheirRetryWindow(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	post := enqueueMessage(t, s, messageEnqueue(event, now, "post"))
	suppressGatewayTurn(t, s, event, now)
	fail := func() {
		claimMessageDelivery(t, s, now, post.ID)
		require.NoError(t, s.MarkGatewayDeliveryTerminal(ctx, event.Namespace, post.ID, "sender", store.GatewayDeliveryFailed, "failed", now))
	}
	fail()
	completed, err := s.GetGatewayEvent(ctx, event.Namespace, event.ID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayEventCompleted, completed.State, "a failed post does not reopen the turn")
	require.Empty(t, completed.DeliveryID)

	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
	later := enqueueMessage(t, s, messageEnqueue(next, now, "later"))
	_, err = s.RetryGatewayDelivery(ctx, event.Namespace, post.ID, now, now.Add(time.Hour))
	require.NoError(t, err, "nothing from the later turn has been sent")
	fail()
	claimMessageDelivery(t, s, now, later.ID)
	_, err = s.RetryGatewayDelivery(ctx, event.Namespace, post.ID, now, now.Add(time.Hour))
	require.ErrorIs(t, err, store.ErrConflict)
}

func TestGatewaySuppressedEventIsCompactedByRetention(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "hidden"), now)
	suppressGatewayTurn(t, s, event, now)
	result, err := s.MaintainGatewayRecords(t.Context(), event.Namespace, now.Add(4*time.Hour), now.Add(2*time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, result.DeletedEvents)
	require.Equal(t, 1, result.UpsertedTombstones)
	require.Zero(t, result.DeletedDeliveries)
}

func TestGatewaySuppressionIsAtomic(t *testing.T) {
	t.Parallel()
	s := setupDiskStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "hidden"), now)
	rollback := errors.New("rollback")
	err := s.withTaskDataTransaction(t.Context(), func(ctx context.Context) error {
		if _, _, err := s.ProjectGatewayTerminal(ctx, gatewayTerminal(event, now, gatewayDeliveryKindFinal, true)); err != nil {
			return err
		}
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	requireGatewayTurnUntouched(t, s, event)
	suppressGatewayTurn(t, s, event, now)
}

func TestGatewaySuppressedOperationReplaysFromItsReceipt(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	dataset := advanceTestEpoch(t, s, testWriteFence)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "hidden"), now)
	projection := gatewayTerminal(event, now, gatewayDeliveryKindFinal, true)
	ctx, _ := testEnvelope(t, t.Context(), dataset, "ProjectGatewayTerminal", time.Now().UTC(), projection)
	for range 2 {
		delivery, created, err := s.ProjectGatewayTerminal(ctx, projection)
		require.NoError(t, err)
		require.False(t, created)
		require.Nil(t, delivery)
	}
	require.Zero(t, gatewayRowCount(t, s, "gateway_deliveries"))
}
