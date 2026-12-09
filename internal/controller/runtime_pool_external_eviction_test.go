// Copyright (c) 2026. MIT License - see LICENSE file for details.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	workspacev1alpha1 "github.com/orka-agents/orka-workspace/api/v1alpha1"
	workspaceprovider "github.com/orka-agents/orka-workspace/sdk"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func suspendableNativeWorkspace(t *testing.T) func(*externalRuntimePoolFixture) {
	return func(f *externalRuntimePoolFixture) {
		t.Helper()
		workspace := f.currentWorkspace(t)
		workspace.Spec.Lifecycle.AllowedOnDetach = append(workspace.Spec.Lifecycle.AllowedOnDetach, workspacev1alpha1.WorkspaceOnDetachSuspend)
		workspace.Annotations[acpWorkspaceSuspendModeAnnotation] = "DataOnly"
		if err := f.r.Update(t.Context(), workspace); err != nil {
			t.Fatal(err)
		}
	}
}

func terminateNativeWorker(t *testing.T, f *externalRuntimePoolFixture, worker corev1.Pod) {
	t.Helper()
	current := &corev1.Pod{}
	if err := f.r.APIReader.Get(t.Context(), client.ObjectKeyFromObject(&worker), current); err != nil {
		t.Fatal(err)
	}
	current.Finalizers = append(current.Finalizers, "test.orka.ai/observe-termination")
	if err := f.r.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	if err := f.r.Delete(t.Context(), current, client.GracePeriodSeconds(3600)); err != nil {
		t.Fatal(err)
	}
}

func evictionRecord(t *testing.T, f *externalRuntimePoolFixture) *externalRuntimeEviction {
	t.Helper()
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	record, err := externalRuntimeEvictionRecord(&pool)
	if err != nil {
		t.Fatal(err)
	}
	return record
}

func evictionCondition(t *testing.T, f *externalRuntimePoolFixture) *metav1.Condition {
	t.Helper()
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	return meta.FindStatusCondition(pool.Status.Conditions, corev1alpha1.RuntimePoolConditionWorkerEviction)
}

func quiescentEvictionProbe(f *externalRuntimePoolFixture, pod *corev1.Pod, reason string) RuntimePoolProbeResult {
	probe := runtimePoolValidProbe(f.pool, pod, "native-recycle-boot", true)
	probe.Status.Drain.Reason = reason
	return probe
}

func withActivePrompt(probe RuntimePoolProbeResult) RuntimePoolProbeResult {
	const sessionUID = harnessv2.RuntimeSessionUID("evicted-session-uid")
	probe.Status.Sessions = []harnessv2.RuntimeSessionStatus{{RuntimeSessionID: "evicted-session", RuntimeSessionUID: sessionUID, Generation: 1,
		State: harnessv2.RuntimeSessionStatePromptRunning, ActivePromptID: "accepted-prompt", LastTransitionAt: runtimePoolTestNow}}
	probe.Status.ActivePrompts = []harnessv2.ActivePromptStatus{{RuntimeSessionUID: sessionUID, SessionGeneration: 1, TaskUID: "task-uid", TaskAttempt: 1,
		PromptID: "accepted-prompt", LeaseExpiresAt: runtimePoolTestNow.Add(time.Minute), FrameSequence: 3, StartedAt: runtimePoolTestNow.Add(-time.Minute)}}
	probe.Status.Pressure.ResidentSessions, probe.Status.Pressure.ActivePrompts = 1, 1
	if err := probe.Status.Validate(); err != nil {
		panic(err)
	}
	return probe
}

func TestExternalNativeWorkerTerminationDrainsBeforeSuspendOnly(t *testing.T) {
	t.Parallel()
	f, w, pod, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	if !externalWorkspaceSuspendable(w, false) {
		t.Fatal("fixture workspace is not data-only suspendable")
	}
	terminateNativeWorker(t, f, worker)

	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || !record.matches(f.currentWorkspace(t)) || record.Source != externalEvictionSourceWorker || !record.Suspendable {
		t.Fatalf("worker termination was not recorded for the exact instance: %#v", record)
	}
	if want := record.SignaledAt.Add(harnessv2.WorkerEvictionSuspendWindow); !record.Deadline.Equal(want) {
		t.Fatalf("eviction deadline = %s, want the worker shutdown budget %s", record.Deadline, want)
	}
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != booleanTrueValue || pool.Status.AdmissionState == corev1alpha1.RuntimePoolAdmissionAccepting ||
		pool.Status.ActiveInstance == nil || pool.Status.ActiveInstance.PodUID != string(pod.UID) {
		t.Fatalf("eviction did not close admission while preserving the exact instance: %#v", pool.Status)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDraining {
		t.Fatalf("eviction condition = %#v", condition)
	}

	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if f.supervisor.drainCalls == 0 || f.supervisor.drainReason != harnessv2.DrainReasonWorkspaceSuspend {
		t.Fatalf("eviction drain calls=%d reason=%q, want a workspace_suspend drain", f.supervisor.drainCalls, f.supervisor.drainReason)
	}
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("retirement authorized before drain settlement: %#v", retirement)
	}

	f.supervisor.probe = withActivePrompt(quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkerEviction))
	runtimePoolReconcile(t, f.r, f.pool)
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized while an accepted prompt was running: %#v", retirement)
	}
	if message := runtimePoolTestGetPool(t, f.r, f.pool).Status.Message; message != "waiting for runtime drain settlement" {
		t.Fatalf("busy evicted runtime was not held at drain settlement: %q", message)
	}

	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkerEviction)
	runtimePoolReconcile(t, f.r, f.pool)
	current := f.currentWorkspace(t)
	retirement := current.Spec.Retirement
	if retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.Identity != current.Status.Allocation.Identity || retirement.Sequence != current.Spec.Workload.Sequence {
		t.Fatalf("quiescent evicted runtime did not earn an exact Suspend: %#v", retirement)
	}
	if current.Spec.DesiredState != workspacev1alpha1.ExecutionWorkspaceDesiredReady {
		t.Fatal("eviction changed the workspace's desired state")
	}
	if want := metav1.NewTime(evictionRecord(t, f).Deadline.Truncate(time.Second)); retirement.NotAfter == nil || !retirement.NotAfter.Equal(&want) {
		t.Fatalf("eviction Suspend notAfter = %v, want the eviction deadline %v", retirement.NotAfter, want)
	}
}

func TestExternalNativeEvictionNeverAuthorizesSuspendAfterDeadline(t *testing.T) {
	t.Parallel()
	f, _, pod, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	terminateNativeWorker(t, f, worker)
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil {
		t.Fatal("eviction was not recorded")
	}
	f.r.Now = func() time.Time { return record.Deadline }
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkerEviction)
	for range 4 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized at the eviction deadline: %#v", retirement)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("deadline condition = %#v", condition)
	}

	w := f.currentWorkspace(t)
	w.Status.State = workspacev1alpha1.ExecutionWorkspaceStateFailed
	if err := f.r.Status().Update(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementStop {
		t.Fatalf("failed evicted instance retirement = %#v, want Stop", retirement)
	}
}

func TestExternalNativeEvictionOfNonSuspendableWorkspaceKeepsLostInstanceSemantics(t *testing.T) {
	t.Parallel()
	f, _, _, worker := nativeRecycleReviewFixture(t)
	terminateNativeWorker(t, f, worker)
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Suspendable {
		t.Fatalf("non-suspendable eviction record = %#v", record)
	}
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != "" || pool.Status.AdmissionState == corev1alpha1.RuntimePoolAdmissionAccepting {
		t.Fatalf("non-suspendable eviction requested retirement or kept admission open: %#v", pool.Status)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionNotSuspendable {
		t.Fatalf("non-suspendable eviction condition = %#v", condition)
	}
	if f.currentWorkspace(t).Spec.Retirement != nil {
		t.Fatal("non-suspendable eviction authorized retirement")
	}
}

func TestExternalNativeSupervisorEvictionSignalStartsEviction(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	probe := runtimePoolValidProbe(f.pool, &pod, "native-recycle-boot", true)
	signaledAt := runtimePoolTestNow.Add(-2 * time.Minute)
	probe.Status.Drain.Reason = harnessv2.DrainReasonWorkerEviction
	probe.Status.Drain.RequestedAt = signaledAt
	f.supervisor.probe = withActivePrompt(probe)
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Source != externalEvictionSourceSupervisor || !record.SignaledAt.Equal(signaledAt) ||
		!record.Deadline.Equal(signaledAt.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("supervisor eviction record = %#v", record)
	}
	if pool := runtimePoolTestGetPool(t, f.r, f.pool); pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != booleanTrueValue {
		t.Fatal("supervisor eviction did not request exact retirement")
	}

	f2, _, pod2, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	future := runtimePoolValidProbe(f2.pool, &pod2, "native-recycle-boot", true)
	future.Status.Drain.Reason = harnessv2.DrainReasonWorkerEviction
	future.Status.Drain.RequestedAt = runtimePoolTestNow.Add(time.Hour)
	f2.supervisor.probe = future
	runtimePoolReconcile(t, f2.r, f2.pool)
	if record := evictionRecord(t, f2); record == nil || !record.Deadline.Equal(runtimePoolTestNow.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("future supervisor signal extended the eviction window: %#v", record)
	}
}

func TestExternalNativeSupervisorEvictionDuringCapacityDrainStartsEviction(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	probe := runtimePoolValidProbe(f.pool, &pod, "native-recycle-boot", true)
	signaledAt := runtimePoolTestNow.Add(-2 * time.Minute)
	probe.Status.Drain.Reason = harnessv2.DrainReasonSessionIdentityCapacity
	probe.Status.Drain.WorkerEvictionAt = signaledAt
	probe.Status.SessionIdentityCapacity.Remaining = probe.Status.SessionIdentityCapacity.ExhaustionReserve
	if err := probe.Status.Validate(); err != nil {
		t.Fatal(err)
	}
	f.supervisor.probe = probe
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Source != externalEvictionSourceSupervisor || !record.SignaledAt.Equal(signaledAt) ||
		!record.Deadline.Equal(signaledAt.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("eviction during a capacity drain = %#v", record)
	}
	if pool := runtimePoolTestGetPool(t, f.r, f.pool); pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != booleanTrueValue {
		t.Fatal("eviction during a capacity drain did not request exact retirement")
	}
}

func TestExternalSupervisorEvictionDuringSuspendDrainIsGatedByItsDeadline(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	startRetirementDrain(t, f)
	late := quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	late.Status.Drain.WorkerEvictionAt = runtimePoolTestNow.Add(-harnessv2.WorkerEvictionSuspendWindow - time.Minute)
	f.supervisor.probe = late
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Source != externalEvictionSourceSupervisor || !record.Deadline.Equal(late.Status.Drain.WorkerEvictionAt.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("eviction during a suspension drain = %#v", record)
	}
	for range 2 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized after the eviction window reported during a suspension drain: %#v", retirement)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("deadline condition = %#v", condition)
	}
}

func TestExternalNativeEvictionKeepsEarliestSignalAndShortestWindow(t *testing.T) {
	t.Parallel()
	f, w, _, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	early := runtimePoolTestNow.Add(-10 * time.Minute)
	if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceSupervisor, early, early.Add(harnessv2.WorkerEvictionSuspendWindow)); err != nil {
		t.Fatal(err)
	}
	pool = runtimePoolTestGetPool(t, f.r, f.pool)
	spot := runtimePoolTestNow.Add(15 * time.Second)
	if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, spot); err != nil {
		t.Fatal(err)
	}
	record := evictionRecord(t, f)
	if record == nil || !record.SignaledAt.Equal(early) || !record.Deadline.Equal(spot) || record.Source != externalEvictionSourceSupervisor {
		t.Fatalf("merged eviction record = %#v", record)
	}
}

func TestExternalRuntimeEvictionRecordBindsExactInstance(t *testing.T) {
	t.Parallel()
	f, w, _, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	stale := externalRuntimeEviction{WorkspaceUID: w.UID, Sequence: w.Status.Allocation.Sequence + 1, Identity: w.Status.Allocation.Identity,
		Source: externalEvictionSourceWorker, SignaledAt: runtimePoolTestNow.Add(-time.Hour), Deadline: runtimePoolTestNow.Add(-time.Minute), Suspendable: true}
	encoded, err := json.Marshal(stale)
	if err != nil {
		t.Fatal(err)
	}
	pool.Annotations[externalRuntimeEvictionAnnotation] = string(encoded)
	if f.r.externalEvictionDeadlineExceeded(&pool, w) {
		t.Fatal("an eviction record for another instance gated this instance")
	}
	pool.Annotations[externalRuntimeEvictionAnnotation] = "{not json"
	if !f.r.externalEvictionDeadlineExceeded(&pool, w) {
		t.Fatal("a malformed eviction record did not fail closed")
	}
}

func TestExternalWorkerEvictionSignal(t *testing.T) {
	t.Parallel()
	now := runtimePoolTestNow
	deleting := metav1.NewTime(now.Add(time.Hour))
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deleting, DeletionGracePeriodSeconds: ptr.To[int64](3600)}}
	signaledAt, deadline, evicting := externalWorkerEvictionSignal(pod, now.Add(time.Minute))
	if !evicting || !signaledAt.Equal(now) || !deadline.Equal(now.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("pod deletion signal = %s, %s, %t", signaledAt, deadline, evicting)
	}
	spot := metav1.NewTime(now.Add(15 * time.Second))
	pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &spot, DeletionGracePeriodSeconds: ptr.To[int64](15)}}
	if _, deadline, evicting := externalWorkerEvictionSignal(pod, now); !evicting || !deadline.Equal(spot.Time) {
		t.Fatalf("short grace deadline = %s, want the Pod deadline %s", deadline, spot.Time)
	}
	pod = &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: podConditionDisruptionTarget, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now)}}}}
	if signaledAt, deadline, evicting := externalWorkerEvictionSignal(pod, now.Add(time.Minute)); !evicting || !signaledAt.Equal(now) || !deadline.Equal(now.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("disruption target signal = %s, %s, %t", signaledAt, deadline, evicting)
	}
	if _, _, evicting := externalWorkerEvictionSignal(&corev1.Pod{}, now); evicting {
		t.Fatal("a running worker was reported as evicting")
	}
	future := metav1.NewTime(now.Add(10 * time.Minute))
	pod = &corev1.Pod{Status: corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: podConditionDisruptionTarget, Status: corev1.ConditionTrue, LastTransitionTime: future}}}}
	if signaledAt, deadline, evicting := externalWorkerEvictionSignal(pod, now); !evicting || !signaledAt.Equal(now) || deadline.After(now.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("future disruption target signal = %s, %s, %t; want it clamped to now", signaledAt, deadline, evicting)
	}
	skewed := metav1.NewTime(now.Add(time.Hour + 10*time.Minute))
	pod = &corev1.Pod{ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &skewed, DeletionGracePeriodSeconds: ptr.To[int64](3600)}}
	if signaledAt, deadline, evicting := externalWorkerEvictionSignal(pod, now); !evicting || !signaledAt.Equal(now) || deadline.After(now.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("future deletion signal = %s, %s, %t; want it clamped to now", signaledAt, deadline, evicting)
	}
}

func TestExternalWorkerEvictionSignalKeepsEarliestSignalAndDeadline(t *testing.T) {
	t.Parallel()
	now := runtimePoolTestNow
	disrupted := now.Add(-20 * time.Minute)
	disruption := corev1.PodCondition{Type: podConditionDisruptionTarget, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(disrupted)}

	deleting := metav1.NewTime(disrupted.Add(10*time.Minute + time.Hour))
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &deleting, DeletionGracePeriodSeconds: ptr.To[int64](3600)},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{disruption}},
	}
	signaledAt, deadline, evicting := externalWorkerEvictionSignal(pod, now)
	if !evicting || !signaledAt.Equal(disrupted) || !deadline.Equal(disrupted.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("signal = %s, %s, %t; want the disruption's window %s to %s",
			signaledAt, deadline, evicting, disrupted, disrupted.Add(harnessv2.WorkerEvictionSuspendWindow))
	}

	short := metav1.NewTime(disrupted.Add(10*time.Minute + 15*time.Second))
	pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &short, ptr.To[int64](15)
	signaledAt, deadline, evicting = externalWorkerEvictionSignal(pod, now)
	if !evicting || !signaledAt.Equal(disrupted) || !deadline.Equal(short.Time) {
		t.Fatalf("signal = %s, %s, %t; want %s to the Pod deadline %s", signaledAt, deadline, evicting, disrupted, short.Time)
	}

	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	pod.DeletionTimestamp, pod.DeletionGracePeriodSeconds = &deleting, ptr.To[int64](3600)
	deleted := disrupted.Add(10 * time.Minute)
	signaledAt, deadline, evicting = externalWorkerEvictionSignal(pod, now)
	if !evicting || !signaledAt.Equal(deleted) || !deadline.Equal(deleted.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("signal = %s, %s, %t; want the deletion's window from %s", signaledAt, deadline, evicting, deleted)
	}
}

func TestExternalEvictionFromFutureDisruptionTargetNeverExtendsTheWindow(t *testing.T) {
	t.Parallel()
	f, _, pod, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	now := f.r.now()
	current := &corev1.Pod{}
	if err := f.r.APIReader.Get(t.Context(), client.ObjectKeyFromObject(&worker), current); err != nil {
		t.Fatal(err)
	}
	current.Status.Conditions = append(current.Status.Conditions, corev1.PodCondition{
		Type: podConditionDisruptionTarget, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(now.Add(10 * time.Minute)),
	})
	if err := f.r.Status().Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Source != externalEvictionSourceWorker {
		t.Fatalf("disruption target was not recorded as an eviction: %#v", record)
	}
	cutoff := now.Add(harnessv2.WorkerEvictionSuspendWindow)
	if record.SignaledAt.After(now) || record.Deadline.After(cutoff) {
		t.Fatalf("future disruption target extended the eviction window: signaled %s, deadline %s, want no later than %s", record.SignaledAt, record.Deadline, cutoff)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	f.supervisor.afterProbe = func() { f.r.Now = func() time.Time { return cutoff } }
	runtimePoolReconcile(t, f.r, f.pool)
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized after the worker's real shutdown cutoff: %#v", retirement)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("deadline condition = %#v", condition)
	}
}

func TestExternalTerminatingWorkerIsReachableOnlyForCleanup(t *testing.T) {
	t.Parallel()
	f, w, _, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	terminateNativeWorker(t, f, worker)
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	_, err := f.r.attestExternalWorkspaceStartup(t.Context(), w.Spec.Workload, w.Status.Allocation.Startup)
	var eviction *externalWorkerEvictionError
	if !errors.As(err, &eviction) || !errors.Is(err, workspaceprovider.ErrStaleIdentity) {
		t.Fatalf("admission attestation of a terminating worker = %v", err)
	}
	if _, err := runtimePoolWorkspaceStartupPod(t.Context(), f.r.APIReader, &pool); err == nil {
		t.Fatal("admission endpoint resolved to a terminating worker")
	}
	if _, err := runtimePoolWorkspaceCleanupPod(t.Context(), f.r.APIReader, &pool); err != nil {
		t.Fatalf("cleanup endpoint could not reach the terminating worker: %v", err)
	}
	if _, err := f.r.attestExternalRetiringWorkspaceStartup(t.Context(), w.Spec.Workload, w.Status.Allocation.Startup); err != nil {
		t.Fatalf("retirement attestation rejected the exact terminating worker: %v", err)
	}
}

func TestExternalEvictionSettlesAsSuspendedOnlyWithRetainedData(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		retained          bool
		failed            bool
		lateAuthorization bool
		staleReport       bool
		want              string
	}{
		{name: "suspended", retained: true, want: corev1alpha1.RuntimePoolReasonEvictionSuspended},
		{name: "no retained data", want: corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded},
		{name: "failed", retained: true, failed: true, want: corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded},
		{name: "provider observed the authorization after its deadline", retained: true, lateAuthorization: true, want: corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded},
		{name: "stale breach report from an earlier generation", retained: true, lateAuthorization: true, staleReport: true, want: corev1alpha1.RuntimePoolReasonEvictionSuspended},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, w, _, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
			pool := runtimePoolTestGetPool(t, f.r, f.pool)
			if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, runtimePoolTestNow.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			w.Status.Allocation.State = workspacev1alpha1.AllocationStopped
			w.Status.Allocation.Startup = nil
			if test.retained {
				w.Status.Allocation.RetainedData = &workspacev1alpha1.RetainedDataReference{ID: "retained", SourceInstance: w.Status.Allocation.Identity, ProofSHA256: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
			}
			if test.failed {
				w.Status.State = workspacev1alpha1.ExecutionWorkspaceStateFailed
			}
			if test.lateAuthorization {
				meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: string(workspacev1alpha1.ConditionWorkspaceDataPlaneReady), Status: metav1.ConditionFalse,
					Reason: string(workspacev1alpha1.ReasonSuspendDeadlineExceeded), Message: workspaceprovider.SuspendDeadlineExceededMessage, ObservedGeneration: w.Generation})
				if test.staleReport {
					w.Generation++
				}
			}
			pool = runtimePoolTestGetPool(t, f.r, f.pool)
			if _, err := f.r.externalPoolStopped(t.Context(), &pool, w); err != nil {
				t.Fatal(err)
			}
			pool = runtimePoolTestGetPool(t, f.r, f.pool)
			if pool.Annotations[externalRuntimeEvictionAnnotation] == "" || externalEvictionSettlementPending(&pool, w) {
				t.Fatal("eviction markers were removed before its outcome was recorded")
			}
			if _, err := f.r.externalPoolStopped(t.Context(), &pool, w); err != nil {
				t.Fatal(err)
			}
			pool = runtimePoolTestGetPool(t, f.r, f.pool)
			if pool.Annotations[externalRuntimeEvictionAnnotation] != "" || pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != "" {
				t.Fatal("stopped pool kept its eviction or retirement record")
			}
			condition := meta.FindStatusCondition(pool.Status.Conditions, corev1alpha1.RuntimePoolConditionWorkerEviction)
			if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != test.want {
				t.Fatalf("settled eviction condition = %#v, want %s", condition, test.want)
			}
		})
	}
}

func TestExternalSuspendAuthorizationIsBoundedByTheEvictionDeadline(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	startRetirementDrain(t, f)
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	runtimePoolReconcile(t, f.r, f.pool)
	w := f.currentWorkspace(t)
	if retirement := w.Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.NotAfter != nil {
		t.Fatalf("Suspend without an eviction = %#v, want no deadline", retirement)
	}
	bound := func(deadline time.Time) {
		t.Helper()
		pool := runtimePoolTestGetPool(t, f.r, f.pool)
		if _, err := f.r.recordExternalRuntimeEviction(t.Context(), &pool, f.currentWorkspace(t), externalEvictionSourceSupervisor, runtimePoolTestNow, deadline, false); err != nil {
			t.Fatal(err)
		}
		runtimePoolReconcile(t, f.r, f.pool)
		written := f.currentWorkspace(t)
		retirement := written.Spec.Retirement
		want := metav1.NewTime(deadline.Truncate(time.Second))
		if retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.NotAfter == nil || !retirement.NotAfter.Equal(&want) {
			t.Fatalf("Suspend notAfter = %#v, want %v", retirement, want)
		}
		runtimePoolReconcile(t, f.r, f.pool)
		if current := f.currentWorkspace(t); current.ResourceVersion != written.ResourceVersion {
			t.Fatalf("stored notAfter was rewritten: resourceVersion %s -> %s", written.ResourceVersion, current.ResourceVersion)
		}
	}
	bound(runtimePoolTestNow.Add(10*time.Minute + 500*time.Millisecond))
	bound(runtimePoolTestNow.Add(5 * time.Minute))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if _, err := f.r.recordExternalRuntimeEviction(t.Context(), &pool, f.currentWorkspace(t), externalEvictionSourceSupervisor, runtimePoolTestNow, runtimePoolTestNow.Add(time.Hour), false); err != nil {
		t.Fatal(err)
	}
	before := f.currentWorkspace(t)
	for range 2 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	after := f.currentWorkspace(t)
	if want := metav1.NewTime(runtimePoolTestNow.Add(5 * time.Minute)); after.Spec.Retirement.NotAfter == nil || !after.Spec.Retirement.NotAfter.Equal(&want) || after.ResourceVersion != before.ResourceVersion {
		t.Fatalf("a settled bound was rewritten or extended: %v (resourceVersion %s -> %s)", after.Spec.Retirement.NotAfter, before.ResourceVersion, after.ResourceVersion)
	}
	pool = runtimePoolTestGetPool(t, f.r, f.pool)
	delete(pool.Annotations, externalRuntimeEvictionAnnotation)
	if err := f.r.Update(t.Context(), &pool); err != nil {
		t.Fatal(err)
	}
	runtimePoolReconcile(t, f.r, f.pool)
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement == nil || retirement.NotAfter == nil || !retirement.NotAfter.Equal(after.Spec.Retirement.NotAfter) {
		t.Fatalf("the eviction bound was removed with its record: %#v", retirement)
	}
}

func TestExternalWorkerEvictionAfterSuspendAuthorizationBoundsIt(t *testing.T) {
	t.Parallel()
	f, _, pod, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	startRetirementDrain(t, f)
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	runtimePoolReconcile(t, f.r, f.pool)
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.NotAfter != nil {
		t.Fatalf("Suspend without an eviction = %#v, want no deadline", retirement)
	}
	drains := f.supervisor.drainCalls
	terminateNativeWorker(t, f, worker)
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || !record.matches(f.currentWorkspace(t)) || record.Source != externalEvictionSourceWorker {
		t.Fatalf("worker termination after authorization was not recorded: %#v", record)
	}
	want := metav1.NewTime(record.Deadline.Truncate(time.Second))
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.NotAfter == nil || !retirement.NotAfter.Equal(&want) {
		t.Fatalf("Suspend notAfter after worker termination = %#v, want %v", retirement, want)
	}
	if f.supervisor.drainCalls != drains {
		t.Fatal("bounding the authorization repeated the drain")
	}
}

func startRetirementDrain(t *testing.T, f *externalRuntimePoolFixture) {
	t.Helper()
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	pool.Annotations[externalRuntimeRetirementRequestedAnnotation] = booleanTrueValue
	if err := f.r.Update(t.Context(), &pool); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if f.supervisor.drainCalls == 0 || f.currentWorkspace(t).Spec.Retirement != nil {
		t.Fatal("retirement did not reach the authenticated drain")
	}
}

func TestExternalEvictionDuringRetirementDrainIsRecordedAndGated(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	startRetirementDrain(t, f)
	if record := evictionRecord(t, f); record != nil {
		t.Fatalf("eviction recorded before any signal: %#v", record)
	}
	late := quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkerEviction)
	late.Status.Drain.RequestedAt = runtimePoolTestNow.Add(-harnessv2.WorkerEvictionSuspendWindow - time.Minute)
	f.supervisor.probe = late
	runtimePoolReconcile(t, f.r, f.pool)
	record := evictionRecord(t, f)
	if record == nil || record.Source != externalEvictionSourceSupervisor || !record.Deadline.Equal(late.Status.Drain.RequestedAt.Add(harnessv2.WorkerEvictionSuspendWindow)) {
		t.Fatalf("eviction during retirement drain = %#v", record)
	}
	for range 2 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized after an eviction window observed during the drain: %#v", retirement)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("deadline condition = %#v", condition)
	}
}

func TestExternalEvictionDeadlineIsRecheckedAfterTheDrainProbe(t *testing.T) {
	t.Parallel()
	f, w, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	deadline := runtimePoolTestNow.Add(time.Minute)
	if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, deadline); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	f.supervisor.afterProbe = func() { f.r.Now = func() time.Time { return deadline } }
	runtimePoolReconcile(t, f.r, f.pool)
	if retirement := f.currentWorkspace(t).Spec.Retirement; retirement != nil {
		t.Fatalf("Suspend authorized after the deadline passed during the probe: %#v", retirement)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("deadline condition = %#v", condition)
	}
}

func TestExternalEvictionDuringSuspendRetirementReportsDrainingAndSettles(t *testing.T) {
	t.Parallel()
	f, _, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	f.r.setRuntimePoolCondition(&pool, &pool.Status, corev1alpha1.RuntimePoolConditionWorkerEviction, metav1.ConditionFalse,
		corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded, "an earlier instance was lost")
	if err := f.r.Status().Update(t.Context(), &pool); err != nil {
		t.Fatal(err)
	}
	startRetirementDrain(t, f)
	probe := quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkerEviction)
	probe.Status.Drain.RequestedAt = runtimePoolTestNow
	f.supervisor.probe = probe
	runtimePoolReconcile(t, f.r, f.pool)
	if record := evictionRecord(t, f); record == nil || record.Source != externalEvictionSourceSupervisor {
		t.Fatalf("eviction during retirement drain = %#v", record)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDraining {
		t.Fatalf("eviction observed during a Suspend retirement condition = %#v, want EvictionDraining", condition)
	}
	for range 2 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionTrue || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDraining {
		t.Fatalf("later drain status writes replaced the eviction condition: %#v", condition)
	}
	w := f.currentWorkspace(t)
	if retirement := w.Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend {
		t.Fatalf("quiescent retirement drain did not earn Suspend: %#v", retirement)
	}
	w.Status.Allocation.State = workspacev1alpha1.AllocationStopped
	w.Status.Allocation.Startup = nil
	w.Status.Allocation.RetainedData = &workspacev1alpha1.RetainedDataReference{ID: "retained", SourceInstance: w.Status.Allocation.Identity, ProofSHA256: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
	pool = runtimePoolTestGetPool(t, f.r, f.pool)
	if _, err := f.r.externalPoolStopped(t.Context(), &pool, w); err != nil {
		t.Fatal(err)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionSuspended {
		t.Fatalf("settled eviction condition = %#v, want EvictionSuspended", condition)
	}
}

type runtimePoolStatusConflictClient struct {
	client.Client
	armed *bool
}

func (c runtimePoolStatusConflictClient) Status() client.SubResourceWriter {
	return runtimePoolStatusConflictWriter{SubResourceWriter: c.Client.Status(), armed: c.armed}
}

type runtimePoolStatusConflictWriter struct {
	client.SubResourceWriter
	armed *bool
}

func (w runtimePoolStatusConflictWriter) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if pool, ok := obj.(*corev1alpha1.RuntimePool); ok && *w.armed {
		*w.armed = false
		return apierrors.NewConflict(schema.GroupResource{Group: corev1alpha1.GroupVersion.Group, Resource: "runtimepools"}, pool.Name, errors.New("injected status conflict"))
	}
	return w.SubResourceWriter.Patch(ctx, obj, patch, opts...)
}

func TestExternalEvictionOutcomeIsRecordedBeforeColdBoot(t *testing.T) {
	t.Parallel()
	for _, interruption := range []string{"status conflict", "restart after marker removal"} {
		t.Run(interruption, func(t *testing.T) {
			f, w, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
			sequence := w.Spec.Workload.Sequence
			pool := runtimePoolTestGetPool(t, f.r, f.pool)
			if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, runtimePoolTestNow.Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				runtimePoolReconcile(t, f.r, f.pool)
			}
			f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
			runtimePoolReconcile(t, f.r, f.pool)
			w = f.currentWorkspace(t)
			if retirement := w.Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend {
				t.Fatalf("quiescent evicted runtime did not earn Suspend: %#v", retirement)
			}
			w.Status.Allocation.State = workspacev1alpha1.AllocationStopped
			w.Status.Allocation.Startup = nil
			w.Status.Allocation.RetainedData = &workspacev1alpha1.RetainedDataReference{ID: "retained", SourceInstance: w.Status.Allocation.Identity, ProofSHA256: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}
			w.Status.ObservedGeneration = w.Generation
			if err := f.r.Status().Update(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			if condition := evictionCondition(t, f); condition == nil || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDraining {
				t.Fatalf("eviction was not draining before the stop: %#v", condition)
			}
			switch interruption {
			case "status conflict":
				armed := true
				f.r.Client = runtimePoolStatusConflictClient{Client: f.r.Client, armed: &armed}
			case "restart after marker removal":
				stopped := runtimePoolTestGetPool(t, f.r, f.pool)
				delete(stopped.Annotations, externalRuntimeRetirementRequestedAnnotation)
				delete(stopped.Annotations, externalRuntimeEvictionAnnotation)
				if err := f.r.Update(t.Context(), &stopped); err != nil {
					t.Fatal(err)
				}
			}
			for range 12 {
				runtimePoolReconcile(t, f.r, f.pool)
				condition := evictionCondition(t, f)
				if f.currentWorkspace(t).Spec.Workload.Sequence != sequence &&
					(condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionSuspended) {
					t.Fatalf("stopped allocation cold-booted before its eviction outcome was recorded: %#v", condition)
				}
			}
			if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionSuspended {
				t.Fatalf("eviction outcome = %#v, want EvictionSuspended", condition)
			}
			if pool := runtimePoolTestGetPool(t, f.r, f.pool); pool.Annotations[externalRuntimeEvictionAnnotation] != "" || pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != "" {
				t.Fatal("recorded eviction kept its retirement markers")
			}
			if f.currentWorkspace(t).Spec.Workload.Sequence == sequence {
				t.Fatal("recorded eviction never resumed the workspace on a replacement instance")
			}
		})
	}
}

func TestExternalSuspendDeadlineBreachIsTerminal(t *testing.T) {
	t.Parallel()
	f, w, pod, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	sequence := w.Spec.Workload.Sequence
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if _, err := f.r.beginExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, runtimePoolTestNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	f.supervisor.probe = quiescentEvictionProbe(f, &pod, harnessv2.DrainReasonWorkspaceSuspend)
	runtimePoolReconcile(t, f.r, f.pool)
	w = f.currentWorkspace(t)
	if retirement := w.Spec.Retirement; retirement == nil || retirement.Action != workspacev1alpha1.WorkloadRetirementSuspend || retirement.NotAfter == nil {
		t.Fatalf("evicted runtime did not earn a deadline-bound Suspend: %#v", retirement)
	}
	w.Status.Allocation.State = workspacev1alpha1.AllocationStopped
	w.Status.Allocation.Startup = nil
	w.Status.State = workspacev1alpha1.ExecutionWorkspaceStatePending
	w.Status.ObservedGeneration = w.Generation
	meta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{Type: string(workspacev1alpha1.ConditionWorkspaceDataPlaneReady), Status: metav1.ConditionFalse,
		Reason: string(workspacev1alpha1.ReasonSuspendDeadlineExceeded), Message: workspaceprovider.SuspendDeadlineExceededMessage, ObservedGeneration: w.Generation})
	if err := f.r.Status().Update(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		runtimePoolReconcile(t, f.r, f.pool)
	}
	if condition := evictionCondition(t, f); condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
		t.Fatalf("eviction outcome = %#v, want EvictionDeadlineExceeded", condition)
	}
	current := f.currentWorkspace(t)
	if current.Spec.Workload.Sequence != sequence || current.Spec.Retirement == nil {
		t.Fatalf("a breached instance was replaced: sequence %d -> %d", sequence, current.Spec.Workload.Sequence)
	}
	if pool := runtimePoolTestGetPool(t, f.r, f.pool); pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleStopped || pool.Status.AdmissionState == corev1alpha1.RuntimePoolAdmissionAccepting {
		t.Fatalf("breached pool lifecycle = %s admission = %s, want Stopped and closed", pool.Status.Lifecycle, pool.Status.AdmissionState)
	}
}

func TestExternalEvictionOutcomeIsRecordedWhenItsDrainingReportWasLost(t *testing.T) {
	t.Parallel()
	const previousMessage = "an earlier instance's outcome"
	for _, previous := range []struct {
		name   string
		status metav1.ConditionStatus
		reason string
	}{
		{name: "no earlier outcome"},
		{name: "earlier instance suspended", status: metav1.ConditionFalse, reason: corev1alpha1.RuntimePoolReasonEvictionSuspended},
		{name: "earlier instance lost", status: metav1.ConditionFalse, reason: corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded},
		{name: "earlier instance past its deadline", status: metav1.ConditionTrue, reason: corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded},
	} {
		t.Run(previous.name, func(t *testing.T) {
			f, w, _, worker := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
			sequence := w.Spec.Workload.Sequence
			if previous.reason != "" {
				pool := runtimePoolTestGetPool(t, f.r, f.pool)
				meta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
					Type: corev1alpha1.RuntimePoolConditionWorkerEviction, Status: previous.status,
					Reason: previous.reason, Message: previousMessage,
					LastTransitionTime: metav1.NewTime(runtimePoolTestNow.Add(-time.Hour)),
				})
				if err := f.r.Status().Update(t.Context(), &pool); err != nil {
					t.Fatal(err)
				}
			}
			terminateNativeWorker(t, f, worker)
			base := f.r.Client
			armed := true
			f.r.Client = runtimePoolStatusConflictClient{Client: base, armed: &armed}
			runtimePoolTestSyncBootEpoch(t, f.r)
			_, _ = f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pool)})
			f.r.Client = base
			if armed {
				t.Fatal("the draining report was never written")
			}
			if record := evictionRecord(t, f); record == nil || !record.matches(f.currentWorkspace(t)) || !record.Suspendable {
				t.Fatalf("eviction record = %#v, want the exact instance's suspendable eviction", record)
			}
			if condition := evictionCondition(t, f); condition != nil && condition.Reason == corev1alpha1.RuntimePoolReasonEvictionDraining {
				t.Fatal("the injected conflict did not drop the draining report")
			}

			f.supervisor.probeErr = errors.New("lost native process cannot answer")
			failExternalNativeInstance(t, f, nil)
			for range 4 {
				_, _ = f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pool)})
			}
			w = f.currentWorkspace(t)
			if w.Spec.Retirement == nil || w.Spec.Retirement.Action != workspacev1alpha1.WorkloadRetirementStop {
				t.Fatalf("failed instance was not retired by exact Stop: %#v", w.Spec.Retirement)
			}
			w.Status.Allocation.State = workspacev1alpha1.AllocationStopped
			w.Status.ObservedGeneration = w.Generation
			if err := f.r.Status().Update(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			for range 12 {
				_, _ = f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.pool)})
				pool := runtimePoolTestGetPool(t, f.r, f.pool)
				condition := meta.FindStatusCondition(pool.Status.Conditions, corev1alpha1.RuntimePoolConditionWorkerEviction)
				if pool.Annotations[externalRuntimeEvictionAnnotation] == "" &&
					(condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded) {
					t.Fatalf("eviction record was cleared without this instance's outcome: %#v", condition)
				}
			}
			pool := runtimePoolTestGetPool(t, f.r, f.pool)
			condition := meta.FindStatusCondition(pool.Status.Conditions, corev1alpha1.RuntimePoolConditionWorkerEviction)
			if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != corev1alpha1.RuntimePoolReasonEvictionDeadlineExceeded {
				t.Fatalf("eviction outcome = %#v, want EvictionDeadlineExceeded for the failed instance", condition)
			}
			if !condition.LastTransitionTime.After(runtimePoolTestNow.Add(-time.Hour)) || condition.Message == previousMessage {
				t.Fatalf("outcome kept the earlier instance's condition: %#v", condition)
			}
			if pool.Annotations[externalRuntimeEvictionAnnotation] != "" || pool.Annotations[externalRuntimeRetirementRequestedAnnotation] != "" {
				t.Fatal("recorded eviction kept its markers")
			}
			if got := f.currentWorkspace(t).Spec.Workload; got != nil && got.Sequence != sequence {
				t.Fatal("a Failed instance was replaced")
			}
		})
	}
}

func TestExternalEvictionRecordOfAnotherInstanceIsNotPending(t *testing.T) {
	t.Parallel()
	f, w, _, _ := nativeRecycleReviewFixtureWith(t, suspendableNativeWorkspace(t))
	pool := runtimePoolTestGetPool(t, f.r, f.pool)
	if _, err := f.r.recordExternalRuntimeEviction(t.Context(), &pool, w, externalEvictionSourceWorker, runtimePoolTestNow, runtimePoolTestNow.Add(time.Minute), true); err != nil {
		t.Fatal(err)
	}
	pool = runtimePoolTestGetPool(t, f.r, f.pool)
	if !externalEvictionSettlementPending(&pool, w) {
		t.Fatal("the exact instance's unreported eviction was not pending")
	}
	later := w.DeepCopy()
	later.Spec.Workload.Sequence++
	later.Status.Allocation.Sequence++
	if externalEvictionSettlementPending(&pool, later) {
		t.Fatal("an earlier instance's eviction record held a later instance")
	}
	status := pool.Status.DeepCopy()
	f.r.externalEvictionSettledCondition(&pool, status, later)
	if meta.FindStatusCondition(status.Conditions, corev1alpha1.RuntimePoolConditionWorkerEviction) != nil {
		t.Fatal("an earlier instance's eviction record reported an outcome for a later instance")
	}
}
