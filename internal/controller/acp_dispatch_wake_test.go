/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestACPDispatcherWakeCoalesces(t *testing.T) {
	t.Parallel()
	d := &ACPDispatcher{}
	d.Wake()
	d.Wake()
	select {
	case <-d.wakeChannel():
	default:
		t.Fatal("Wake did not signal the dispatcher")
	}
	select {
	case <-d.wakeChannel():
		t.Fatal("pending wakeups did not coalesce")
	default:
	}
}

func TestACPDispatcherWakesWhenAWantedSlotFrees(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		wanted      bool
		freeAlready bool
		held        time.Duration
		want        bool
	}{
		{name: "Tasks were left waiting for a slot", wanted: true, held: time.Minute, want: true},
		{name: "no Task needed the slot", held: time.Minute},
		{name: "slot freed while the scan gave up", wanted: true, freeAlready: true, want: true},
		{name: "execution that failed at once keeps the periodic retry", wanted: true, held: time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &ACPDispatcher{Interval: time.Second, sem: make(chan struct{}, 1)}
			if !tc.freeAlready {
				d.sem <- struct{}{}
			}
			if tc.wanted {
				d.wakeWhenSlotFrees()
			}
			if !tc.freeAlready {
				if len(d.wakeChannel()) != 0 {
					t.Fatal("the dispatcher woke before the slot was free")
				}
				d.releaseDispatchSlot(tc.held)
			}
			if woke := len(d.wakeChannel()) != 0; woke != tc.want {
				t.Fatalf("woke = %v, want %v", woke, tc.want)
			}
		})
	}
}

func TestACPDispatcherScanAsksForASlotOnlyWhenTasksWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	saturated := newPickupLoadFixture(t, ctx, 2, 1, 0)
	saturated.scan(t, ctx)
	if !saturated.dispatcher.slotsWanted.Load() {
		t.Fatal("a scan that ran out of worker slots must ask to be woken")
	}
	idle := newPickupLoadFixture(t, ctx, 2, 1, 4)
	idle.dispatcher.slotsWanted.Store(true)
	idle.scan(t, ctx)
	if idle.dispatcher.slotsWanted.Load() {
		t.Fatal("a scan with free worker slots must not ask to be woken")
	}
}

func TestWaitForNextDispatchScan(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	wake := make(chan struct{}, 1)

	wake <- struct{}{}
	start := time.Now()
	if !waitForNextDispatchScan(ctx, nil, wake, start.Add(-time.Second), nil) {
		t.Fatal("wakeup did not start a scan")
	}
	if elapsed := time.Since(start); elapsed >= acpDispatchWakeMinInterval {
		t.Fatalf("stale-scan wakeup waited %s", elapsed)
	}

	wake <- struct{}{}
	start = time.Now()
	if !waitForNextDispatchScan(ctx, nil, wake, start, nil) {
		t.Fatal("wakeup did not start a scan")
	}
	if elapsed := time.Since(start); elapsed < acpDispatchWakeMinInterval-10*time.Millisecond {
		t.Fatalf("back-to-back wakeup scanned after %s, want at least %s", elapsed, acpDispatchWakeMinInterval)
	}

	tick := make(chan time.Time, 1)
	tick <- time.Now()
	if !waitForNextDispatchScan(ctx, tick, wake, time.Now(), nil) {
		t.Fatal("tick did not start a scan")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if waitForNextDispatchScan(cancelled, nil, wake, time.Now(), nil) {
		t.Fatal("a cancelled dispatcher kept scanning")
	}
}

func TestWaitForNextDispatchScanAdmissionWakeSkipsInterval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	d := &ACPDispatcher{}

	d.wakeForAdmission()
	start := time.Now()
	if !waitForNextDispatchScan(ctx, nil, d.wakeChannel(), start, d.takeAdmissionWake) {
		t.Fatal("admission wakeup did not start a scan")
	}
	if elapsed := time.Since(start); elapsed >= acpDispatchWakeMinInterval/2 {
		t.Fatalf("admission wakeup waited %s, want an immediate scan", elapsed)
	}
	if d.takeAdmissionWake() {
		t.Fatal("admission wakeup was not consumed by the scan it started")
	}

	d.Wake()
	start = time.Now()
	go func() {
		time.Sleep(acpDispatchWakeMinInterval / 4)
		d.wakeForAdmission()
	}()
	if !waitForNextDispatchScan(ctx, nil, d.wakeChannel(), start, d.takeAdmissionWake) {
		t.Fatal("wakeup did not start a scan")
	}
	if elapsed := time.Since(start); elapsed >= acpDispatchWakeMinInterval-10*time.Millisecond {
		t.Fatalf("admission wakeup during the interval waited %s, want less than %s", elapsed, acpDispatchWakeMinInterval)
	}

	d.wakeForAdmission()
	if !waitForNextDispatchScan(ctx, nil, d.wakeChannel(), time.Now().Add(-time.Second), d.takeAdmissionWake) {
		t.Fatal("admission wakeup did not start a scan")
	}
	if d.takeAdmissionWake() {
		t.Fatal("an admission wakeup outlived the scan it started")
	}
	d.wakeForAdmission()
	<-d.wakeChannel()
	tick := make(chan time.Time, 1)
	tick <- time.Now()
	if !waitForNextDispatchScan(ctx, tick, make(chan struct{}), time.Now(), d.takeAdmissionWake) {
		t.Fatal("tick did not start a scan")
	}
	if d.takeAdmissionWake() {
		t.Fatal("an admission wakeup outlived the ticked scan")
	}

	d.Wake()
	start = time.Now()
	go func() {
		time.Sleep(acpDispatchWakeMinInterval / 4)
		d.Wake()
	}()
	if !waitForNextDispatchScan(ctx, nil, d.wakeChannel(), start, d.takeAdmissionWake) {
		t.Fatal("wakeup did not start a scan")
	}
	if elapsed := time.Since(start); elapsed < acpDispatchWakeMinInterval-10*time.Millisecond {
		t.Fatalf("ordinary wakeups scanned after %s, want at least %s", elapsed, acpDispatchWakeMinInterval)
	}
}

func TestACPRuntimePoolAdmissionOpened(t *testing.T) {
	t.Parallel()
	serving := &corev1alpha1.RuntimePool{Status: corev1alpha1.RuntimePoolStatus{
		Lifecycle: corev1alpha1.RuntimePoolLifecycleServing, AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
		ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "instance-1", ControllerEpoch: 1},
		Capacity:       corev1alpha1.RuntimePoolCapacityStatus{RunningPrompts: 1, MaxRunningPrompts: 4, MaxResidentSessions: 1},
	}}
	starting := serving.DeepCopy()
	starting.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	closed := serving.DeepCopy()
	closed.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	replaced := serving.DeepCopy()
	replaced.Status.ActiveInstance.RuntimeInstanceID = "instance-2"
	released := serving.DeepCopy()
	released.Status.Capacity.RunningPrompts = 0
	full := serving.DeepCopy()
	full.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	full.Status.Capacity = corev1alpha1.RuntimePoolCapacityStatus{
		ResidentSessions: 1, MaxResidentSessions: 1, RunningPrompts: 1, MaxRunningPrompts: 4,
	}
	available := serving.DeepCopy()
	available.Status.Capacity = corev1alpha1.RuntimePoolCapacityStatus{
		ResidentSessions: 0, MaxResidentSessions: 1, RunningPrompts: 0, MaxRunningPrompts: 4,
	}
	fullReplaced := available.DeepCopy()
	fullReplaced.Status.ActiveInstance.RuntimeInstanceID = "instance-2"
	for _, tc := range []struct {
		name     string
		old, new *corev1alpha1.RuntimePool
		want     bool
		dispatch bool
	}{
		{name: "started serving", old: starting, new: serving, want: true},
		{name: "started accepting", old: closed, new: serving, want: true},
		{name: "new active instance", old: serving, new: replaced, want: true},
		{name: "freed capacity only", old: serving, new: released},
		{name: "full pool freed a slot", old: full, new: available, dispatch: true},
		{name: "full pool serves a new instance", old: full, new: fullReplaced, want: true},
		{name: "stopped serving", old: serving, new: starting},
	} {
		if got := acpRuntimePoolAdmissionOpened(tc.old, tc.new); got != tc.want {
			t.Errorf("%s: acpRuntimePoolAdmissionOpened = %v, want %v", tc.name, got, tc.want)
		}
		if (tc.want || tc.dispatch) && !acpRuntimePoolOpenedForDispatch(tc.old, tc.new) {
			t.Errorf("%s: the update must still open the pool for dispatch", tc.name)
		}
	}
}

func TestACPTaskEnteredDispatchQueue(t *testing.T) {
	t.Parallel()
	queued := &corev1alpha1.Task{Status: corev1alpha1.TaskStatus{Execution: &corev1alpha1.TaskExecutionStatus{
		State: corev1alpha1.TaskExecutionStateQueued, Attempt: 1, RuntimePoolName: "pool", RuntimePoolUID: "pool-uid",
	}}}
	pending := &corev1alpha1.Task{}
	rebound := queued.DeepCopy()
	rebound.Status.Execution.RuntimePoolUID = "replacement-uid"
	reserved := queued.DeepCopy()
	reserved.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	relabelled := queued.DeepCopy()
	relabelled.Labels = map[string]string{"unrelated": "change"}

	for _, tc := range []struct {
		name     string
		old, new *corev1alpha1.Task
		want     bool
	}{
		{name: "newly queued", old: pending, new: queued, want: true},
		{name: "rebound to a replacement pool", old: queued, new: rebound, want: true},
		{name: "requeued after reservation", old: reserved, new: queued, want: true},
		{name: "unrelated update of a queued Task", old: queued, new: relabelled},
		{name: "reserved", old: queued, new: reserved},
		{name: "not executing", old: pending, new: pending},
	} {
		if got := acpTaskEnteredDispatchQueue(tc.old, tc.new); got != tc.want {
			t.Errorf("%s: acpTaskEnteredDispatchQueue = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestACPRuntimePoolOpenedForDispatch(t *testing.T) {
	t.Parallel()
	serving := &corev1alpha1.RuntimePool{
		ObjectMeta: metav1.ObjectMeta{Generation: 2},
		Status: corev1alpha1.RuntimePoolStatus{
			ObservedGeneration: 2, Lifecycle: corev1alpha1.RuntimePoolLifecycleServing,
			AdmissionState: corev1alpha1.RuntimePoolAdmissionAccepting,
			ActiveInstance: &corev1alpha1.RuntimePoolActiveInstanceStatus{RuntimeInstanceID: "instance-1", ControllerEpoch: 1},
			Capacity:       corev1alpha1.RuntimePoolCapacityStatus{RunningPrompts: 1, ReservedPrompts: 1},
		},
	}
	starting := serving.DeepCopy()
	starting.Status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStarting
	starting.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	closed := serving.DeepCopy()
	closed.Status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	closedReleased := closed.DeepCopy()
	closedReleased.Status.Capacity.RunningPrompts = 0
	released := serving.DeepCopy()
	released.Status.Capacity.RunningPrompts = 0
	busier := serving.DeepCopy()
	busier.Status.Capacity.ReservedPrompts = 2
	rebound := serving.DeepCopy()
	rebound.Status.ActiveInstance.ControllerEpoch = 2
	probed := serving.DeepCopy()
	observed := metav1.Now()
	probed.Status.ActiveInstance.LastObservedTime = &observed
	noInstance := serving.DeepCopy()
	noInstance.Status.ActiveInstance = nil
	deleting := serving.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now

	for _, tc := range []struct {
		name     string
		old, new *corev1alpha1.RuntimePool
		want     bool
	}{
		{name: "started serving and accepting", old: starting, new: serving, want: true},
		{name: "started serving closed to new sessions", old: starting, new: closed, want: true},
		{name: "started accepting sessions", old: closed, new: serving, want: true},
		{name: "released capacity", old: serving, new: released, want: true},
		{name: "closed pool released prompt capacity", old: closed, new: closedReleased, want: true},
		{name: "active instance rebound to the current epoch", old: serving, new: rebound, want: true},
		{name: "health probe timestamp", old: serving, new: probed},
		{name: "took more capacity", old: serving, new: busier},
		{name: "stopped serving", old: serving, new: starting},
		{name: "stopped accepting", old: serving, new: closed},
		{name: "no active instance", old: starting, new: noInstance},
		{name: "deleting", old: starting, new: deleting},
		{name: "unchanged", old: serving, new: serving.DeepCopy()},
	} {
		if got := acpRuntimePoolOpenedForDispatch(tc.old, tc.new); got != tc.want {
			t.Errorf("%s: acpRuntimePoolOpenedForDispatch = %v, want %v", tc.name, got, tc.want)
		}
	}
}
