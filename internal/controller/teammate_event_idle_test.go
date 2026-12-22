package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateIdleReconciles = 3
	teammateIdleCreateTask = "create *v1alpha1.Task"
	teammateIdleClaimTurn  = "turn:" + teammateTurnActionClaim
	teammateIdleBindTurn   = "turn:" + teammateTurnActionBind
)

type teammateIdleActivity struct{ calls []string }

func (a *teammateIdleActivity) record(call string) { a.calls = append(a.calls, call) }

type teammateIdleClient struct {
	client.Client
	activity *teammateIdleActivity
}

func (c teammateIdleClient) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	c.activity.record(fmt.Sprintf("create %T", object))
	return c.Client.Create(ctx, object, options...)
}

func (c teammateIdleClient) Update(ctx context.Context, object client.Object, options ...client.UpdateOption) error {
	c.activity.record(fmt.Sprintf("update %T", object))
	return c.Client.Update(ctx, object, options...)
}

func (c teammateIdleClient) Patch(
	ctx context.Context, object client.Object, patch client.Patch, options ...client.PatchOption,
) error {
	c.activity.record(fmt.Sprintf("patch %T", object))
	return c.Client.Patch(ctx, object, patch, options...)
}

func (c teammateIdleClient) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	c.activity.record(fmt.Sprintf("delete %T", object))
	return c.Client.Delete(ctx, object, options...)
}

type teammateIdleInbox struct {
	storagev1.TeammateInboxStore
	activity *teammateIdleActivity
}

func (i teammateIdleInbox) ReconcileTeammateClaim(
	ctx context.Context, request storagev1.TeammateClaimRequest,
) (storagev1.TeammateClaim, error) {
	if request.Action != teammateActionInspect {
		i.activity.record("claim:" + request.Action)
	}
	return i.TeammateInboxStore.ReconcileTeammateClaim(ctx, request)
}

func (i teammateIdleInbox) AdmitTeammateInput(
	ctx context.Context, input storagev1.TeammateInput,
) (storagev1.TeammateReceipt, error) {
	i.activity.record("admit:" + input.Kind)
	return i.TeammateInboxStore.AdmitTeammateInput(ctx, input)
}

func (i teammateIdleInbox) AdvanceTeammateTurn(
	ctx context.Context, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	if request.Action != teammateTurnActionInspect {
		i.activity.record("turn:" + request.Action)
	}
	return i.TeammateInboxStore.AdvanceTeammateTurn(ctx, request)
}

func observeTeammateIdle(h *teammateLifecycleHarness) *teammateIdleActivity {
	activity := &teammateIdleActivity{}
	h.reconciler.Client = teammateIdleClient{Client: h.client, activity: activity}
	h.reconciler.Inbox = teammateIdleInbox{TeammateInboxStore: h.inbox, activity: activity}
	return activity
}

func reconcileTeammateIdle(h *teammateLifecycleHarness) {
	h.t.Helper()
	for range teammateIdleReconciles {
		h.run()
	}
}

func teammateIdleSubscriptions(activeUntil time.Time) []corev1alpha1.TeammateEventSubscription {
	return []corev1alpha1.TeammateEventSubscription{
		{
			Name: "build-failed", Source: "ci.example.org", Type: "build.failed",
			ServiceAccountName: "build-notifier", ActiveUntil: metav1.NewTime(activeUntil),
		},
		{
			Name: "deploy-finished", Source: "cd.example.org", Type: "deploy.finished",
			ServiceAccountName: "deploy-notifier", ActiveUntil: metav1.NewTime(activeUntil),
		},
	}
}

func setTeammateIdleSubscriptions(h *teammateLifecycleHarness, events []corev1alpha1.TeammateEventSubscription) {
	h.t.Helper()
	h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Events = events })
	teammate := h.teammate()
	require.Empty(h.t, corev1alpha1.ValidateTeammate(teammate))
	require.Len(h.t, teammate.Spec.Wake.Events, len(events))
}

func requireTeammateIdle(h *teammateLifecycleHarness, claim storagev1.TeammateClaim) {
	h.t.Helper()
	require.Equal(h.t, claim, h.claim())
	require.Equal(h.t, teammateClaimHeld, claim.State)
	require.Empty(h.t, claim.ActiveEntryID)
	require.Zero(h.t, claim.Queued)
	require.Zero(h.t, claim.Epoch)
	require.Empty(h.t, h.tasks())
	require.Zero(h.t, h.privateRows(h.uid))
	h.requireNoPublicCopy()
	h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
	status := h.teammate().Status
	require.Nil(h.t, status.LastWakeTime)
	require.Nil(h.t, meta.FindStatusCondition(status.Conditions, teammateConditionWake))
}

func TestTeammateSubscriptionsAloneStartNoWork(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	activeUntil := h.nominal.Add(48 * time.Hour)
	setTeammateIdleSubscriptions(h, teammateIdleSubscriptions(activeUntil))
	reconcileTeammateIdle(h)
	claim := h.claim()
	requireTeammateIdle(h, claim)
	version := h.teammate().ResourceVersion

	activity := observeTeammateIdle(h)
	for _, now := range []time.Time{
		h.nominal, h.nominal.Add(teammatePollInterval), h.nominal.Add(time.Hour), h.nominal.Add(24 * time.Hour),
		activeUntil, activeUntil.Add(time.Second), h.nominal.Add(2 * corev1alpha1.DefaultTeammateMaxAge),
	} {
		h.now = now
		reconcileTeammateIdle(h)
		require.Empty(t, activity.calls, now)
		require.Equal(t, version, h.teammate().ResourceVersion, now)
		requireTeammateIdle(h, claim)
	}

	h.now = h.nominal
	h.restart()
	activity = observeTeammateIdle(h)
	reconcileTeammateIdle(h)
	require.Empty(t, activity.calls)
	require.Equal(t, version, h.teammate().ResourceVersion)
	requireTeammateIdle(h, claim)

	receipt, err := h.store.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{
		TeammateScope: h.scope(), Kind: storagev1.TeammateInputKindEvent, Key: "event-1",
		EventActiveUntil: activeUntil,
		Text:             `Event subscription "build-failed" fired. Follow your charter.`,
	})
	require.NoError(t, err)
	reconcileTeammateIdle(h)
	require.Equal(t, []string{teammateIdleClaimTurn, teammateIdleCreateTask, teammateIdleBindTurn}, activity.calls)
	require.Len(t, h.tasks(), 1)
	require.Equal(t, receipt.EntryID, h.turn().EntryID)
	require.Nil(t, h.teammate().Status.LastWakeTime)
}

func TestTeammateSubscriptionEditsStartNoWork(t *testing.T) {
	t.Parallel()
	h := newTeammateLifecycleHarness(t)
	h.run()
	claim := h.claim()
	requireTeammateIdle(h, claim)

	for _, edit := range []struct {
		name   string
		events []corev1alpha1.TeammateEventSubscription
	}{
		{name: "add", events: teammateIdleSubscriptions(h.nominal.Add(time.Hour))},
		{name: "renew", events: teammateIdleSubscriptions(h.nominal.Add(48 * time.Hour))},
		{name: "expire", events: teammateIdleSubscriptions(h.nominal.Add(-time.Hour))},
		{name: "remove"},
	} {
		setTeammateIdleSubscriptions(h, edit.events)
		activity := observeTeammateIdle(h)
		reconcileTeammateIdle(h)
		require.Equal(t, []string{"claim:" + teammateActionActivate}, activity.calls, edit.name)
		requireTeammateIdle(h, claim)
	}
}

func TestTeammateSubscriptionsKeepScheduledWakes(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		subscribed bool
	}{
		{name: "schedule only"},
		{name: "schedule and subscriptions", subscribed: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateLifecycleHarness(t)
			h.updateSpec(func(spec *corev1alpha1.TeammateSpec) { spec.Wake.Schedule = teammateScheduleHourly })
			if test.subscribed {
				setTeammateIdleSubscriptions(h, teammateIdleSubscriptions(h.nominal.Add(48*time.Hour)))
			}
			reconcileTeammateIdle(h)
			claim := h.claim()
			requireTeammateIdle(h, claim)

			activity := observeTeammateIdle(h)
			h.now = h.nominal.Add(-time.Second)
			reconcileTeammateIdle(h)
			require.Empty(t, activity.calls)
			requireTeammateIdle(h, claim)

			for _, elapsed := range []time.Duration{5 * time.Second, 10 * time.Second, 30 * time.Minute} {
				h.now = h.nominal.Add(elapsed)
				reconcileTeammateIdle(h)
				require.Equal(t, []string{
					"admit:" + teammateInputWake, teammateIdleClaimTurn, teammateIdleCreateTask, teammateIdleBindTurn,
				}, activity.calls, elapsed)
			}
			require.Len(t, h.tasks(), 1)
			messages := h.messages()
			require.Len(t, messages, 1)
			require.Equal(t, teammateInputWake, messages[0].Kind)
			require.Equal(t, messages[0].EntryID, h.turn().EntryID)
			requireTeammateWake(t, h.teammate(), metav1.ConditionTrue, teammateReasonWakeQueued,
				"The wake scheduled for "+h.nominal.Format(time.RFC3339)+" was queued")
			last := h.teammate().Status.LastWakeTime
			require.NotNil(t, last)
			require.True(t, h.nominal.Equal(last.Time))
		})
	}
}
