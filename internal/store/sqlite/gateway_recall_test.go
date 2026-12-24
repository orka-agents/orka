package sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

func recallThrough(t *testing.T, s *Store, event store.GatewayEvent, maxMessages int) []store.SessionMessage {
	t.Helper()
	messages, err := s.LoadTranscriptThrough(
		t.Context(), event.Namespace, event.SessionName, store.GatewayUserMessageID(event.ID), maxMessages,
	)
	require.NoError(t, err)
	return messages
}

func recalledContents(messages []store.SessionMessage) []string {
	contents := make([]string, 0, len(messages))
	for _, message := range messages {
		contents = append(contents, message.Content)
	}
	return contents
}

func enqueueRecallPost(
	t *testing.T, s *Store, event store.GatewayEvent, now time.Time, text string,
) *store.GatewayDelivery {
	t.Helper()
	request := messageEnqueue(event, now, text)
	request.Text = text
	return enqueueMessage(t, s, request)
}

func confirmRecallPost(t *testing.T, s *Store, delivery *store.GatewayDelivery, now time.Time) {
	t.Helper()
	claimMessageDelivery(t, s, now, delivery.ID)
	require.NoError(t, s.MarkGatewayDeliveryDelivered(
		t.Context(), delivery.Namespace, delivery.ID, "sender", "receipt-"+delivery.ID, now,
	))
}

func TestGatewayFollowUpRecallsConfirmedPosts(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	cause := enqueueRecallPost(t, s, first, now, "the rollout caused it")
	remedy := enqueueRecallPost(t, s, first, now, "roll it back")
	deliveredAt := now.Add(time.Second)
	confirmRecallPost(t, s, cause, deliveredAt)
	confirmRecallPost(t, s, remedy, deliveredAt)
	suppressGatewayTurn(t, s, first, now)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
	confirmRecallPost(t, s, enqueueRecallPost(t, s, next, now, "current answer"), deliveredAt)

	messages := recallThrough(t, s, next, 50)
	require.Equal(t, []string{first.Text, cause.Text, remedy.Text, "done", next.Text}, recalledContents(messages))
	require.Equal(t, store.SessionMessage{
		ID: "gateway:" + first.ID + ":message:" + cause.ID, Order: first.TranscriptOrder + 1,
		Role: "assistant", Content: cause.Text, SourceType: "gateway-delivery", SourceRef: cause.ID,
		Timestamp: messages[1].Timestamp,
	}, messages[1])
	require.True(t, deliveredAt.Equal(messages[1].Timestamp))
	require.Equal(t, store.GatewayUserMessageID(next.ID), messages[4].ID)

	require.Equal(t, []string{remedy.Text, "done", next.Text}, recalledContents(recallThrough(t, s, next, 3)))
	require.Equal(t, []string{next.Text}, recalledContents(recallThrough(t, s, next, 1)))
	require.Equal(t, []string{first.Text}, recalledContents(recallThrough(t, s, first, 50)))

	latest, err := s.LoadTranscript(ctx, next.Namespace, next.SessionName, 0)
	require.NoError(t, err)
	require.Equal(t, []string{
		first.Text, "done", next.Text,
	}, recalledContents(latest))

	session, err := s.GetSession(ctx, next.Namespace, next.SessionName)
	require.NoError(t, err)
	require.Equal(t, 3, session.MessageCount)
	require.Equal(t, []string{first.Text, "done", next.Text}, recalledContents(session.Messages))
}

func TestGatewayFollowUpOmitsUnconfirmedPosts(t *testing.T) {
	t.Parallel()
	terminal := func(state store.GatewayDeliveryState) func(*testing.T, *Store, *store.GatewayDelivery, time.Time) {
		return func(t *testing.T, s *Store, delivery *store.GatewayDelivery, now time.Time) {
			claimMessageDelivery(t, s, now, delivery.ID)
			require.NoError(t, s.MarkGatewayDeliveryTerminal(
				t.Context(), delivery.Namespace, delivery.ID, "sender", state, "not posted", now,
			))
		}
	}
	for name, settle := range map[string]func(*testing.T, *Store, *store.GatewayDelivery, time.Time){
		"pending": func(*testing.T, *Store, *store.GatewayDelivery, time.Time) {},
		"sending": func(t *testing.T, s *Store, delivery *store.GatewayDelivery, now time.Time) {
			claimMessageDelivery(t, s, now, delivery.ID)
		},
		"retry scheduled": func(t *testing.T, s *Store, delivery *store.GatewayDelivery, now time.Time) {
			claimMessageDelivery(t, s, now, delivery.ID)
			require.NoError(t, s.ScheduleGatewayDeliveryRetry(
				t.Context(), delivery.Namespace, delivery.ID, "sender", "unconfirmed", now.Add(time.Minute),
			))
		},
		"failed":        terminal(store.GatewayDeliveryFailed),
		"dead lettered": terminal(store.GatewayDeliveryDeadLettered),
		"expired":       terminal(store.GatewayDeliveryExpired),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
			settle(t, s, enqueueRecallPost(t, s, first, now, "unconfirmed answer"), now)
			require.NoError(t, s.SaveResult(t.Context(), first.Namespace, first.TaskName, []byte("private raw result")))
			suppressGatewayTurn(t, s, first, now)
			next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
			require.Equal(t, []string{first.Text, "done", next.Text}, recalledContents(recallThrough(t, s, next, 50)))
		})
	}
}

func TestGatewayFollowUpRecallsLateReceiptOnce(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	post := enqueueRecallPost(t, s, first, now, "late answer")
	claimMessageDelivery(t, s, now, post.ID)
	suppressGatewayTurn(t, s, first, now)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
	without := []string{first.Text, "done", next.Text}
	require.Equal(t, without, recalledContents(recallThrough(t, s, next, 50)))

	require.ErrorIs(t, s.MarkGatewayDeliveryDelivered(
		t.Context(), post.Namespace, post.ID, "stale", "receipt", now,
	), store.ErrConflict)
	require.Equal(t, without, recalledContents(recallThrough(t, s, next, 50)))

	for range 2 {
		require.NoError(t, s.MarkGatewayDeliveryDelivered(
			t.Context(), post.Namespace, post.ID, "sender", "receipt", now,
		))
		require.Equal(t, []string{first.Text, post.Text, "done", next.Text}, recalledContents(recallThrough(t, s, next, 50)))
	}
}

func TestGatewayFollowUpRecallsPostsBeforeAFailure(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "failed"), now)
	post := enqueueRecallPost(t, s, event, now, "partial answer")
	confirmRecallPost(t, s, post, now)
	_, _, err := s.ProjectGatewayTerminal(t.Context(), gatewayTerminal(event, now, gatewayDeliveryKindError, false))
	require.NoError(t, err)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "after-failure"), now)
	messages := recallThrough(t, s, next, 50)
	require.Equal(t, []string{event.Text, post.Text, "done", next.Text}, recalledContents(messages))
}

func TestGatewayInterimPostsStayOutOfUnpinnedHistory(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, testGatewayEvent(now, "plain"), now)
	confirmRecallPost(t, s, enqueueRecallPost(t, s, event, now, "progress update"), now)
	_, _, err := s.ProjectGatewayTerminal(t.Context(), gatewayTerminal(event, now, gatewayDeliveryKindFinal, false))
	require.NoError(t, err)
	next := startGatewayTurn(t, s, testGatewayEvent(now, "more"), now)
	messages := recallThrough(t, s, next, 50)
	require.Equal(t, []string{event.Text, "done", next.Text}, recalledContents(messages))
}

func TestGatewayPostRecallRequiresMatchingRoomGrants(t *testing.T) {
	t.Parallel()
	room := gatewayReplayPins{explicit: true, roomLinkDigest: testRoomLinkDigest}
	otherRoom := gatewayReplayPins{explicit: true, roomLinkDigest: testRoomLinkDigest + testDifferentIdentity}
	ordinary := gatewayReplayPins{explicit: true}
	unpinnedRoom := gatewayReplayPins{roomLinkDigest: testRoomLinkDigest}
	for name, test := range map[string]struct {
		earlier, current gatewayReplayPins
		recalled         bool
	}{
		"same room link":                      {earlier: room, current: room, recalled: true},
		"ordinary explicit replies":           {earlier: ordinary, current: ordinary},
		"ordinary post before a room link":    {earlier: ordinary, current: room},
		"room post before an ordinary turn":   {earlier: room, current: ordinary},
		"room post before an unpinned turn":   {earlier: room},
		"room link changed":                   {earlier: room, current: otherRoom},
		"current turn lacks explicit replies": {earlier: room, current: unpinnedRoom},
		"earlier turn lacks explicit replies": {earlier: unpinnedRoom, current: room},
		"neither turn has explicit replies":   {earlier: unpinnedRoom, current: unpinnedRoom},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			start := func(suffix string, pins gatewayReplayPins) store.GatewayEvent {
				event := pinnedGatewayEvent(now, suffix)
				event.ExplicitRepliesOnly = pins.explicit
				event.RoomLinkDigest = pins.roomLinkDigest
				return startGatewayTurn(t, s, event, now)
			}
			first := start("first", test.earlier)
			post := enqueueRecallPost(t, s, first, now, "posted answer")
			confirmRecallPost(t, s, post, now)
			_, _, err := s.ProjectGatewayTerminal(t.Context(),
				gatewayTerminal(first, now, gatewayDeliveryKindFinal, first.ExplicitRepliesOnly))
			require.NoError(t, err)
			next := start("second", test.current)

			want := []string{first.Text, "done", next.Text}
			if test.recalled {
				want = []string{first.Text, post.Text, "done", next.Text}
			}
			for _, maxMessages := range []int{0, 50} {
				require.Equal(t, want, recalledContents(recallThrough(t, s, next, maxMessages)))
			}
		})
	}
}

func TestGatewayPostRecallSkipsOtherRoomLinksBeforeLimiting(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	post := enqueueRecallPost(t, s, first, now, "linked answer")
	confirmRecallPost(t, s, post, now)
	suppressGatewayTurn(t, s, first, now)
	relinked := pinnedGatewayEvent(now, "relinked")
	relinked.RoomLinkDigest += testDifferentIdentity
	relinked = startGatewayTurn(t, s, relinked, now)
	for _, text := range []string{"other one", "other two", "other three", "other four", "other five"} {
		confirmRecallPost(t, s, enqueueRecallPost(t, s, relinked, now, text), now)
	}
	suppressGatewayTurn(t, s, relinked, now)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "restored"), now)

	require.Equal(t, []string{
		first.Text, post.Text, "done", relinked.Text, "done", next.Text,
	}, recalledContents(recallThrough(t, s, next, 50)))
	require.Equal(t, []string{
		post.Text, "done", relinked.Text, "done", next.Text,
	}, recalledContents(recallThrough(t, s, next, 5)))
}

func TestGatewayPostRecallStaysInItsSession(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	other := pinnedGatewayEvent(now, "elsewhere")
	other.SessionName += testDifferentIdentity
	other = startGatewayTurn(t, s, other, now)
	confirmRecallPost(t, s, enqueueRecallPost(t, s, other, now, "answer elsewhere"), now)
	suppressGatewayTurn(t, s, other, now)
	first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	suppressGatewayTurn(t, s, first, now)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
	require.Equal(t, []string{first.Text, "done", next.Text}, recalledContents(recallThrough(t, s, next, 50)))
}

func TestGatewayPostRecallRequiresAUserMessageCutoff(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
	post := enqueueRecallPost(t, s, first, now, "posted answer")
	confirmRecallPost(t, s, post, now)
	suppressGatewayTurn(t, s, first, now)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now, "second"), now)
	suppressGatewayTurn(t, s, next, now)
	require.Equal(t, []string{
		first.Text, post.Text, "done", next.Text,
	}, recalledContents(recallThrough(t, s, next, 50)))

	messages, err := s.LoadTranscriptThrough(
		t.Context(), next.Namespace, next.SessionName, store.GatewayAssistantMessageID(next.ID), 50,
	)
	require.NoError(t, err)
	require.Equal(t, []string{first.Text, "done", next.Text, "done"}, recalledContents(messages))
}

func TestGatewayPostRecallEndsWithRetention(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	event := startGatewayTurn(t, s, pinnedGatewayEvent(now, "retained"), now)
	confirmRecallPost(t, s, enqueueRecallPost(t, s, event, now, "answer"), now)
	suppressGatewayTurn(t, s, event, now)
	_, err := s.MaintainGatewayRecords(t.Context(), event.Namespace, now.Add(4*time.Hour), now.Add(2*time.Hour))
	require.NoError(t, err)
	next := startGatewayTurn(t, s, pinnedGatewayEvent(now.Add(5*time.Hour), "after-retention"), now.Add(5*time.Hour))
	require.Equal(t, []string{next.Text}, recalledContents(recallThrough(t, s, next, 50)))
}
