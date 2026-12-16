package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
)

func rateLimitedTerminal(retryAfterSeconds int64) harnessv2.Event {
	return harnessv2.Event{
		Type: harnessv2.EventFailed,
		Failed: &harnessv2.FailedEvent{
			StopReason: harnessv2.ACPStopReasonRefusal, Code: acpProviderRateLimitCode,
			Message: "provider rate limited the final inference request", RetryAfterSeconds: retryAfterSeconds,
		},
	}
}

func TestACPPromptFailureClassification(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		terminal   harnessv2.Event
		wantReason corev1alpha1.TaskExecutionReason
		wantText   string
		wantWait   time.Duration
	}{
		{"hinted", rateLimitedTerminal(60), "ProviderRateLimited", "rate limited by provider (retry after 60s)", time.Minute},
		{"unhinted", rateLimitedTerminal(0), "ProviderRateLimited", "rate limited by provider", 0},
		{"out of range hint is bounded", rateLimitedTerminal(1 << 40), "ProviderRateLimited", "rate limited by provider (retry after 3600s)", time.Hour},
		{
			"other provider failure", harnessv2.Event{Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{Code: "provider_upstream_error", RetryAfterSeconds: 90}},
			"PromptFailed", "prompt failed", 0,
		},
		{"no payload", harnessv2.Event{Type: harnessv2.EventFailed}, "PromptFailed", "prompt failed", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			reason, message, wait := acpPromptFailureClassification(test.terminal)
			if reason != test.wantReason || message != test.wantText || wait != test.wantWait {
				t.Fatalf("classification = %q, %q, %s", reason, message, wait)
			}
		})
	}
}

func TestACPProviderBackoffThresholdExpiryAndBounds(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	var backoff acpProviderBackoff
	if _, started := backoff.start("codex/gpt", 29*time.Second, now); started {
		t.Fatal("a retry-after below 30s started a backoff")
	}
	if backoff.blocked("codex/gpt", now) {
		t.Fatal("a short retry-after blocked the provider")
	}
	if _, started := backoff.start("", time.Minute, now); started {
		t.Fatal("an unknown provider started a backoff")
	}
	until, started := backoff.start("codex/gpt", 30*time.Second, now)
	if !started || !until.Equal(now.Add(30*time.Second)) {
		t.Fatalf("30s backoff = %s, %t", until, started)
	}
	if !backoff.blocked("codex/gpt", now.Add(29*time.Second)) {
		t.Fatal("provider was released before the retry-after expired")
	}
	if backoff.blocked("codex/gpt", now.Add(30*time.Second)) {
		t.Fatal("provider stayed blocked after the retry-after expired")
	}
	if backoff.blocked("claude/other", now) {
		t.Fatal("an unrelated provider was blocked")
	}
	until, _ = backoff.start("codex/gpt", 1000*time.Hour, now)
	if !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("backoff = %s, want capped to one hour", until)
	}
	if _, started := backoff.start("codex/gpt", time.Minute, now); started {
		t.Fatal("a shorter hint shortened an existing backoff")
	}
	if active := backoff.active(now.Add(2 * time.Hour)); len(active) != 0 {
		t.Fatalf("expired backoffs were kept: %v", active)
	}
	for i := range acpProviderBackoffMaxEntries + 10 {
		backoff.start(string(rune('a'+i%26))+time.Duration(i).String(), time.Minute, now)
	}
	if got := len(backoff.active(now)); got > acpProviderBackoffMaxEntries {
		t.Fatalf("backoff entries = %d, want at most %d", got, acpProviderBackoffMaxEntries)
	}
}

func TestACPDispatcherRateLimitedPromptReportsProviderReason(t *testing.T) {
	t.Parallel()
	for _, recoverTerminal := range []bool{false, true} {
		mode := "live"
		if recoverTerminal {
			mode = "recovery"
		}
		t.Run(mode, func(t *testing.T) {
			fixture := newACPRecoveryFixture(t, store.PromptExecutionRunning)
			defer fixture.close(t)
			task := configureRecoveryJournalIdentity(t, fixture)
			terminal, _ := appendFailedStatusJournal(t, fixture, task, "", *rateLimitedTerminal(60).Failed)
			if recoverTerminal {
				if err := fixture.dispatcher.recoverStaleAttempts(fixture.ctx); err != nil {
					t.Fatal(err)
				}
			} else if err := fixture.dispatcher.finishNonSuccess(
				fixture.ctx, task.DeepCopy(), fixture.attemptID, fixture.fence, nil, terminal,
			); err != nil {
				t.Fatal(err)
			}
			assertFailureStatusProjection(
				t, fixture, task, corev1alpha1.TaskExecutionReasonProviderRateLimited, "rate limited by provider (retry after 60s)",
			)
		})
	}
}

func providerBackoffPool(name, kind, model string) *corev1alpha1.RuntimePool {
	pool := &corev1alpha1.RuntimePool{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
	pool.Spec.Runtime.Profile.ProviderKind = kind
	pool.Spec.Runtime.Profile.Model = model
	return pool
}

func TestACPProviderBackoffKeyScopesByProviderKindAndModel(t *testing.T) {
	t.Parallel()
	if got := acpProviderBackoffKey(providerBackoffPool("a", "codex", "gpt-5")); got != "codex/gpt-5" {
		t.Fatalf("key = %q", got)
	}
	if acpProviderBackoffKey(providerBackoffPool("a", "codex", "gpt-5")) == acpProviderBackoffKey(providerBackoffPool("b", "codex", "gpt-5-mini")) {
		t.Fatal("different models share a backoff key")
	}
	if acpProviderBackoffKey(nil) != "" || acpProviderBackoffKey(providerBackoffPool("a", "", "")) != "" {
		t.Fatal("an unidentified provider got a backoff key")
	}
}

func TestACPDispatcherStartProviderBackoffFromTerminal(t *testing.T) {
	t.Parallel()
	dispatcher := &ACPDispatcher{}
	pool := providerBackoffPool("pool", "codex", "gpt-5")
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "task"}}
	for _, terminal := range []harnessv2.Event{
		rateLimitedTerminal(10),
		rateLimitedTerminal(0),
		{Type: harnessv2.EventFailed, Failed: &harnessv2.FailedEvent{Code: "provider_upstream_error", RetryAfterSeconds: 120}},
		{Type: harnessv2.EventCompleted},
	} {
		dispatcher.startProviderBackoff(t.Context(), task, pool, terminal)
		if len(dispatcher.providerBackoff.active(time.Now())) != 0 {
			t.Fatalf("terminal %v started a backoff", terminal.Type)
		}
	}
	dispatcher.startProviderBackoff(t.Context(), task, nil, rateLimitedTerminal(60))
	if len(dispatcher.providerBackoff.active(time.Now())) != 0 {
		t.Fatal("a Task without a RuntimePool started a backoff")
	}
	dispatcher.startProviderBackoff(t.Context(), task, pool, rateLimitedTerminal(60))
	if !dispatcher.providerBackoff.blocked("codex/gpt-5", time.Now()) {
		t.Fatal("a long retry-after did not block the provider")
	}
}

func TestACPDispatcherHoldsQueuedTasksDuringProviderBackoff(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	limited := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "limited", UID: "limited-uid"},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
		Status: corev1alpha1.TaskStatus{
			AgentExecutionBinding: testACPExecuteBindingForDispatcher(),
			Execution: &corev1alpha1.TaskExecutionStatus{
				State: corev1alpha1.TaskExecutionStateQueued, RuntimePoolName: "limited-pool", ControllerEpoch: 1,
			},
		},
	}
	reserved := limited.DeepCopy()
	reserved.Name, reserved.UID = "reserved", "reserved-uid"
	reserved.Status.Execution.State = corev1alpha1.TaskExecutionStateReserved
	pools := []*corev1alpha1.RuntimePool{
		providerBackoffPool("limited-pool", "codex", "gpt-5"), providerBackoffPool("other-pool", "codex", "gpt-5-mini"),
	}
	kubeClient := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1alpha1.Task{}, &corev1alpha1.RuntimePool{}).
		WithObjects(limited, reserved, pools[0], pools[1]).Build()
	epochs := NewControllerEpochManager(nil, "provider-backoff-test")
	epochs.current = &store.ControllerEpoch{Name: store.DefaultControllerEpochName, Epoch: 1, HolderID: "provider-backoff-test"}
	close(epochs.ready)
	dispatcher := &ACPDispatcher{
		Client: kubeClient, APIReader: kubeClient, Epochs: epochs, IdlePoolTTL: time.Minute,
		active: make(map[types.UID]struct{}), sem: make(chan struct{}, 1),
	}
	dispatcher.sem <- struct{}{}
	now := time.Now()
	for _, wantWaiting := range []bool{true, false, true} {
		if wantWaiting {
			dispatcher.providerBackoff.start("codex/gpt-5", time.Minute, now)
		} else {
			dispatcher.providerBackoff.blocked("codex/gpt-5", now.Add(2*time.Minute))
		}
		if err := dispatcher.dispatchOnce(t.Context()); err != nil {
			t.Fatal(err)
		}
		for _, task := range []*corev1alpha1.Task{limited, reserved} {
			current := &corev1alpha1.Task{}
			if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(task), current); err != nil {
				t.Fatal(err)
			}
			waiting := current.Status.Execution.Reason == corev1alpha1.TaskExecutionReasonWaitingForProvider
			if waiting != wantWaiting || current.Status.Execution.State != task.Status.Execution.State {
				t.Fatalf("%s execution = %#v, want waiting=%t without changing state", task.Name, current.Status.Execution, wantWaiting)
			}
		}
	}
	poolKey := client.ObjectKeyFromObject(pools[0])
	if !dispatcher.reconcileProviderWaits(t.Context(), []*corev1alpha1.Task{limited})[poolKey] {
		t.Fatal("held pool was not deferred before reservation")
	}
	if err := kubeClient.Delete(t.Context(), pools[0]); err != nil {
		t.Fatal(err)
	}
	dispatcher.providerBackoff.blocked("codex/gpt-5", now.Add(2*time.Minute))
	for _, task := range []*corev1alpha1.Task{limited, reserved} {
		if err := kubeClient.Get(t.Context(), client.ObjectKeyFromObject(task), task); err != nil {
			t.Fatal(err)
		}
	}
	if dispatcher.reconcileProviderWaits(t.Context(), []*corev1alpha1.Task{limited, reserved})[poolKey] {
		t.Fatal("deleted pool was deferred instead of leaving it to normal admission")
	}
	for _, task := range []*corev1alpha1.Task{limited, reserved} {
		if task.Status.Execution.Reason != "" || task.Status.Execution.Message != "" {
			t.Fatalf("%s retained a stale provider wait: %#v", task.Name, task.Status.Execution)
		}
	}
}

func TestACPProviderHoldStartsDuringPoolResolution(t *testing.T) {
	dispatcher, kubeClient, pool, task, _ := newRuntimePoolReservationTestFixture(t)
	pool.Spec.Runtime.Profile = providerBackoffPool("pool", "codex", "gpt-5").Spec.Runtime.Profile
	if err := kubeClient.Update(t.Context(), pool); err != nil {
		t.Fatal(err)
	}
	if len(dispatcher.reconcileProviderWaits(t.Context(), []*corev1alpha1.Task{task})) != 0 {
		t.Fatal("pool lookup was deferred before a hold started")
	}
	dispatcher.Client = interceptor.NewClient(kubeClient.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, kube client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, isPool := obj.(*corev1alpha1.RuntimePool); isPool {
				dispatcher.providerBackoff.start("codex/gpt-5", time.Minute, time.Now())
			}
			return kube.Get(ctx, key, obj, opts...)
		},
	})
	if _, reservation, err := dispatcher.claimRuntimePoolReservation(t.Context(), task, pool.Name, store.ControllerEpochFence{Epoch: 1}, 1); !errors.Is(err, errACPProviderBackoff) || reservation != nil {
		t.Fatalf("reservation = %v, err = %v; want a live provider hold", reservation, err)
	}
}
