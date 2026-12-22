package gateway

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func attachStoredRoom(t *testing.T, s *Service, db *sqlite.Store) func(string) {
	t.Helper()
	f := attachLinkedRoom(t, s)
	ctx := t.Context()
	info, err := db.Describe(ctx)
	require.NoError(t, err)
	at := time.Now().UTC()
	fence := store.ControllerEpochFence{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "controller"}
	_, err = db.AdvanceControllerEpoch(ctx, storagev1.AdvanceControllerEpochRequest{
		DatasetID: info.DatasetID, InstallationID: "installation",
		Epoch: store.ControllerEpoch{Name: fence.Name, Epoch: fence.Epoch, HolderID: fence.HolderID,
			RequestDigest: fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("fixture"))), Version: 1, AcquiredAt: at, UpdatedAt: at},
	})
	require.NoError(t, err)
	req := storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: f.teammate.Namespace, UID: string(f.teammate.UID), Issuer: roomScopeOwnerIssuer, Subject: roomScopeOwnerSubject, Fence: fence},
		AgentUID:      f.claim.AgentUID, ServiceAccountUID: f.claim.ServiceAccountUID,
	}
	reconcile := func(action string) {
		req.Action = action
		claim, err := db.ReconcileTeammateClaim(ctx, req)
		require.NoError(t, err)
		req.Generation = claim.Generation
		if action == "activate" {
			require.Equal(t, "Held", claim.State)
			s.roomFor("default", "chat").link.ClaimGeneration = claim.Generation
			s.roomFor("default", "chat").link.StopGeneration = claim.StopGeneration
		}
	}
	reconcile("reserve")
	reconcile("activate")
	s.roomFor("default", "chat").scope.Inspect = func(ctx context.Context, ns, uid string) (storagev1.TeammateClaim, error) {
		return db.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{Action: "inspect", TeammateScope: storagev1.TeammateScope{Namespace: ns, UID: uid}})
	}
	return reconcile
}

func TestRoomLinkStoredClaimRevocation(t *testing.T) {
	s, db, adapter := newCheckedDeliveryService(t)
	change := attachStoredRoom(t, s, db)
	validate := func() error {
		return s.roomFor("default", "chat").scope.Validate(t.Context(), s.roomFor("default", "chat").link)
	}
	require.NoError(t, validate())
	_, err := s.AdmitEvent(t.Context(), "default", "chat", "Bearer inbound-token", checkedDeliveryEventBody(t, "user-1"))
	require.NoError(t, err)
	change("suspend")
	require.Error(t, validate())
	change("resume")
	require.Error(t, validate())
	require.NoError(t, s.DispatchOnce(t.Context()))
	require.Empty(t, adapter.Deliveries())
}
