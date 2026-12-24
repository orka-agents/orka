package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	orkalabels "github.com/orka-agents/orka/internal/labels"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type roomDriftFixture struct {
	*checkedDeliveryFixture
	policy string
	scope  RoomScope
	link   RoomLink
}

func newRoomDriftFixture(t *testing.T, base *checkedDeliveryFixture) *roomDriftFixture {
	t.Helper()
	room := base.service.roomFor("default", "chat")
	f := &roomDriftFixture{checkedDeliveryFixture: base, policy: t.TempDir(), scope: room.scope, link: room.link}
	for name, value := range map[string]string{
		"agent-configuration": "public", "identifier-patterns": "test-person-[0-9]+", "denied-terms": "synthetic-denied",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(f.policy, name), []byte(value), 0o600))
	}
	f.service = f.mount(t, f.link)
	return f
}

func newStoredRoomDriftFixture(t *testing.T) (*roomDriftFixture, func(string)) {
	t.Helper()
	s, db, adapter := newCheckedDeliveryService(t)
	change := attachStoredRoom(t, s, db)
	return newRoomDriftFixture(t, &checkedDeliveryFixture{service: s, db: db, adapter: adapter}), change
}

func (f *roomDriftFixture) mount(t *testing.T, link RoomLink) *Service {
	t.Helper()
	s := NewService(f.service.Client, f.db, f.db, f.db, f.service.Config)
	s.APIReader = f.service.APIReader
	s.HTTPClient = f.service.HTTPClient
	require.NoError(t, s.ConfigureRooms(roomConfigFile(t, roomConfigJSON(t, []RoomLink{link})), f.policy, f.scope))
	return s
}

func (f *roomDriftFixture) on(s *Service) *checkedDeliveryFixture {
	return &checkedDeliveryFixture{service: s, db: f.db, adapter: f.adapter, event: f.event, task: f.task}
}

func (f *roomDriftFixture) renewedLink(t *testing.T) RoomLink {
	t.Helper()
	claim, err := f.scope.Inspect(t.Context(), f.link.Namespace, f.link.TeammateUID)
	require.NoError(t, err)
	link := f.link
	link.ClaimGeneration, link.StopGeneration = claim.Generation, claim.StopGeneration
	require.NotEqual(t, f.link.digest(), link.digest())
	return link
}

func TestRoomDriftMountedGrantChangeCancelsRunningTask(t *testing.T) {
	for name, remount := range map[string]func(*testing.T, *roomDriftFixture, func(string)) RoomLink{
		"renewed after resume": func(t *testing.T, f *roomDriftFixture, change func(string)) RoomLink {
			change("suspend")
			change("resume")
			return f.renewedLink(t)
		},
		"another teammate": func(t *testing.T, f *roomDriftFixture, _ func(string)) RoomLink {
			other := newRoomScopeFixture()
			teammate := other.teammate
			other.privateAgent.Namespace, other.privateAgent.Name, other.privateAgent.UID = "default", "platform-agent", "platform-agent-uid"
			other.privateAccount.Namespace, other.privateAccount.Name, other.privateAccount.UID = "default", "platform-account", "platform-account-uid"
			teammate.Spec.AgentRef.Name = other.privateAgent.Name
			teammate.Spec.ServiceAccountName = other.privateAccount.Name
			require.NoError(t, f.service.Client.Create(t.Context(), other.privateAgent))
			require.NoError(t, f.service.Client.Create(t.Context(), other.privateAccount))
			teammate.Namespace, teammate.Name, teammate.UID = "default", "platform", "platform-uid"
			require.NoError(t, f.service.Client.Create(t.Context(), teammate))
			inspect := f.scope.Inspect
			f.scope.Inspect = func(ctx context.Context, namespace, uid string) (storagev1.TeammateClaim, error) {
				if uid != string(teammate.UID) {
					return inspect(ctx, namespace, uid)
				}
				return storagev1.TeammateClaim{
					UID: uid, AgentUID: "platform-agent-uid", ServiceAccountUID: "platform-account-uid",
					State: roomScopeClaimHeld, Generation: 2, StopGeneration: 1,
				}, nil
			}
			link := f.link
			link.TeammateName, link.TeammateUID = teammate.Name, string(teammate.UID)
			link.ClaimGeneration, link.StopGeneration = 2, 1
			return link
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, change := newStoredRoomDriftFixture(t)
			startRoomTurn(t, f.checkedDeliveryFixture)
			f.requireRoomTaskUntouched(t, f.event)
			link := remount(t, f, change)
			require.NoError(t, f.scope.Validate(t.Context(), link))
			f.on(f.mount(t, link)).requireRoomTaskCancelled(t)
			f.requireRoomTaskUntouched(t, f.event)
		})
	}
}

func TestRoomDriftStaleInstanceFollowsLiveIdentities(t *testing.T) {
	for name, replace := range map[string]func(*testing.T, *Service, *roomScopeFixture, *RoomLink){
		"gateway": func(t *testing.T, s *Service, _ *roomScopeFixture, link *RoomLink) {
			updateMessageGateway(t, s, func(g *gatewayv1alpha1.Gateway) { g.UID = roomScopeOther })
			link.GatewayUID = roomScopeOther
		},
		"binding": func(t *testing.T, s *Service, _ *roomScopeFixture, link *RoomLink) {
			updateCheckedDeliveryBinding(t, s, func(b *gatewayv1alpha1.GatewayBinding) { b.UID = roomScopeOther })
			link.BindingUID = roomScopeOther
		},
		"agent": func(t *testing.T, s *Service, _ *roomScopeFixture, link *RoomLink) {
			agent := &corev1alpha1.Agent{}
			require.NoError(t, s.Client.Get(t.Context(), client.ObjectKey{Namespace: link.Namespace, Name: link.AgentName}, agent))
			agent.UID = roomScopeOther
			require.NoError(t, s.Client.Update(t.Context(), agent))
			link.AgentUID = roomScopeOther
		},
		"teammate": func(t *testing.T, s *Service, room *roomScopeFixture, link *RoomLink) {
			room.teammate.UID = roomScopeOther
			require.NoError(t, s.Client.Update(t.Context(), room.teammate))
			room.claim.UID = roomScopeOther
			link.TeammateUID = roomScopeOther
		},
		"claim": func(_ *testing.T, _ *Service, room *roomScopeFixture, link *RoomLink) {
			room.claim.Generation++
			link.ClaimGeneration = room.claim.Generation
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, db, adapter := newCheckedDeliveryService(t)
			room := attachLinkedRoom(t, s)
			f := newRoomDriftFixture(t, &checkedDeliveryFixture{service: s, db: db, adapter: adapter})
			stale, link := f.service, f.link
			replace(t, s, room, &link)
			f.service = f.mount(t, link)
			startRoomTurn(t, f.checkedDeliveryFixture)

			for _, instance := range []*Service{stale, f.service} {
				f.on(instance).requireRoomTaskUntouched(t, f.event)
			}
			f.requireNothingPublished(t)
			require.NoError(t, stale.ProjectTerminals(t.Context()))
			require.NotContains(t, f.liveRoomTask(t).Annotations, orkalabels.AnnotationCancelRequested)

			var err error
			f.event, err = db.GetGatewayEvent(t.Context(), f.event.Namespace, f.event.ID)
			require.NoError(t, err)
			room.teammate.Spec.Suspend = true
			require.NoError(t, s.Client.Update(t.Context(), room.teammate))
			f.on(stale).requireRoomTaskCancelled(t)
			f.requireRoomTaskUntouched(t, f.event)
		})
	}
}

func TestRoomDriftSuspensionCancelsFromEitherInstance(t *testing.T) {
	for _, tc := range []struct {
		name            string
		renewedTask     bool
		renewedInstance bool
	}{
		{"old task from old instance", false, false},
		{"old task from renewed instance", false, true},
		{"renewed task from old instance", true, false},
		{"renewed task from renewed instance", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, change := newStoredRoomDriftFixture(t)
			first := f.service
			if !tc.renewedTask {
				startRoomTurn(t, f.checkedDeliveryFixture)
			}
			change("suspend")
			change("resume")
			second := f.mount(t, f.renewedLink(t))
			if tc.renewedTask {
				f.service = second
				startRoomTurn(t, f.checkedDeliveryFixture)
			}
			if tc.renewedInstance {
				first, second = second, first
			}
			change("suspend")
			f.on(first).requireRoomTaskCancelled(t)
			f.on(second).requireRoomTaskUntouched(t, f.event)
		})
	}
}

func TestRoomDriftConcurrentInstancesRequestOneCancellation(t *testing.T) {
	for name, renewed := range map[string]bool{"same mount": false, "renewed mount": true} {
		t.Run(name, func(t *testing.T) {
			f, change := newStoredRoomDriftFixture(t)
			startRoomTurn(t, f.checkedDeliveryFixture)
			change("suspend")
			link := f.link
			if renewed {
				change("resume")
				link = f.renewedLink(t)
			}
			peer := f.mount(t, link)
			patches, peerRequested := 0, false
			f.service.Client = interceptor.NewClient(f.service.Client.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, object client.Object, patch client.Patch, opts ...client.PatchOption) error {
					patches++
					if patches == 1 {
						var err error
						if peerRequested, err = peer.reconcileRoomRevocation(ctx, f.event); err != nil {
							return err
						}
					}
					return c.Patch(ctx, object, patch, opts...)
				},
			})
			requested, err := f.service.reconcileRoomRevocation(t.Context(), f.event)
			require.NoError(t, err)
			require.True(t, peerRequested)
			require.False(t, requested)
			require.Equal(t, 1, patches)
			require.Equal(t, roomTaskCancelMessage, f.liveRoomTask(t).Annotations[orkalabels.AnnotationCancelRequested])
			f.requireNothingPublished(t)
		})
	}
}

func TestRoomDriftStaleInstanceRetriesUnavailableState(t *testing.T) {
	for name, fail := range map[string]func(*RoomScope){
		"claim": func(scope *RoomScope) {
			scope.Inspect = func(context.Context, string, string) (storagev1.TeammateClaim, error) {
				return storagev1.TeammateClaim{}, errors.New(roomScopeSecretText)
			}
		},
		"teammate": func(scope *RoomScope) {
			scope.Reader = checkedRouteReader{Reader: scope.Reader, observe: func(object client.Object) error {
				if _, ok := object.(*corev1alpha1.Teammate); ok {
					return errors.New(roomScopeSecretText)
				}
				return nil
			}}
		},
		"missing dependency": func(scope *RoomScope) { scope.Inspect = nil },
	} {
		t.Run(name, func(t *testing.T) {
			f, change := newStoredRoomDriftFixture(t)
			stale := f.service
			change("suspend")
			change("resume")
			f.service = f.mount(t, f.renewedLink(t))
			startRoomTurn(t, f.checkedDeliveryFixture)
			room := stale.roomFor("default", "chat")
			fail(&room.scope)
			before := f.liveRoomTask(t)
			requested, err := stale.reconcileRoomRevocation(t.Context(), f.event)
			require.False(t, requested)
			require.ErrorIs(t, err, errRoomRevocationUnavailable)
			require.NotContains(t, err.Error(), roomScopeSecretText)
			require.Equal(t, before, f.liveRoomTask(t))

			room.scope = f.scope
			f.on(stale).requireRoomTaskUntouched(t, f.event)
			change("suspend")
			f.on(stale).requireRoomTaskCancelled(t)
		})
	}
}
