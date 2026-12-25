package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

var errStartRecoveryRead = errors.New("start recovery read refused")

type startRecoveryStore struct {
	store.DurableControlStore
	sessions map[string]string
	release  chan struct{}
	mu       sync.Mutex
	reads    int
	inFlight map[string]int
	overlap  bool
}

func (s *startRecoveryStore) GetPromptAttempt(ctx context.Context, id string) (*store.PromptAttempt, error) {
	session := s.sessions[id]
	s.mu.Lock()
	s.reads++
	s.inFlight[session]++
	if session != "" && s.inFlight[session] > 1 {
		s.overlap = true
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.inFlight[session]--
		s.mu.Unlock()
	}()
	select {
	case <-s.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return nil, errStartRecoveryRead
}

func (s *startRecoveryStore) snapshot() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads, s.overlap
}

func newStartRecoveryDispatcher(t *testing.T, total, inSession int) (*ACPDispatcher, *startRecoveryStore) {
	t.Helper()
	recovering := &startRecoveryStore{
		sessions: map[string]string{}, release: make(chan struct{}), inFlight: map[string]int{},
	}
	objects := make([]client.Object, 0, total)
	for i := range total {
		name := fmt.Sprintf("finished-%02d", i)
		task := &corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Namespace: defaultNS, Name: name, UID: types.UID(name)},
			Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent},
			Status: corev1alpha1.TaskStatus{
				Phase: corev1alpha1.TaskPhaseSucceeded, AgentExecutionBinding: testACPExecuteBindingForDispatcher(),
				Execution: &corev1alpha1.TaskExecutionStatus{
					State: corev1alpha1.TaskExecutionStateSucceeded, Attempt: 1, PromptID: "prompt-" + name,
					RuntimePoolName: "pool", ControllerEpoch: 1,
				},
			},
		}
		if i < inSession {
			task.Spec.SessionRef = &corev1alpha1.SessionReference{Name: "shared"}
		}
		id, err := promptAttemptIDFromTask(task)
		if err != nil {
			t.Fatal(err)
		}
		recovering.sessions[id] = taskSessionName(task)
		objects = append(objects, task)
	}
	kube := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(objects...).Build()
	epochs := NewControllerEpochManager(nil, "start-recovery")
	epochs.openCurrent(store.ControllerEpoch{Name: store.DefaultControllerEpochName, Epoch: 2, HolderID: "start-recovery"})
	return &ACPDispatcher{Client: kube, APIReader: kube, Store: recovering, Epochs: epochs}, recovering
}

func waitForStartRecoveryReads(t *testing.T, recovering *startRecoveryStore, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if reads, _ := recovering.snapshot(); reads >= want {
			return
		}
		if time.Now().After(deadline) {
			reads, _ := recovering.snapshot()
			t.Fatalf("recovery reads in flight = %d, want %d", reads, want)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestACPDispatcherStartRecoveryIsBoundedAndHoldsTheFirstScan(t *testing.T) {
	t.Parallel()
	const total = acpStartRecoveryConcurrency + 5
	dispatcher, recovering := newStartRecoveryDispatcher(t, total, 0)
	done := make(chan error, 1)
	go func() { done <- dispatcher.recoverAtStart(t.Context()) }()

	waitForStartRecoveryReads(t, recovering, acpStartRecoveryConcurrency)
	select {
	case err := <-done:
		t.Fatalf("start recovery returned %v with Tasks still recovering, so dispatch could begin", err)
	case <-time.After(50 * time.Millisecond):
	}
	if reads, _ := recovering.snapshot(); reads != acpStartRecoveryConcurrency {
		t.Fatalf("recoveries in flight = %d, want the limit %d", reads, acpStartRecoveryConcurrency)
	}
	close(recovering.release)
	if err := <-done; err != nil {
		t.Fatalf("Tasks that stay blocked stopped the dispatcher: %v", err)
	}
	if reads, _ := recovering.snapshot(); reads != total {
		t.Fatalf("recovered Tasks = %d, want all %d before the first scan", reads, total)
	}
}

func TestACPDispatcherStartRecoveryKeepsOneSessionSerial(t *testing.T) {
	t.Parallel()
	const inSession, independent = 4, 3
	dispatcher, recovering := newStartRecoveryDispatcher(t, inSession+independent, inSession)
	done := make(chan error, 1)
	go func() { done <- dispatcher.recoverStaleAttempts(t.Context()) }()

	waitForStartRecoveryReads(t, recovering, independent+1)
	time.Sleep(50 * time.Millisecond)
	if reads, _ := recovering.snapshot(); reads != independent+1 {
		t.Fatalf("recoveries in flight = %d, want %d independent Tasks and one Session turn", reads, independent)
	}
	close(recovering.release)
	err := <-done
	if _, blocked := errors.AsType[*acpTaskRecoveryErrors](err); !blocked || !errors.Is(err, errStartRecoveryRead) {
		t.Fatalf("recoverStaleAttempts() error = %v, want the per-Task recovery errors", err)
	}
	if got := strings.Count(err.Error(), errStartRecoveryRead.Error()); got != inSession+independent {
		t.Fatalf("reported Task errors = %d, want %d", got, inSession+independent)
	}
	if reads, overlap := recovering.snapshot(); overlap || reads != inSession+independent {
		t.Fatalf("reads = %d, overlapping Session recoveries = %v", reads, overlap)
	}
}

func TestACPDispatcherStartRecoveryStopsWhenCancelled(t *testing.T) {
	t.Parallel()
	dispatcher, recovering := newStartRecoveryDispatcher(t, acpStartRecoveryConcurrency+5, 0)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- dispatcher.recoverStaleAttempts(ctx) }()
	waitForStartRecoveryReads(t, recovering, acpStartRecoveryConcurrency)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("recoverStaleAttempts() error = %v, want the cancellation", err)
	}
}
