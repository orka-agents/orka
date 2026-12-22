package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func (h *teammateLifecycleHarness) switchStorage(path string) {
	h.t.Helper()
	require.NoError(h.t, h.db.Close())
	h.path = path
	h.open()
}

func (h *teammateLifecycleHarness) emptyStorage() string {
	h.t.Helper()
	return filepath.Join(h.t.TempDir(), "empty.db")
}

func (h *teammateLifecycleHarness) backupStorage() string {
	h.t.Helper()
	require.NoError(h.t, h.db.Close())
	image, err := os.ReadFile(h.path)
	require.NoError(h.t, err)
	backup := filepath.Join(h.t.TempDir(), "backup.db")
	require.NoError(h.t, os.WriteFile(backup, image, 0o600))
	h.open()
	return backup
}

func (h *teammateLifecycleHarness) requireNoClaim() {
	h.t.Helper()
	_, err := h.inspect(h.uid)
	require.ErrorIs(h.t, err, storagev1.ErrNotFound)
}

func (h *teammateLifecycleHarness) requireClaimLost(evidence corev1alpha1.TeammateStatus) {
	h.t.Helper()
	h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonClaimLost)
	teammate := h.teammate()
	require.Contains(h.t, teammate.Finalizers, TeammateFinalizer)
	status := teammate.Status
	require.Equal(h.t, evidence.TeammateUID, status.TeammateUID)
	require.Equal(h.t, evidence.AgentUID, status.AgentUID)
	require.Equal(h.t, evidence.ServiceAccountUID, status.ServiceAccountUID)
	require.Equal(h.t, evidence.ClaimGeneration, status.ClaimGeneration)
	require.Equal(h.t, evidence.StopGeneration, status.StopGeneration)
	require.Equal(h.t, evidence.Epoch, status.Epoch)
	require.Equal(h.t, evidence.Queued, status.Queued)
	require.Equal(h.t, evidence.ActiveEntryID, status.ActiveEntryID)
}

func (h *teammateLifecycleHarness) requireRetired() {
	h.t.Helper()
	_, err := h.get(teammateLifecycleName)
	require.True(h.t, apierrors.IsNotFound(err))
	h.requireNoClaim()
}

func (h *teammateLifecycleHarness) startConversation() {
	h.t.Helper()
	h.mustSend("question", teammateLifecycleQuestion)
	h.run()
	require.EqualValues(h.t, 1, h.teammate().Status.Epoch)
	require.Len(h.t, h.tasks(), 1)
}

func TestTeammateLifecycleNeverReplacesMissingActiveClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	h.startConversation()
	original, held, evidence := h.path, h.claim(), h.teammate().Status

	h.switchStorage(h.emptyStorage())
	for range 2 {
		h.run()
		h.requireNoClaim()
		h.requireClaimLost(evidence)
	}
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = true })
	h.run()
	h.requireNoClaim()
	h.requireClaimLost(evidence)
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = false })
	h.reconciler.Enabled = false
	h.run()
	h.requireNoClaim()
	h.requireClaimLost(evidence)
	require.Len(t, h.tasks(), 1)

	h.switchStorage(original)
	h.run()
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	require.Equal(t, held, h.claim())
	require.Equal(t, []string{teammateLifecycleQuestion}, teammateLifecycleTexts(h.messages()))
	require.Len(t, h.tasks(), 1)
}

func TestTeammateLifecycleNeverReplacesMissingUnusedClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	evidence := h.teammate().Status
	require.Zero(t, evidence.Epoch)
	h.switchStorage(h.emptyStorage())
	h.run()
	h.requireNoClaim()
	h.requireClaimLost(evidence)
}

func TestTeammateLifecycleRejectsOlderActiveClaim(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		prepare func(*teammateLifecycleHarness)
		advance func(*teammateLifecycleHarness)
		state   string
	}{
		{
			name: "before activation", state: teammateClaimPending,
			prepare: func(h *teammateLifecycleHarness) {
				h.inbox.inject(teammateActionActivate, false, storagev1.ErrUnavailable)
				h.run()
			},
			advance: func(h *teammateLifecycleHarness) { h.run() },
		},
		{
			name: "earlier epoch", state: teammateClaimHeld,
			prepare: func(h *teammateLifecycleHarness) { h.run() },
			advance: func(h *teammateLifecycleHarness) { h.startConversation() },
		},
		{
			name: "earlier stop generation", state: teammateClaimHeld,
			prepare: func(h *teammateLifecycleHarness) { h.run() },
			advance: func(h *teammateLifecycleHarness) {
				for _, suspend := range []bool{true, false} {
					h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = suspend })
					h.run()
				}
			},
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateLifecycleHarness(t)
			test.prepare(h)
			backup := h.backupStorage()
			test.advance(h)
			h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
			latest, evidence := h.path, h.teammate().Status

			h.switchStorage(backup)
			older := h.claim()
			require.Equal(t, test.state, older.State)
			h.run()
			h.run()
			require.Equal(t, older, h.claim())
			h.requireClaimLost(evidence)

			h.switchStorage(latest)
			h.run()
			h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
		})
	}
}

func TestTeammateLifecycleRejectsReplacedClaimGeneration(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	evidence := h.teammate().Status
	h.exec(`UPDATE teammate_claims SET generation = generation + 1 WHERE teammate_uid = ?`, h.uid)
	replaced := h.claim()
	h.run()
	h.requireClaimLost(evidence)
	require.Equal(t, replaced, h.claim())
}

func TestTeammateLifecycleReacquiresReleasedPendingClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.inbox.inject(teammateActionActivate, false, storagev1.ErrUnavailable)
	h.run()
	pending := h.claim()
	require.Equal(t, teammateClaimPending, pending.State)
	require.Equal(t, pending.Generation, h.teammate().Status.ClaimGeneration)
	_, err := h.store.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{
		TeammateScope: h.scope(), Action: teammateActionReleasePending,
	})
	require.NoError(t, err)

	h.run()
	require.Equal(t, teammateClaimHeld, h.claim().State)
	require.Greater(t, h.claim().Generation, pending.Generation)
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
}

func TestTeammateLifecycleRetiresWithoutActivatedClaim(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.inbox.inject(teammateActionActivate, false, storagev1.ErrUnavailable)
	h.run()
	require.NoError(t, h.client.Delete(t.Context(), h.teammate()))
	h.inbox.inject(teammateActionReleasePending, true, storagev1.ErrOutcomeUnknown)
	h.run()
	require.Contains(t, h.teammate().Finalizers, TeammateFinalizer)
	h.restart()
	h.run()
	h.requireRetired()
}

func TestTeammateLifecycleKeepsFinalizerWhenDeletingClaimIsLost(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	backup := h.backupStorage()
	h.startConversation()
	original, held, evidence := h.path, h.claim(), h.teammate().Status
	require.NoError(t, h.client.Delete(t.Context(), h.teammate()))

	h.switchStorage(h.emptyStorage())
	h.run()
	h.requireNoClaim()
	h.requireClaimLost(evidence)

	h.switchStorage(backup)
	older := h.claim()
	h.run()
	require.Equal(t, older, h.claim())
	h.requireClaimLost(evidence)
	require.Len(t, h.tasks(), 1)
	require.NotContains(t, h.tasks()[0].Annotations, labels.AnnotationCancelRequested)

	h.switchStorage(original)
	require.Equal(t, held, h.claim())
	h.run()
	require.Equal(t, teammateClaimRetiring, h.claim().State)
	h.setTaskPhase(h.tasks()[0].Name, corev1alpha1.TaskPhaseCancelled)
	h.settled = true
	h.run()
	require.Empty(t, h.tasks())
	h.run()
	h.requireRetired()
	require.Zero(t, h.privateRows(h.uid))
}

func TestTeammateLifecycleRetriesInterruptedRetirement(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		action    string
		committed bool
		purged    bool
		released  bool
	}{
		{name: "purge not committed", action: teammateActionPurge},
		{name: "purge committed", action: teammateActionPurge, committed: true},
		{name: "release not committed", action: teammateActionRelease, purged: true},
		{name: "release committed", action: teammateActionRelease, committed: true, purged: true, released: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateLifecycleHarness(t)
			h.settled = true
			h.run()
			h.mustSend("question", teammateLifecycleQuestion)
			h.run()
			running, _ := h.beginTurn()
			h.stageReply(running, teammateLifecycleReply)
			h.setTaskPhase(running.TaskName, corev1alpha1.TaskPhaseSucceeded)
			h.run()
			require.Len(t, h.messages(), 2)

			require.NoError(t, h.client.Delete(t.Context(), h.teammate()))
			h.run()
			require.Empty(t, h.tasks())
			h.inbox.inject(test.action, test.committed, storagev1.ErrOutcomeUnknown)
			h.run()
			require.False(t, h.inbox.pending())
			h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
			require.Contains(t, h.teammate().Finalizers, TeammateFinalizer)
			if test.released {
				h.requireNoClaim()
			} else {
				require.Equal(t, teammateClaimRetiring, h.claim().State)
			}

			if test.purged {
				h.requireCondition(teammateConditionRecordsPurged, metav1.ConditionTrue, teammateReasonRecordsPurged)
			} else {
				original, evidence := h.path, h.teammate().Status
				h.switchStorage(h.emptyStorage())
				h.run()
				h.requireClaimLost(evidence)
				h.switchStorage(original)
			}
			h.restart()
			h.run()
			h.requireRetired()
			require.Zero(t, h.privateRows(h.uid))
		})
	}
}

func TestTeammateLifecyclePurgesRestoredRecordsAfterRecordedPurge(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Suspend = true })
	h.run()
	h.mustSend("question", teammateLifecycleQuestion)
	h.run()
	require.Positive(t, h.privateRows(h.uid))
	backup := h.backupStorage()
	require.NoError(t, h.client.Delete(t.Context(), h.teammate()))
	h.inbox.inject(teammateActionRelease, false, storagev1.ErrUnavailable)
	h.run()
	h.requireCondition(teammateConditionRecordsPurged, metav1.ConditionTrue, teammateReasonRecordsPurged)

	h.switchStorage(backup)
	require.Positive(t, h.privateRows(h.uid))
	h.run()
	h.requireRetired()
	require.Zero(t, h.privateRows(h.uid))
}

func TestTeammateNeverReleasesBeforePurgeIsRecorded(t *testing.T) {
	t.Parallel()
	h := newTeammateHarness(t)
	h.run(t)
	require.NoError(t, h.client.Delete(t.Context(), h.teammate(t)))
	watchable, ok := h.client.(client.WithWatch)
	require.True(t, ok)
	h.reconciler.Client = interceptor.NewClient(watchable, interceptor.Funcs{
		SubResourceUpdate: func(context.Context, client.Client, string, client.Object, ...client.SubResourceUpdateOption) error {
			return apierrors.NewConflict(schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "teammates"},
				teammateTestName, errors.New("status changed"))
		},
	})
	h.run(t)
	require.True(t, h.inbox.purged)
	require.NotNil(t, h.inbox.claim)
	require.NotContains(t, h.inbox.actions, teammateActionRelease)
	require.Contains(t, h.teammate(t).Finalizers, TeammateFinalizer)

	h.reconciler.Client = h.client
	h.run(t)
	require.Nil(t, h.inbox.claim)
	key := client.ObjectKey{Namespace: teammateTestNamespace, Name: teammateTestName}
	require.True(t, apierrors.IsNotFound(h.client.Get(t.Context(), key, &corev1alpha1.Teammate{})))
}
