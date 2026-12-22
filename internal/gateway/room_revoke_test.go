package gateway

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	orkalabels "github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type roomRevokeFixture struct {
	*checkedDeliveryFixture
	room *roomScopeFixture
}

func startRoomTurn(t *testing.T, f *checkedDeliveryFixture) {
	t.Helper()
	accepted, err := f.service.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, "user-1"))
	require.NoError(t, err)
	require.Equal(t, ingressStatusAccepted, accepted.Status)
	require.NoError(t, f.service.DispatchOnce(t.Context()))
	f.event, err = f.db.GetGatewayEvent(t.Context(), "default", accepted.EventID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayEventTaskCreated, f.event.State)
	f.task = &corev1alpha1.Task{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: f.event.TaskName}, f.task))
	f.task.Status.Phase = corev1alpha1.TaskPhaseRunning
	require.NoError(t, f.service.Client.Status().Update(t.Context(), f.task))
}

func newRoomRevokeFixture(t *testing.T) *roomRevokeFixture {
	t.Helper()
	s, db, adapter := newCheckedDeliveryService(t)
	f := &roomRevokeFixture{
		checkedDeliveryFixture: &checkedDeliveryFixture{service: s, db: db, adapter: adapter},
		room:                   attachLinkedRoom(t, s),
	}
	startRoomTurn(t, f.checkedDeliveryFixture)
	return f
}

func (f *checkedDeliveryFixture) liveRoomTask(t *testing.T) *corev1alpha1.Task {
	t.Helper()
	task := &corev1alpha1.Task{}
	require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKeyFromObject(f.task), task))
	return task
}

func (f *checkedDeliveryFixture) requireNothingPublished(t *testing.T) {
	t.Helper()
	deliveries, err := f.db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default"})
	require.NoError(t, err)
	require.Empty(t, deliveries)
	require.Empty(t, f.adapter.Deliveries())
	event, err := f.db.GetGatewayEvent(t.Context(), f.event.Namespace, f.event.ID)
	require.NoError(t, err)
	require.Equal(t, f.event, event)
}

func (f *checkedDeliveryFixture) requireRoomTaskCancelled(t *testing.T) {
	t.Helper()
	before := f.liveRoomTask(t)
	requested, err := f.service.reconcileRoomRevocation(t.Context(), f.event)
	require.NoError(t, err)
	require.True(t, requested)

	after := f.liveRoomTask(t)
	require.Equal(t, roomTaskCancelMessage, after.Annotations[orkalabels.AnnotationCancelRequested])
	require.True(t, after.DeletionTimestamp.IsZero())
	require.Equal(t, before.UID, after.UID)
	require.Equal(t, before.Spec, after.Spec)
	require.Equal(t, before.Status, after.Status)
	f.requireNothingPublished(t)

	requested, err = f.service.reconcileRoomRevocation(t.Context(), f.event)
	require.NoError(t, err)
	require.False(t, requested)
	require.Equal(t, after.ResourceVersion, f.liveRoomTask(t).ResourceVersion)
}

func (f *checkedDeliveryFixture) requireRoomTaskUntouched(t *testing.T, event *store.GatewayEvent) {
	t.Helper()
	before := f.liveRoomTask(t)
	requested, err := f.service.reconcileRoomRevocation(t.Context(), event)
	require.NoError(t, err)
	require.False(t, requested)
	require.Equal(t, before, f.liveRoomTask(t))
}

func TestRoomRevocationCancelsRunningTask(t *testing.T) {
	for _, tc := range []struct {
		name   string
		revoke func(*testing.T, *roomRevokeFixture)
	}{
		{"stop generation", func(_ *testing.T, f *roomRevokeFixture) { f.room.claim.StopGeneration++ }},
		{"claim generation", func(_ *testing.T, f *roomRevokeFixture) { f.room.claim.Generation++ }},
		{"claim missing", func(_ *testing.T, f *roomRevokeFixture) {
			f.service.roomFor("default", "chat").scope.Inspect = func(context.Context, string, string) (storagev1.TeammateClaim, error) {
				return storagev1.TeammateClaim{}, storagev1.ErrNotFound
			}
		}},
		{"owner removed", func(_ *testing.T, f *roomRevokeFixture) { f.room.enrolled = false }},
		{"teammate suspended", func(t *testing.T, f *roomRevokeFixture) {
			f.room.teammate.Spec.Suspend = true
			require.NoError(t, f.service.Client.Update(t.Context(), f.room.teammate))
		}},
		{"teammate deleted", func(t *testing.T, f *roomRevokeFixture) {
			require.NoError(t, f.service.Client.Delete(t.Context(), f.room.teammate))
		}},
		{"private agent replaced", func(t *testing.T, f *roomRevokeFixture) {
			replaceRoomResource(t, f.service, f.room.privateAgent)
		}},
		{"private account replaced", func(t *testing.T, f *roomRevokeFixture) {
			replaceRoomResource(t, f.service, f.room.privateAccount)
		}},
		{"private agent deleted", func(t *testing.T, f *roomRevokeFixture) {
			require.NoError(t, f.service.Client.Delete(t.Context(), f.room.privateAgent))
		}},
		{"private account deleted", func(t *testing.T, f *roomRevokeFixture) {
			require.NoError(t, f.service.Client.Delete(t.Context(), f.room.privateAccount))
		}},
		{"binding changed", func(t *testing.T, f *roomRevokeFixture) {
			updateCheckedDeliveryBinding(t, f.service, func(b *gatewayv1alpha1.GatewayBinding) {
				b.Generation++
				b.Status.ObservedGeneration = b.Generation
			})
		}},
		{"sender removed", func(t *testing.T, f *roomRevokeFixture) {
			updateCheckedDeliveryBinding(t, f.service, func(b *gatewayv1alpha1.GatewayBinding) {
				b.Spec.SenderPolicy.AllowedSenderIDs = []string{"user-2"}
			})
		}},
		{"gateway replaced", func(t *testing.T, f *roomRevokeFixture) {
			updateMessageGateway(t, f.service, func(g *gatewayv1alpha1.Gateway) { g.UID = "replacement-gateway" })
		}},
		{"gateway deleted", func(t *testing.T, f *roomRevokeFixture) {
			object := &gatewayv1alpha1.Gateway{}
			require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "chat"}, object))
			require.NoError(t, f.service.Client.Delete(t.Context(), object))
		}},
		{"agent changed", func(t *testing.T, f *roomRevokeFixture) {
			agent := &corev1alpha1.Agent{}
			require.NoError(t, f.service.Client.Get(t.Context(), client.ObjectKey{Namespace: "default", Name: "assistant"}, agent))
			agent.Generation++
			require.NoError(t, f.service.Client.Update(t.Context(), agent))
		}},
		{"link renewed", func(_ *testing.T, f *roomRevokeFixture) {
			f.room.claim.Generation++
			f.service.roomFor("default", "chat").link.ClaimGeneration = f.room.claim.Generation
		}},
		{"stopped behind an unready gateway", func(t *testing.T, f *roomRevokeFixture) {
			f.room.claim.StopGeneration++
			updateMessageGateway(t, f.service, func(g *gatewayv1alpha1.Gateway) { g.Status.Ready = false })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			tc.revoke(t, f)
			f.requireRoomTaskCancelled(t)
		})
	}
}

func TestRoomRevocationSurvivesResume(t *testing.T) {
	s, db, adapter := newCheckedDeliveryService(t)
	change := attachStoredRoom(t, s, db)
	f := &checkedDeliveryFixture{service: s, db: db, adapter: adapter}
	startRoomTurn(t, f)
	f.requireRoomTaskUntouched(t, f.event)
	change("suspend")
	change("resume")
	f.requireRoomTaskCancelled(t)
}

func TestRoomRevocationIgnoresValidOrUnlinkedRooms(t *testing.T) {
	for name, change := range map[string]func(*roomRevokeFixture){
		"valid": func(*roomRevokeFixture) {},
		"private activity": func(f *roomRevokeFixture) {
			f.room.claim.Epoch++
			f.room.claim.Queued++
			f.room.claim.ActiveEntryID = "entry"
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			change(f)
			f.requireRoomTaskUntouched(t, f.event)
			f.requireNothingPublished(t)
		})
	}
}

func TestRoomRevocationRequiresMatchingEvent(t *testing.T) {
	f := newRoomRevokeFixture(t)
	f.room.claim.StopGeneration++
	f.requireRoomTaskUntouched(t, nil)
	for name, change := range map[string]func(*store.GatewayEvent){
		"task UID":         func(e *store.GatewayEvent) { e.TaskUID = roomScopeOther },
		"missing task UID": func(e *store.GatewayEvent) { e.TaskUID = "" },
		"task name":        func(e *store.GatewayEvent) { e.TaskName = roomScopeOther },
		"event ID":         func(e *store.GatewayEvent) { e.ID = roomScopeOther },
		"external event":   func(e *store.GatewayEvent) { e.ExternalEventID = roomScopeOther },
		"session":          func(e *store.GatewayEvent) { e.SessionName = roomScopeOther },
		"sender":           func(e *store.GatewayEvent) { e.SenderID = roomScopeOther },
		"binding":          func(e *store.GatewayEvent) { e.BindingName = roomScopeOther },
		"gateway":          func(e *store.GatewayEvent) { e.GatewayName = roomScopeOther },
		"gateway UID":      func(e *store.GatewayEvent) { e.GatewayUID = roomScopeOther },
		"namespace":        func(e *store.GatewayEvent) { e.Namespace = roomScopeOther },
		"queued":           func(e *store.GatewayEvent) { e.State = store.GatewayEventQueued },
		"completed":        func(e *store.GatewayEvent) { e.State = store.GatewayEventCompleted },
	} {
		t.Run(name, func(t *testing.T) {
			event := *f.event
			change(&event)
			f.requireRoomTaskUntouched(t, &event)
		})
	}
	f.requireRoomTaskCancelled(t)
}

func TestRoomRevocationRespectsTaskState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*corev1alpha1.Task)
		cancelled bool
	}{
		{"unset", func(task *corev1alpha1.Task) { task.Status.Phase = "" }, true},
		{"pending", func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhasePending }, true},
		{"outcome recorded", func(task *corev1alpha1.Task) {
			task.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{Phase: corev1alpha1.TaskPhaseSucceeded, Attempt: 1}
		}, false},
		{"finalizing", func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseFinalizing }, false},
		{"succeeded", func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseSucceeded }, false},
		{"failed", func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseFailed }, false},
		{"cancelled", func(task *corev1alpha1.Task) { task.Status.Phase = corev1alpha1.TaskPhaseCancelled }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			f.room.claim.StopGeneration++
			tc.change(f.task)
			require.NoError(t, f.service.Client.Status().Update(t.Context(), f.task))
			if tc.cancelled {
				f.requireRoomTaskCancelled(t)
				return
			}
			f.requireRoomTaskUntouched(t, f.event)
			f.requireNothingPublished(t)
		})
	}
}

func TestRoomRevocationIgnoresDeletedTask(t *testing.T) {
	f := newRoomRevokeFixture(t)
	f.room.claim.StopGeneration++
	f.task.Finalizers = []string{"test.orka.ai/hold"}
	require.NoError(t, f.service.Client.Update(t.Context(), f.task))
	require.NoError(t, f.service.Client.Delete(t.Context(), f.task))
	require.False(t, f.liveRoomTask(t).DeletionTimestamp.IsZero())
	f.requireRoomTaskUntouched(t, f.event)

	f.task = f.liveRoomTask(t)
	f.task.Finalizers = nil
	require.NoError(t, f.service.Client.Update(t.Context(), f.task))
	requested, err := f.service.reconcileRoomRevocation(t.Context(), f.event)
	require.NoError(t, err)
	require.False(t, requested)
	f.requireNothingPublished(t)
}

func TestRoomRevocationNeverTreatsUnavailableAsRevoked(t *testing.T) {
	failRead := func(f *roomRevokeFixture, matches func(client.Object) bool) {
		reader := checkedRouteReader{Reader: f.service.Client, observe: func(object client.Object) error {
			if matches(object) {
				return errors.New(roomScopeSecretText)
			}
			return nil
		}}
		f.service.APIReader = reader
		f.service.roomFor("default", "chat").scope.Reader = reader
	}
	for name, change := range map[string]func(*testing.T, *roomRevokeFixture){
		"claim": func(_ *testing.T, f *roomRevokeFixture) {
			f.service.roomFor("default", "chat").scope.Inspect = func(context.Context, string, string) (storagev1.TeammateClaim, error) {
				return storagev1.TeammateClaim{}, errors.New(roomScopeSecretText)
			}
		},
		"missing dependency": func(_ *testing.T, f *roomRevokeFixture) { f.service.roomFor("default", "chat").scope.Inspect = nil },
		"gateway read": func(_ *testing.T, f *roomRevokeFixture) {
			failRead(f, func(object client.Object) bool { _, ok := object.(*gatewayv1alpha1.Gateway); return ok })
		},
		"teammate read": func(_ *testing.T, f *roomRevokeFixture) {
			failRead(f, func(object client.Object) bool { _, ok := object.(*corev1alpha1.Teammate); return ok })
		},
		"private agent read": func(_ *testing.T, f *roomRevokeFixture) {
			failRead(f, func(object client.Object) bool { return object.GetName() == f.room.privateAgent.Name })
		},
		"private account read": func(_ *testing.T, f *roomRevokeFixture) {
			failRead(f, func(object client.Object) bool { return object.GetName() == f.room.privateAccount.Name })
		},
		"task read": func(_ *testing.T, f *roomRevokeFixture) {
			f.room.claim.StopGeneration++
			failRead(f, func(object client.Object) bool { _, ok := object.(*corev1alpha1.Task); return ok })
		},
		"gateway unready": func(t *testing.T, f *roomRevokeFixture) {
			updateMessageGateway(t, f.service, func(g *gatewayv1alpha1.Gateway) { g.Status.Ready = false })
		},
		"patch": func(_ *testing.T, f *roomRevokeFixture) {
			f.room.claim.StopGeneration++
			f.service.Client = interceptor.NewClient(f.service.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
					return errors.New(roomScopeSecretText)
				},
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			change(t, f)
			before := f.liveRoomTask(t)
			requested, err := f.service.reconcileRoomRevocation(t.Context(), f.event)
			require.False(t, requested)
			require.ErrorIs(t, err, errRoomRevocationUnavailable)
			requireCheckedRouteCode(t, err, http.StatusServiceUnavailable)
			require.NotContains(t, err.Error(), roomScopeSecretText)
			require.Equal(t, before, f.liveRoomTask(t))
			f.requireNothingPublished(t)
		})
	}
}

func TestRoomRevocationRechecksTaskOnConflict(t *testing.T) {
	const concurrent = "test.orka.ai/concurrent"
	for _, tc := range []struct {
		name      string
		race      func(context.Context, client.Client, *corev1alpha1.Task) error
		requested bool
	}{
		{"unrelated update", func(ctx context.Context, c client.Client, task *corev1alpha1.Task) error {
			task.Annotations[concurrent] = "kept"
			return c.Update(ctx, task)
		}, true},
		{"finished", func(ctx context.Context, c client.Client, task *corev1alpha1.Task) error {
			task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
			return c.Status().Update(ctx, task)
		}, false},
		{"replaced", func(ctx context.Context, c client.Client, task *corev1alpha1.Task) error {
			if err := c.Delete(ctx, task); err != nil {
				return err
			}
			replacement := task.DeepCopy()
			replacement.UID, replacement.ResourceVersion = "replacement-task", ""
			return c.Create(ctx, replacement)
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			f.room.claim.StopGeneration++
			patches := 0
			f.service.Client = interceptor.NewClient(f.service.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					if patches == 1 {
						current := &corev1alpha1.Task{}
						if err := c.Get(ctx, client.ObjectKeyFromObject(object), current); err != nil {
							return err
						}
						if err := tc.race(ctx, c, current); err != nil {
							return err
						}
					}
					return c.Patch(ctx, object, patch, opts...)
				},
			})
			requested, err := f.service.reconcileRoomRevocation(t.Context(), f.event)
			require.NoError(t, err)
			require.Equal(t, tc.requested, requested)
			live := f.liveRoomTask(t)
			if tc.requested {
				require.Equal(t, 2, patches)
				require.Equal(t, "kept", live.Annotations[concurrent])
				require.Equal(t, roomTaskCancelMessage, live.Annotations[orkalabels.AnnotationCancelRequested])
			} else {
				require.Equal(t, 1, patches)
				require.NotContains(t, live.Annotations, orkalabels.AnnotationCancelRequested)
			}
			f.requireNothingPublished(t)
		})
	}
}

func TestRoomRevocationLeavesSettlementToCheckedRoute(t *testing.T) {
	for _, tc := range []struct {
		name   string
		phase  corev1alpha1.TaskPhase
		result string
	}{
		{"cancelled", corev1alpha1.TaskPhaseCancelled, ""},
		{"finished first", corev1alpha1.TaskPhaseSucceeded, "checked answer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoomRevokeFixture(t)
			f.room.claim.StopGeneration++
			if tc.phase == corev1alpha1.TaskPhaseCancelled {
				f.requireRoomTaskCancelled(t)
				f.task = f.liveRoomTask(t)
				f.task.Status.Message = roomTaskCancelMessage
			}
			var deliveryID string
			if tc.phase == corev1alpha1.TaskPhaseSucceeded {
				require.NoError(t, f.db.SaveResult(t.Context(), f.task.Namespace, f.task.Name, []byte(tc.result)))
				f.task.Status.Phase = tc.phase
				require.NoError(t, f.service.Client.Status().Update(t.Context(), f.task))
				require.NoError(t, f.service.ProjectTerminals(t.Context()))
			} else {
				deliveryID = f.finish(t, tc.phase, tc.result)
			}
			f.requireRoomTaskUntouched(t, f.event)

			event, err := f.db.GetGatewayEvent(t.Context(), "default", f.event.ID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayEventCompleted, event.State)
			session, err := f.db.GetSession(t.Context(), "default", f.event.SessionName)
			require.NoError(t, err)
			require.Empty(t, session.ActiveTaskUID)

			if tc.phase == corev1alpha1.TaskPhaseSucceeded {
				require.ErrorIs(t, f.service.DeliverOnce(t.Context()), store.ErrNotFound)
				require.Empty(t, event.DeliveryID)
				require.Empty(t, f.adapter.Deliveries())
				return
			}
			require.NoError(t, f.service.DeliverOnce(t.Context()))
			f.requireNotSent(t, deliveryID)
			delivery, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
			require.NoError(t, err)
			require.Equal(t, store.GatewayDeliveryDeadLettered, delivery.State)
			require.NotContains(t, delivery.Text, f.room.teammate.Name)
		})
	}
}

func TestRoomProjectionRequestsCancellationOnStoredRevocation(t *testing.T) {
	s, db, adapter := newCheckedDeliveryService(t)
	change := attachStoredRoom(t, s, db)
	f := &checkedDeliveryFixture{service: s, db: db, adapter: adapter}
	startRoomTurn(t, f)
	change("suspend")
	change("resume")
	require.NoError(t, s.ProjectTerminals(t.Context()))
	after := f.liveRoomTask(t)
	require.Equal(t, f.event.TaskUID, string(after.UID))
	require.Equal(t, roomTaskCancelMessage, after.Annotations[orkalabels.AnnotationCancelRequested])
	require.True(t, after.DeletionTimestamp.IsZero())
	current, err := db.GetGatewayEvent(t.Context(), f.event.Namespace, f.event.ID)
	require.NoError(t, err)
	require.Equal(t, f.event.TaskUID, current.TaskUID)
	require.Equal(t, store.GatewayEventTaskCreated, current.State)
	require.Empty(t, current.DeliveryID)
	deliveries, err := db.ListGatewayDeliveries(t.Context(), store.GatewayDeliveryFilter{Namespace: "default"})
	require.NoError(t, err)
	require.Empty(t, deliveries)
	require.Empty(t, adapter.Deliveries())
}

func TestRoomLinkMissingAfterRestart(t *testing.T) {
	f := newRoomRevokeFixture(t)
	f.service.rooms = nil
	f.requireRoomTaskCancelled(t)
	f.requireNothingPublished(t)
}
