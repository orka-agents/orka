package sqlite

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
)

type gatewayReplayPins struct {
	name           string
	explicit       bool
	roomLinkDigest string
}

func retainedGatewayReplayPins() []gatewayReplayPins {
	return []gatewayReplayPins{
		{name: "unchanged", explicit: true, roomLinkDigest: testRoomLinkDigest},
		{name: "both removed"},
		{name: "explicit replies removed", roomLinkDigest: testRoomLinkDigest},
		{name: "room link removed", explicit: true},
		{name: "room link changed", explicit: true, roomLinkDigest: testRoomLinkDigest + testDifferentIdentity},
	}
}

func retainedGatewayRoomEvent(now time.Time) store.GatewayEvent {
	event := pinnedGatewayEvent(now, "replayed")
	event.ThreadID = "thread"
	return event
}

func reboundGatewayRoomEvent(now time.Time, pins gatewayReplayPins) store.GatewayEvent {
	event := retainedGatewayRoomEvent(now)
	event.BindingUID += testDifferentIdentity
	event.BindingGeneration++
	event.AgentUID += testDifferentIdentity
	event.SessionName += testDifferentIdentity
	event.TaskName += testDifferentIdentity
	event.ExplicitRepliesOnly = pins.explicit
	event.RoomLinkDigest = pins.roomLinkDigest
	return event
}

func gatewayReplayRowCounts(t *testing.T, s *Store) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for _, table := range []string{
		"gateway_events", "gateway_deliveries", "gateway_event_tombstones", "gateway_task_cleanup_receipts",
		"sessions", "session_messages", "session_turns", "session_cleanup_intents", "session_cleanup_completions",
		"execution_events",
	} {
		counts[table] = gatewayRowCount(t, s, table)
	}
	return counts
}

func requireRetainedGatewayReplay(t *testing.T, original store.GatewayEvent, replay *store.GatewayEvent, err error) {
	t.Helper()
	require.NoError(t, err)
	require.NotNil(t, replay)
	require.Equal(t, original.ID, replay.ID)
	require.Equal(t, store.GatewayEventCompleted, replay.State)
	require.Equal(t, original.SessionName, replay.SessionName)
	require.Equal(t, original.TranscriptOrder, replay.TranscriptOrder)
	require.Empty(t, replay.TaskUID)
	require.Empty(t, replay.DeliveryID)
}

func requireNoGatewayReplayWork(t *testing.T, s *Store, original, candidate store.GatewayEvent, now time.Time) {
	t.Helper()
	ctx := t.Context()
	_, err := s.GetGatewayEvent(ctx, original.Namespace, original.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.ClaimNextGatewayEvent(ctx, original.Namespace, "dispatcher", now, time.Minute)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.ClaimNextGatewayDelivery(ctx, original.Namespace, "sender", now, time.Minute)
	require.ErrorIs(t, err, store.ErrNotFound)
	for _, taskName := range []string{original.TaskName, candidate.TaskName} {
		_, err = s.GetGatewayEventForTask(ctx, original.Namespace, taskName, original.TaskUID)
		require.ErrorIs(t, err, store.ErrNotFound)
	}
	_, err = s.GetSession(ctx, candidate.Namespace, candidate.SessionName)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestGatewayReplayPinsCannotChangePostRecall(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name           string
		roomLinkDigest string
		recalled       bool
	}{
		{name: "room link", roomLinkDigest: testRoomLinkDigest, recalled: true},
		{name: "ordinary explicit replies"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			first := startGatewayTurn(t, s, pinnedGatewayEvent(now, "first"), now)
			post := enqueueRecallPost(t, s, first, now, "posted answer")
			confirmRecallPost(t, s, post, now)
			suppressGatewayTurn(t, s, first, now)
			input := retainedGatewayRoomEvent(now)
			input.RoomLinkDigest = test.roomLinkDigest
			current := startGatewayTurn(t, s, input, now)

			requireRecallAfterReplays := func(want []string) {
				t.Helper()
				require.Equal(t, want, recalledContents(recallThrough(t, s, current, 50)))
				for _, pins := range retainedGatewayReplayPins() {
					replay, created, err := s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
						Event: reboundGatewayRoomEvent(now, pins), AppendUserMessage: true, PendingLimit: 100,
					})
					require.NoError(t, err, pins.name)
					require.False(t, created, pins.name)
					require.Equal(t, current.ID, replay.ID, pins.name)
					require.Equal(t, want, recalledContents(recallThrough(t, s, current, 50)), pins.name)
				}
			}
			without := []string{first.Text, "done", current.Text}
			want := without
			if test.recalled {
				want = []string{first.Text, post.Text, "done", current.Text}
			}
			requireRecallAfterReplays(want)

			_, err := s.db.ExecContext(t.Context(), `DELETE FROM gateway_events WHERE namespace = ? AND id = ?`,
				current.Namespace, current.ID)
			require.NoError(t, err)
			requireRecallAfterReplays(without)
			require.Equal(t, 1, gatewayRowCount(t, s, "gateway_events"))
		})
	}
}

func TestGatewayRetainedRoomReplayIgnoresCandidatePins(t *testing.T) {
	t.Parallel()
	for _, path := range []struct {
		name       string
		tombstones int
		retire     func(*testing.T, *Store, store.GatewayEvent, time.Time)
	}{
		{
			name: "compacted", tombstones: 1,
			retire: func(t *testing.T, s *Store, event store.GatewayEvent, now time.Time) {
				t.Helper()
				result, err := s.MaintainGatewayRecords(t.Context(), event.Namespace, now.Add(4*time.Hour), now.Add(2*time.Hour))
				require.NoError(t, err)
				require.Equal(t, 1, result.DeletedEvents)
				require.Equal(t, 1, result.UpsertedTombstones)
			},
		},
		{
			name: "canonical history only",
			retire: func(t *testing.T, s *Store, event store.GatewayEvent, _ time.Time) {
				t.Helper()
				_, err := s.db.ExecContext(t.Context(), `DELETE FROM gateway_events WHERE namespace = ? AND id = ?`,
					event.Namespace, event.ID)
				require.NoError(t, err)
				session, err := s.GetSession(t.Context(), event.Namespace, event.SessionName)
				require.NoError(t, err)
				require.Empty(t, session.ActiveTask)
				require.Len(t, session.Messages, 2)
			},
		},
	} {
		t.Run(path.name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			original := startGatewayTurn(t, s, retainedGatewayRoomEvent(now), now)
			suppressGatewayTurn(t, s, original, now)
			path.retire(t, s, original, now)
			require.Equal(t, path.tombstones, gatewayRowCount(t, s, "gateway_event_tombstones"))
			require.Zero(t, gatewayRowCount(t, s, "gateway_events"))
			require.Zero(t, gatewayRowCount(t, s, "gateway_deliveries"))

			replayAt := now.Add(5 * time.Hour)
			before := gatewayReplayRowCounts(t, s)
			sessionBefore, sessionErrBefore := s.GetSession(t.Context(), original.Namespace, original.SessionName)
			requireUnchanged := func(t *testing.T) {
				t.Helper()
				require.Equal(t, before, gatewayReplayRowCounts(t, s))
				session, err := s.GetSession(t.Context(), original.Namespace, original.SessionName)
				require.Equal(t, sessionErrBefore, err)
				require.Equal(t, sessionBefore, session)
			}

			for _, pins := range retainedGatewayReplayPins()[:2] {
				t.Run(pins.name, func(t *testing.T) {
					ctx := t.Context()
					candidate := reboundGatewayRoomEvent(replayAt, pins)
					duplicate, err := s.GetGatewayEventDuplicate(ctx, &candidate, replayAt)
					requireRetainedGatewayReplay(t, original, duplicate, err)
					for _, appendUserMessage := range []bool{true, false} {
						admission := store.GatewayEventAdmission{
							Event: candidate, AppendUserMessage: appendUserMessage, PendingLimit: 100,
						}
						replay, created, err := s.AdmitGatewayEvent(ctx, admission)
						requireRetainedGatewayReplay(t, original, replay, err)
						require.False(t, created)

						admission.Event.Text = testChangedEnvelope
						_, created, err = s.AdmitGatewayEvent(ctx, admission)
						require.ErrorIs(t, err, store.ErrDuplicateMismatch)
						require.False(t, created)
					}
					changed := candidate
					changed.Text = testChangedEnvelope
					_, err = s.GetGatewayEventDuplicate(ctx, &changed, replayAt)
					require.ErrorIs(t, err, store.ErrDuplicateMismatch)

					requireNoGatewayReplayWork(t, s, original, candidate, replayAt)
					requireUnchanged(t)
				})
			}

			for _, suppress := range []bool{true, false} {
				_, created, err := s.ProjectGatewayTerminal(t.Context(),
					gatewayTerminal(original, replayAt, gatewayDeliveryKindFinal, suppress))
				require.ErrorIs(t, err, store.ErrNotFound)
				require.False(t, created)
			}
			_, created, err := s.EnqueueGatewayMessage(t.Context(), messageEnqueue(original, replayAt, "late-post"))
			require.ErrorIs(t, err, store.ErrNotFound)
			require.False(t, created)
			requireUnchanged(t)
		})
	}
}
