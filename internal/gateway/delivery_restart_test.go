package gateway

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type gatewayRestartFixture struct {
	*checkedDeliveryFixture
	path          string
	adapterClient *http.Client
}

type fixedClaimTimeStore struct {
	store.GatewayDeliveryStore
	now time.Time
}

func (s fixedClaimTimeStore) ClaimNextGatewayDelivery(
	ctx context.Context, namespace, owner string, _ time.Time, lease time.Duration,
) (*store.GatewayDelivery, error) {
	return s.GatewayDeliveryStore.ClaimNextGatewayDelivery(ctx, namespace, owner, s.now, lease)
}

func newGatewayRestartFixture(t *testing.T) *gatewayRestartFixture {
	t.Helper()
	s, _, adapter := newCheckedDeliveryService(t)
	updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.Spec.ExplicitRepliesOnly = true })
	f := &gatewayRestartFixture{
		checkedDeliveryFixture: &checkedDeliveryFixture{service: s, adapter: adapter},
		path:                   filepath.Join(t.TempDir(), "orka.db"),
		adapterClient:          s.HTTPClient,
	}
	f.open(t)
	startRoomTurn(t, f.checkedDeliveryFixture)
	require.True(t, f.event.ExplicitRepliesOnly)
	return f
}

func (f *gatewayRestartFixture) open(t *testing.T) {
	t.Helper()
	db, err := sqlite.OpenLockedStore(f.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	f.db = db
	f.service = NewService(f.service.Client, db, db, db, f.service.Config)
	f.service.HTTPClient = f.adapterClient
}

func (f *gatewayRestartFixture) restart(t *testing.T) {
	t.Helper()
	previousOwner := f.service.Owner
	require.NoError(t, f.db.Close())
	f.open(t)
	require.NotEqual(t, previousOwner, f.service.Owner)
}

func (f *gatewayRestartFixture) session(t *testing.T) *store.SessionRecord {
	t.Helper()
	session, err := f.db.GetSession(t.Context(), "default", f.event.SessionName)
	require.NoError(t, err)
	return session
}

func (f *gatewayRestartFixture) requireSuppressedFinal(t *testing.T) {
	t.Helper()
	event, err := f.db.GetGatewayEvent(t.Context(), "default", f.event.ID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayEventCompleted, event.State)
	require.Empty(t, event.DeliveryID)
	replies := 0
	for _, message := range f.session(t).Messages {
		require.NotContains(t, message.Content, explicitRepliesPrivateResult)
		if message.Role != "assistant" {
			continue
		}
		replies++
		require.Equal(t, store.GatewayAssistantMessageID(f.event.ID), message.ID)
		require.Equal(t, explicitRepliesCompleted, message.Content)
		require.Equal(t, "true", message.Metadata["deliverySuppressed"])
		require.NotContains(t, message.Metadata, "deliveryId")
	}
	require.Equal(t, 1, replies)
}

func TestExplicitReplyRetryKeepsOwnershipAcrossRestart(t *testing.T) {
	for _, tt := range []struct {
		name     string
		crash    func(*testing.T, *gatewayRestartFixture)
		state    store.GatewayDeliveryState
		attempts int
		accepted int
	}{
		{"before send", func(*testing.T, *gatewayRestartFixture) {}, store.GatewayDeliveryPending, 0, 0},
		{"after unacknowledged send", func(t *testing.T, f *gatewayRestartFixture) {
			f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response, err := f.adapterClient.Transport.RoundTrip(request)
				assert.NoError(t, f.db.Close())
				return response, err
			})}
			require.ErrorContains(t, f.service.DeliverOnce(t.Context()), "database is closed")
		}, store.GatewayDeliverySending, 1, 1},
		{"after scheduled retry", func(t *testing.T, f *gatewayRestartFixture) {
			f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New("adapter unreachable")
			})}
			require.NoError(t, f.service.DeliverOnce(t.Context()))
		}, store.GatewayDeliveryRetryScheduled, 1, 0},
	} {
		for _, revoked := range []bool{false, true} {
			t.Run(tt.name+map[bool]string{false: "/route retained", true: "/sender revoked"}[revoked], func(t *testing.T) {
				ctx := t.Context()
				f := newGatewayRestartFixture(t)
				id := f.queue(t, protocol.DeliveryKindMessage)
				tt.crash(t, f)
				previousOwner := f.service.Owner
				f.restart(t)

				before, err := f.db.GetGatewayDelivery(ctx, "default", id)
				require.NoError(t, err)
				require.Equal(t, tt.state, before.State)
				require.Equal(t, tt.attempts, before.AttemptCount)
				require.Equal(t, tt.accepted, f.adapter.Attempts(id))
				require.Len(t, f.adapter.Deliveries(), tt.accepted)
				due := before.NextAttemptAt
				if tt.state == store.GatewayDeliverySending {
					require.Equal(t, previousOwner, before.ClaimOwner)
					require.NotNil(t, before.ClaimUntil)
					due = *before.ClaimUntil
				} else {
					require.Empty(t, before.ClaimOwner)
				}
				if revoked {
					updateCheckedDeliveryBinding(t, f.service, func(b *gatewayv1alpha1.GatewayBinding) {
						b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
					})
				}
				receipt, err := f.service.EnqueueTaskMessage(ctx, "default", f.task.Name, string(f.task.UID), "progress", "checked update")
				require.NoError(t, err)
				require.False(t, receipt.Created)
				require.Equal(t, id, receipt.DeliveryID)
				require.Equal(t, tt.state, receipt.Status)

				f.service.DeliveryStore = fixedClaimTimeStore{f.db, due.Add(-time.Second)}
				require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)
				posts := 0
				f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
					posts++
					row, err := f.db.GetGatewayDelivery(ctx, "default", id)
					if err != nil {
						return nil, err
					}
					assert.Equal(t, store.GatewayDeliverySending, row.State)
					assert.Equal(t, f.service.Owner, row.ClaimOwner)
					now := time.Now().UTC()
					assert.ErrorIs(t, f.db.MarkGatewayDeliveryDelivered(ctx, "default", id, previousOwner, "stale", now), store.ErrConflict)
					assert.ErrorIs(t, f.db.ScheduleGatewayDeliveryRetry(ctx, "default", id, previousOwner, "stale", now), store.ErrConflict)
					return f.adapterClient.Transport.RoundTrip(request)
				})}
				claims := fixedClaimTimeStore{f.db, due.Add(time.Second)}
				f.service.DeliveryStore = claims
				require.NoError(t, f.service.DeliverOnce(ctx))

				wantState, wantPosts, wantVisible := store.GatewayDeliveryDelivered, 1, 1
				if revoked {
					wantState, wantPosts, wantVisible = store.GatewayDeliveryDeadLettered, 0, tt.accepted
				}
				require.Equal(t, wantPosts, posts)
				f.restart(t)
				claims.GatewayDeliveryStore = f.db
				f.service.DeliveryStore = claims
				require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)
				require.Equal(t, tt.accepted+wantPosts, f.adapter.Attempts(id))
				sends := f.adapter.Deliveries()
				require.Len(t, sends, wantVisible)
				for _, send := range sends {
					require.Equal(t, id, send.DeliveryID)
					require.Equal(t, id, send.IdempotencyID)
					require.Equal(t, "checked update", send.Text)
				}
				rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, id, rows[0].ID)
				require.Equal(t, wantState, rows[0].State)
				require.Equal(t, tt.attempts+1, rows[0].AttemptCount)
			})
		}
	}
}

func TestExplicitRepliesSuppressedFinalReleasesSessionAcrossRestart(t *testing.T) {
	for _, posted := range []bool{false, true} {
		for _, projected := range []bool{false, true} {
			name := map[bool]string{false: "no posts", true: "queued post"}[posted] +
				map[bool]string{false: "/before projection", true: "/after projection"}[projected]
			t.Run(name, func(t *testing.T) {
				ctx := t.Context()
				f := newGatewayRestartFixture(t)
				body := bytes.ReplaceAll(checkedDeliveryEventBody(t, "user-1"), []byte("checked-event"), []byte("next-event"))
				next, err := f.service.AdmitEvent(ctx, "default", "chat", "Bearer inbound-token", body)
				require.NoError(t, err)
				require.Equal(t, ingressStatusAccepted, next.Status)
				var wantPosts []string
				if posted {
					wantPosts = append(wantPosts, f.queue(t, protocol.DeliveryKindMessage))
				}
				require.NoError(t, f.db.SaveResult(ctx, "default", f.task.Name, []byte(explicitRepliesPrivateResult)))
				f.task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
				require.NoError(t, f.service.Client.Status().Update(ctx, f.task))
				if projected {
					require.NoError(t, f.service.ProjectTerminals(ctx))
				}
				f.restart(t)
				if !projected {
					require.Equal(t, f.event.TaskUID, f.session(t).ActiveTaskUID)
					require.ErrorIs(t, f.service.DispatchOnce(ctx), store.ErrNotFound)
					require.NoError(t, f.service.ProjectTerminals(ctx))
				}
				f.requireSuppressedFinal(t)
				require.Empty(t, f.session(t).ActiveTask)
				require.Empty(t, f.session(t).ActiveTaskUID)

				require.NoError(t, f.service.DispatchOnce(ctx))
				following, err := f.db.GetGatewayEvent(ctx, "default", next.EventID)
				require.NoError(t, err)
				require.Equal(t, store.GatewayEventTaskCreated, following.State)
				require.Equal(t, f.event.SessionName, following.SessionName)
				replayed, err := f.service.projectTerminal(ctx, f.event, f.task)
				require.NoError(t, err)
				require.True(t, replayed)
				f.requireSuppressedFinal(t)
				require.Equal(t, following.TaskUID, f.session(t).ActiveTaskUID)

				for range wantPosts {
					require.NoError(t, f.service.DeliverOnce(ctx))
				}
				require.ErrorIs(t, f.service.DeliverOnce(ctx), store.ErrNotFound)
				sends := f.adapter.Deliveries()
				require.Len(t, sends, len(wantPosts))
				for i, send := range sends {
					require.Equal(t, wantPosts[i], send.DeliveryID)
					require.Equal(t, protocol.DeliveryKindMessage, send.Kind)
					require.Equal(t, "checked update", send.Text)
				}
				rows, err := f.db.ListGatewayDeliveries(ctx, store.GatewayDeliveryFilter{Namespace: "default"})
				require.NoError(t, err)
				require.Len(t, rows, len(wantPosts))
				var tasks corev1alpha1.TaskList
				require.NoError(t, f.service.Client.List(ctx, &tasks))
				require.Len(t, tasks.Items, 2)
			})
		}
	}
}
