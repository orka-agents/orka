package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	orkalabels "github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func newRoomRestartFixture(t *testing.T) (*gatewayRestartFixture, *roomDriftFixture, func(string)) {
	t.Helper()
	s, _, adapter := newCheckedDeliveryService(t)
	restart := &gatewayRestartFixture{
		checkedDeliveryFixture: &checkedDeliveryFixture{service: s, adapter: adapter},
		path:                   filepath.Join(t.TempDir(), "orka.db"),
		adapterClient:          s.HTTPClient,
	}
	restart.open(t)
	change := attachStoredRoom(t, restart.service, restart.db)
	f := newRoomDriftFixture(t, restart.checkedDeliveryFixture)
	f.scope.Inspect = func(ctx context.Context, namespace, uid string) (storagev1.TeammateClaim, error) {
		return restart.db.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
			Action: "inspect", TeammateScope: storagev1.TeammateScope{Namespace: namespace, UID: uid},
		})
	}
	f.service = f.mount(t, f.link)
	startRoomTurn(t, restart.checkedDeliveryFixture)
	return restart, f, change
}

func TestRoomUnconfirmedPostAcrossRestart(t *testing.T) {
	for _, tt := range []struct {
		name    string
		revoked bool
		mounted bool
		renewed bool
	}{
		{name: "grant retained", mounted: true},
		{name: "stale grant", revoked: true, mounted: true},
		{name: "renewed grant", revoked: true, mounted: true, renewed: true},
		{name: "grant removed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			restart, f, change := newRoomRestartFixture(t)
			id := f.queue(t, protocol.DeliveryKindMessage)
			f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response, err := restart.adapterClient.Transport.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				return nil, errors.Join(context.DeadlineExceeded, response.Body.Close())
			})}
			require.NoError(t, f.service.DeliverOnce(ctx))
			unconfirmed, err := f.db.GetGatewayDelivery(ctx, "default", id)
			require.NoError(t, err)
			require.Equal(t, store.GatewayDeliveryRetryScheduled, unconfirmed.State)
			require.Equal(t, 1, f.adapter.Attempts(id))

			link := f.link
			if tt.revoked {
				change("suspend")
				change("resume")
			}
			if tt.renewed {
				link = f.renewedLink(t)
			}
			restart.restart(t)
			if tt.mounted {
				f.service = f.mount(t, link)
			}
			f.service.DeliveryStore = fixedClaimTimeStore{f.db, unconfirmed.NextAttemptAt.Add(time.Minute)}

			startErr := f.service.ValidateRoomStart(ctx, f.task, f.link.AgentUID, f.link.AgentGeneration)
			require.NoError(t, f.service.DeliverOnce(ctx))
			require.NoError(t, f.service.ProjectTerminals(ctx))
			settled, err := f.db.GetGatewayDelivery(ctx, "default", id)
			require.NoError(t, err)
			f.task = f.liveRoomTask(t)
			if tt.mounted && !tt.revoked {
				require.NoError(t, startErr)
				require.Equal(t, store.GatewayDeliveryDelivered, settled.State)
				require.Equal(t, 2, f.adapter.Attempts(id))
				require.Len(t, f.adapter.Deliveries(), 1)
				require.NotContains(t, f.task.Annotations, orkalabels.AnnotationCancelRequested)
				return
			}
			require.Error(t, startErr)
			require.Equal(t, store.GatewayDeliveryDeadLettered, settled.State)
			require.Equal(t, roomTaskCancelMessage, f.task.Annotations[orkalabels.AnnotationCancelRequested])

			_, err = f.service.RetryDelivery(ctx, "default", id)
			require.NoError(t, err)
			require.NoError(t, f.service.DeliverOnce(ctx))
			f.task.Status.Phase = corev1alpha1.TaskPhaseCancelled
			require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
			projected, err := f.service.projectTerminal(ctx, f.event, f.task)
			require.NoError(t, err)
			require.True(t, projected)
			require.Empty(t, restart.session(t).ActiveTaskUID)
			require.NoError(t, f.service.DeliverOnce(ctx))
			require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)

			rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.Equal(t, store.GatewayDeliveryDeadLettered, row.State)
			}
			require.Equal(t, 1, f.adapter.Attempts(id))
			require.Len(t, f.adapter.Deliveries(), 1)

			body := bytes.ReplaceAll(checkedDeliveryEventBody(t, "user-1"), []byte("checked-event"), []byte("next-event"))
			next, err := f.service.AdmitEvent(ctx, "default", "chat", "Bearer inbound-token", body)
			if !tt.renewed {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.NoError(t, f.service.DispatchOnce(ctx))
			previousSession := f.event.SessionName
			f.event, err = f.db.GetGatewayEvent(ctx, "default", next.EventID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayEventTaskCreated, f.event.State)
			require.Equal(t, link.digest(), f.event.RoomLinkDigest)
			require.NotEqual(t, previousSession, f.event.SessionName)
			f.task = &corev1alpha1.Task{}
			require.NoError(t, f.service.Client.Get(ctx, client.ObjectKey{Namespace: "default", Name: f.event.TaskName}, f.task))
			f.task.Status.Phase = corev1alpha1.TaskPhaseRunning
			require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
			nextID := f.queue(t, protocol.DeliveryKindMessage)
			require.NoError(t, f.service.DeliverOnce(ctx))
			sends := f.adapter.Deliveries()
			require.Len(t, sends, 2)
			require.Equal(t, nextID, sends[1].DeliveryID)
		})
	}
}
