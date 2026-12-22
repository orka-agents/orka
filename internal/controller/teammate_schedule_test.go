package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const teammateScheduleHourly = "0 * * * *"

type teammateScheduleInbox struct {
	*fakeTeammateInbox
	skipped  string
	err      error
	admitted []time.Time
}

func (i *teammateScheduleInbox) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	i.admitted = append(i.admitted, input.ScheduledAt)
	if i.err != nil {
		return storagev1.TeammateReceipt{}, i.err
	}
	if i.skipped != "" {
		return storagev1.TeammateReceipt{State: i.skipped}, nil
	}
	return i.fakeTeammateInbox.AdmitTeammateInput(ctx, input)
}

type teammateScheduleLostReceipt struct {
	storagev1.TeammateInboxStore
	receipts []storagev1.TeammateReceipt
}

func (i *teammateScheduleLostReceipt) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	receipt, err := i.TeammateInboxStore.AdmitTeammateInput(ctx, input)
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	i.receipts = append(i.receipts, receipt)
	return storagev1.TeammateReceipt{}, storagev1.ErrOutcomeUnknown
}

func newTeammateScheduleHarness(t *testing.T) (*teammateHarness, *teammateScheduleInbox) {
	t.Helper()
	h := newTeammateHarness(t)
	inbox := &teammateScheduleInbox{fakeTeammateInbox: h.inbox}
	h.reconciler.Inbox = inbox
	teammate := h.teammate(t)
	teammate.Spec.Wake.Schedule = teammateScheduleHourly
	require.NoError(t, h.client.Update(t.Context(), teammate))
	h.run(t)
	require.Empty(t, inbox.admitted)
	return h, inbox
}

func requireTeammateWake(t *testing.T, teammate *corev1alpha1.Teammate, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	wake := meta.FindStatusCondition(teammate.Status.Conditions, teammateConditionWake)
	require.NotNil(t, wake)
	require.Equal(t, message, wake.Message)
	require.Equal(t, reason, wake.Reason)
	require.Equal(t, status, wake.Status)
}

func TestTeammateScheduleReportsExactSkipReason(t *testing.T) {
	t.Parallel()
	const generic = " was skipped because a wake is waiting or the limit was reached"
	cases := []struct {
		name, skipped string
		err           error
		reason        string
		outcome       string
	}{
		{
			name: "waiting", skipped: "SkippedWaiting", reason: teammateReasonWakeLimited,
			outcome: " was skipped because an earlier scheduled wake is still waiting",
		},
		{
			name: "hourly", skipped: "SkippedHourlyLimit", reason: teammateReasonWakeLimited,
			outcome: " was skipped because the hourly wake limit was reached",
		},
		{
			name: "daily", skipped: "SkippedDailyLimit", reason: teammateReasonWakeLimited,
			outcome: " was skipped because the daily wake limit was reached",
		},
		{
			name: "suspended", skipped: "SkippedSuspended", reason: teammateReasonWakeLimited,
			outcome: " was skipped because the Teammate was suspended",
		},
		{
			name: "missed", skipped: "SkippedMissed", reason: teammateReasonWakeMissed,
			outcome: " was missed and skipped",
		},
		{name: "unrecognized", skipped: "SkippedLater", reason: teammateReasonWakeLimited, outcome: generic},
		{name: "capacity", err: storagev1.ErrCapacity, reason: teammateReasonWakeLimited, outcome: generic},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h, inbox := newTeammateScheduleHarness(t)
			inbox.skipped, inbox.err = test.skipped, test.err
			nine := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
			for _, elapsed := range []time.Duration{5 * time.Second, 10 * time.Second, 2 * time.Minute, 50 * time.Minute} {
				h.now = nine.Add(elapsed)
				h.run(t)
				require.Equal(t, []time.Time{nine}, inbox.admitted, elapsed)
				requireTeammateWake(t, h.teammate(t), metav1.ConditionFalse, test.reason,
					"The wake scheduled for 2026-12-14T09:00:00Z"+test.outcome)
			}
			require.Nil(t, h.teammate(t).Status.LastWakeTime)
			h.requireCondition(t, teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)

			h.now = nine.Add(time.Hour + 5*time.Second)
			h.run(t)
			require.Equal(t, []time.Time{nine, nine.Add(time.Hour)}, inbox.admitted)
			requireTeammateWake(t, h.teammate(t), metav1.ConditionFalse, test.reason,
				"The wake scheduled for 2026-12-14T10:00:00Z"+test.outcome)

			inbox.skipped, inbox.err = "", nil
			h.now = nine.Add(2*time.Hour + 5*time.Second)
			h.run(t)
			requireTeammateWake(t, h.teammate(t), metav1.ConditionTrue, teammateReasonWakeQueued,
				"The wake scheduled for 2026-12-14T11:00:00Z was queued")
			last := h.teammate(t).Status.LastWakeTime
			require.NotNil(t, last)
			require.True(t, nine.Add(2*time.Hour).Equal(last.Time))
		})
	}
}

func TestTeammateScheduleReportsLaterMissedWakeAfterSkip(t *testing.T) {
	t.Parallel()
	h, inbox := newTeammateScheduleHarness(t)
	inbox.skipped = "SkippedWaiting"
	h.now = time.Date(2026, 12, 14, 9, 0, 5, 0, time.UTC)
	h.run(t)
	h.now = h.now.Add(90 * time.Minute)
	h.run(t)
	require.Len(t, inbox.admitted, 1)
	requireTeammateWake(t, h.teammate(t), metav1.ConditionFalse, teammateReasonWakeMissed,
		"Earlier scheduled wakes were missed and skipped")
}

func TestTeammateScheduleRecoversExactSkipReasonFromSQLite(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, state, cause string
		active             bool
		limit              func(*corev1alpha1.TeammateSpec)
	}{
		{
			name: "waiting", state: "SkippedWaiting", active: true,
			cause: "an earlier scheduled wake is still waiting",
		},
		{
			name: "hourly", state: "SkippedHourlyLimit", cause: "the hourly wake limit was reached",
			limit: func(spec *corev1alpha1.TeammateSpec) { spec.Wake.MaxTurnsPerHour = new(int32(1)) },
		},
		{
			name: "daily", state: "SkippedDailyLimit", cause: "the daily wake limit was reached",
			limit: func(spec *corev1alpha1.TeammateSpec) { spec.Wake.MaxTurnsPerDay = new(int32(1)) },
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newTeammateLifecycleHarness(t)
			h.updateSpec(func(spec *corev1alpha1.TeammateSpec) {
				spec.Wake.Schedule = teammateScheduleHourly
				if test.limit != nil {
					test.limit(spec)
				}
			})
			h.run()
			if test.active {
				h.mustSend("active", teammateLifecycleQuestion)
				h.run()
			}
			h.now = h.nominal.Add(5 * time.Second)
			h.run()
			h.requireCondition(teammateConditionWake, metav1.ConditionTrue, teammateReasonWakeQueued)
			before := h.messages()

			lost := &teammateScheduleLostReceipt{TeammateInboxStore: h.inbox}
			h.reconciler.Inbox = lost
			due := h.nominal.Add(time.Hour)
			h.now = due.Add(5 * time.Second)
			h.run()
			require.Equal(t, []storagev1.TeammateReceipt{{State: test.state}}, lost.receipts)
			h.requireCondition(teammateConditionReady, metav1.ConditionFalse, teammateReasonStoreUnavailable)
			h.requireCondition(teammateConditionWake, metav1.ConditionTrue, teammateReasonWakeQueued)

			h.restart()
			for _, elapsed := range []time.Duration{20 * time.Second, 25 * time.Second, 5 * time.Minute} {
				h.now = due.Add(elapsed)
				h.run()
				requireTeammateWake(t, h.teammate(), metav1.ConditionFalse, teammateReasonWakeLimited,
					"The wake scheduled for "+due.Format(time.RFC3339)+" was skipped because "+test.cause)
			}
			require.Equal(t, before, h.messages())
			last := h.teammate().Status.LastWakeTime
			require.NotNil(t, last)
			require.True(t, h.nominal.Equal(last.Time))
			h.requireCondition(teammateConditionReady, metav1.ConditionTrue, teammateReasonReady)
		})
	}
}

func TestTeammateReportedWakeReadsOnlyWakeReports(t *testing.T) {
	t.Parallel()
	nine := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name, conditionType, message string
		want                         time.Time
	}{
		{name: "queued", conditionType: teammateConditionWake, message: "The wake scheduled for 2026-12-14T09:00:00Z was queued", want: nine},
		{name: "missed earlier", conditionType: teammateConditionWake, message: "Earlier scheduled wakes were missed and skipped"},
		{name: "malformed", conditionType: teammateConditionWake, message: "The wake scheduled for later was queued"},
		{name: "other condition", conditionType: teammateConditionReady, message: "The wake scheduled for 2026-12-14T09:00:00Z was queued"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reported := teammateReportedWake([]metav1.Condition{{Type: test.conditionType, Message: test.message}})
			require.True(t, test.want.Equal(reported), "reported = %s", reported)
		})
	}
	require.True(t, teammateReportedWake(nil).IsZero())
}
