package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

func reclaimGatewaySession(t *testing.T, db *sqlite.Store, name string) {
	t.Helper()
	cutoff := time.Now().UTC().Add(time.Hour)
	for range 3 {
		_, err := db.MaintainGatewayRecords(t.Context(), "default", cutoff, cutoff)
		require.NoError(t, err)
	}
	_, err := db.GetSession(t.Context(), "default", name)
	require.ErrorIs(t, err, store.ErrNotFound)
}

func dispatchCheckedEvent(t *testing.T, f *checkedDeliveryFixture, externalID string) *store.GatewayEvent {
	t.Helper()
	body := bytes.ReplaceAll(checkedDeliveryEventBody(t, "user-1"), []byte("checked-event"), []byte(externalID))
	accepted, err := f.service.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", body)
	require.NoError(t, err)
	require.NoError(t, f.service.DispatchOnce(t.Context()))
	event, err := f.db.GetGatewayEvent(t.Context(), "default", accepted.EventID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayEventTaskCreated, event.State, event.StateMessage)
	return event
}

func TestCheckedThreadContinuesAfterItsSessionIsReclaimed(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	routeName := f.event.SessionName
	for _, externalID := range []string{"second-event", "third-event"} {
		f.queue(t, protocol.DeliveryKindFinal)
		require.NoError(t, f.service.DeliverOnce(t.Context()))
		reclaimGatewaySession(t, f.db, f.event.SessionName)
		f.event = dispatchCheckedEvent(t, f, externalID)
		require.NotEqual(t, routeName, f.event.SessionName)
		f.task = &corev1alpha1.Task{}
		require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: f.event.TaskName}, f.task))
	}
}

func TestRoomKeepsItsProtectionsAfterItsSessionIsReclaimed(t *testing.T) {
	s, db, adapter := newCheckedDeliveryService(t)
	attachStoredRoom(t, s, db)
	f := &checkedDeliveryFixture{service: s, db: db, adapter: adapter}
	startRoomTurn(t, f)
	require.NoError(t, db.SaveResult(t.Context(), f.task.Namespace, f.task.Name, []byte("private notes")))
	f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	require.NoError(t, s.Client.Status().Update(t.Context(), f.task))
	require.NoError(t, s.ProjectTerminals(t.Context()))
	reclaimGatewaySession(t, db, f.event.SessionName)

	next := dispatchCheckedEvent(t, f, "second-event")
	require.NotEqual(t, f.event.SessionName, next.SessionName)
	task := &corev1alpha1.Task{}
	require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: next.TaskName}, task))
	require.True(t, IsRoomTask(task))
	link := s.roomFor("default", "chat").link
	require.NoError(t, s.ValidateRoomStart(t.Context(), task, link.AgentUID, link.AgentGeneration))
}

type cleanupCompletionFunc func(name string) (*store.SessionCleanupCompletion, error)

func (f cleanupCompletionFunc) GetSessionCleanupCompletion(_ context.Context, _, name string) (*store.SessionCleanupCompletion, error) {
	return f(name)
}

func TestCheckedRouteRejectsUnprovenSessionContinuations(t *testing.T) {
	service, object, event := newCheckedRouteFixture(t)
	routeName := event.SessionName
	completion := func(gatewayUID string) *store.SessionCleanupCompletion {
		id, digest := store.GatewaySessionCleanupOperation(event.Namespace, routeName, "", gatewayUID, event.BindingUID)
		return &store.SessionCleanupCompletion{Namespace: event.Namespace, SessionName: routeName, OperationID: id, OperationDigest: digest}
	}
	successor := func(c *store.SessionCleanupCompletion) string {
		return store.GatewaySessionSuccessorName(event.Namespace, routeName, c.OperationDigest)
	}
	for _, tt := range []struct {
		name    string
		session string
		found   *store.SessionCleanupCompletion
		err     error
		code    int
	}{
		{name: "proven", session: successor(completion(event.GatewayUID)), found: completion(event.GatewayUID)},
		{name: "never reclaimed", session: successor(completion(event.GatewayUID)), err: store.ErrNotFound, code: http.StatusConflict},
		{name: "reclaimed by another gateway", session: successor(completion("other")), found: completion("other"), code: http.StatusConflict},
		{name: "unrelated session", session: "gateway-session-other", found: completion(event.GatewayUID), code: http.StatusConflict},
		{name: "history unavailable", session: successor(completion(event.GatewayUID)), err: errors.New("storage unavailable"), code: http.StatusServiceUnavailable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			service.SessionCleanupCompletions = cleanupCompletionFunc(func(name string) (*store.SessionCleanupCompletion, error) {
				if name != routeName {
					return nil, store.ErrNotFound
				}
				return tt.found, tt.err
			})
			event.SessionName = tt.session
			err := service.validateCheckedRoute(t.Context(), object, event)
			if tt.code == 0 {
				require.NoError(t, err)
				return
			}
			requireCheckedRouteCode(t, err, tt.code)
		})
	}
}

func TestSessionSuccessorNamesFitOneLabelAndKeepRooms(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	room := store.GatewaySessionSuccessorName("default", store.GatewayRoomSessionPrefix+"one", digest)
	require.Len(t, room, 63)
	require.True(t, strings.HasPrefix(room, store.GatewayRoomSessionPrefix))
	thread := store.GatewaySessionSuccessorName("default", "gateway-session-one", digest)
	require.Len(t, thread, 60)
	require.False(t, strings.HasPrefix(thread, store.GatewayRoomSessionPrefix))
}
