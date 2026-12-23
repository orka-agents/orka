package sqlite

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	"github.com/stretchr/testify/require"
)

func gatewayRoomTestEvent(now time.Time, suffix string) store.GatewayEvent {
	event := testGatewayEvent(now, suffix)
	event.RoomLinkDigest = "room-link-digest"
	event.ThreadID = "thread-" + suffix
	event.SessionName = "room-session-" + suffix
	return event
}

func admitGatewayRoomTestEvent(t *testing.T, s *Store, event store.GatewayEvent) (*store.GatewayEvent, bool, error) {
	t.Helper()
	return s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
		Event: event, AppendUserMessage: true, PendingLimit: 100,
	})
}

func requireGatewayRoomAccepted(t *testing.T, s *Store, event store.GatewayEvent) {
	t.Helper()
	got, created, err := admitGatewayRoomTestEvent(t, s, event)
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, store.GatewayEventQueued, got.State)
}

func requireGatewayRoomRefused(t *testing.T, s *Store, event store.GatewayEvent) {
	t.Helper()
	got, created, err := admitGatewayRoomTestEvent(t, s, event)
	require.ErrorIs(t, err, store.ErrCapacity)
	require.False(t, created)
	require.Nil(t, got)
	_, err = s.GetGatewayEvent(t.Context(), event.Namespace, event.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = s.GetSession(t.Context(), event.Namespace, event.SessionName)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func setGatewayRoomTestState(t *testing.T, s *Store, event store.GatewayEvent, state store.GatewayEventState) {
	t.Helper()
	_, err := s.db.ExecContext(t.Context(), `UPDATE gateway_events SET state = ? WHERE namespace = ? AND id = ?`,
		state, event.Namespace, event.ID)
	require.NoError(t, err)
}

func TestGatewayRoomSenderPendingLimit(t *testing.T) {
	t.Parallel()
	for _, state := range []store.GatewayEventState{
		store.GatewayEventAccepted, store.GatewayEventQueued,
		store.GatewayEventDispatching, store.GatewayEventTaskCreated,
	} {
		t.Run(string(state), func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			first := gatewayRoomTestEvent(now, "first")
			requireGatewayRoomAccepted(t, s, first)
			requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, "second"))
			setGatewayRoomTestState(t, s, first, state)

			later := now.Add(2 * gatewayRoomSenderWindow)
			third := gatewayRoomTestEvent(later, "third")
			requireGatewayRoomRefused(t, s, third)
			setGatewayRoomTestState(t, s, first, store.GatewayEventCompleted)
			requireGatewayRoomAccepted(t, s, third)
			requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(later, "fourth"))
		})
	}
}

func TestGatewayRoomSenderWindowSurvivesRestart(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "room.db")
	db, err := NewDB(path)
	require.NoError(t, err)
	s := NewStore(db, path)
	start := time.Now().UTC().Truncate(time.Second)
	terminal := []store.GatewayEventState{
		store.GatewayEventCompleted, store.GatewayEventExpired, store.GatewayEventDeadLettered,
	}
	for i := range gatewayRoomSenderWindowLimit {
		event := gatewayRoomTestEvent(start.Add(time.Duration(i)*time.Second), fmt.Sprint(i))
		requireGatewayRoomAccepted(t, s, event)
		setGatewayRoomTestState(t, s, event, terminal[i%len(terminal)])
	}
	require.NoError(t, db.Close())
	db, err = NewDB(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	s = NewStore(db, path)

	requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(start.Add(time.Minute), "over"))
	requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(start.Add(gatewayRoomSenderWindow-time.Second), "over"))
	requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(start.Add(gatewayRoomSenderWindow), "over"))
	requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(start.Add(gatewayRoomSenderWindow), "next"))
}

func TestGatewayRoomSenderLimitPreservesDuplicates(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	retained := gatewayRoomTestEvent(now, "retained")
	requireGatewayRoomAccepted(t, s, retained)
	_, err := s.db.ExecContext(t.Context(), `DELETE FROM gateway_events WHERE namespace = ? AND id = ?`,
		retained.Namespace, retained.ID)
	require.NoError(t, err)
	stored := gatewayRoomTestEvent(now, "stored")
	requireGatewayRoomAccepted(t, s, stored)
	requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, "last"))
	requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(now, "over"))

	for _, event := range []store.GatewayEvent{retained, stored} {
		got, created, err := admitGatewayRoomTestEvent(t, s, event)
		require.NoError(t, err)
		require.False(t, created)
		require.Equal(t, event.ID, got.ID)
	}
	stored.Text = testChangedEnvelope
	_, _, err = admitGatewayRoomTestEvent(t, s, stored)
	require.ErrorIs(t, err, store.ErrDuplicateMismatch)
}

func TestGatewayRoomSenderLimitScope(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		mutate  func(*store.GatewayEvent)
		refused bool
	}{
		{"sender", func(e *store.GatewayEvent) { e.SenderID += testDifferentIdentity }, false},
		{"context", func(e *store.GatewayEvent) { e.ContextID += testDifferentIdentity }, false},
		{"account", func(e *store.GatewayEvent) { e.AccountID += testDifferentIdentity }, false},
		{"gateway", func(e *store.GatewayEvent) { e.GatewayUID += testDifferentIdentity }, false},
		{"namespace", func(e *store.GatewayEvent) { e.Namespace += testDifferentIdentity }, false},
		{"ordinary event", func(e *store.GatewayEvent) { e.RoomLinkDigest = "" }, false},
		{"thread", func(e *store.GatewayEvent) { e.ThreadID += testDifferentIdentity }, true},
		{"display name", func(e *store.GatewayEvent) { e.SenderDisplayName = "Someone else" }, true},
		{"link digest", func(e *store.GatewayEvent) { e.RoomLinkDigest += testDifferentIdentity }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			s := setupTestStore(t)
			now := time.Now().UTC().Truncate(time.Second)
			for i := range gatewayRoomSenderPendingLimit {
				requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, fmt.Sprint(i)))
			}
			event := gatewayRoomTestEvent(now, "candidate")
			test.mutate(&event)
			if test.refused {
				requireGatewayRoomRefused(t, s, event)
				return
			}
			requireGatewayRoomAccepted(t, s, event)
		})
	}
}

func TestGatewayOrdinaryEventsHaveNoRoomSenderLimit(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i := range gatewayRoomSenderWindowLimit + 1 {
		event := gatewayRoomTestEvent(now, fmt.Sprint(i))
		event.RoomLinkDigest = ""
		requireGatewayRoomAccepted(t, s, event)
	}
}

func TestGatewayRoomSenderLimitChargesOnlyAcceptedTurns(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	busy := gatewayRoomTestEvent(now, "busy")
	busy.SenderID += testDifferentIdentity
	requireGatewayRoomAccepted(t, s, busy)
	for i := range gatewayRoomSenderWindowLimit {
		overflow := gatewayRoomTestEvent(now, fmt.Sprintf("overflow-%d", i))
		overflow.SessionName = busy.SessionName
		got, created, err := s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
			Event: overflow, AppendUserMessage: true, PendingLimit: 1,
		})
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, store.GatewayEventDeadLettered, got.State)

		got, created, err = s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
			Event: gatewayRoomTestEvent(now, fmt.Sprintf("rejected-%d", i)),
		})
		require.NoError(t, err)
		require.True(t, created)
		require.Equal(t, store.GatewayEventRejected, got.State)
	}
	requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, "first"))
	requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, "second"))
	requireGatewayRoomRefused(t, s, gatewayRoomTestEvent(now, "third"))

	got, created, err := s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
		Event: gatewayRoomTestEvent(now, "rejected-at-limit"),
	})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, store.GatewayEventRejected, got.State)
}

func TestGatewayRoomSenderLimitConcurrentLastSlot(t *testing.T) {
	t.Parallel()
	s := setupTestStore(t)
	now := time.Now().UTC().Truncate(time.Second)
	requireGatewayRoomAccepted(t, s, gatewayRoomTestEvent(now, "held"))
	const callers = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make(chan error, callers)
	for i := range callers {
		wg.Go(func() {
			<-start
			_, _, err := s.AdmitGatewayEvent(t.Context(), store.GatewayEventAdmission{
				Event: gatewayRoomTestEvent(now, fmt.Sprintf("racer-%d", i)), AppendUserMessage: true, PendingLimit: 100,
			})
			results <- err
		})
	}
	close(start)
	wg.Wait()
	close(results)
	accepted, refused := 0, 0
	for err := range results {
		switch {
		case err == nil:
			accepted++
		case errors.Is(err, store.ErrCapacity):
			refused++
		default:
			t.Fatal(err)
		}
	}
	require.Equal(t, 1, accepted)
	require.Equal(t, callers-1, refused)
}
