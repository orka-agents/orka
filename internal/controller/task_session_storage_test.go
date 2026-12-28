package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
)

type lossySessionStore struct {
	*sqlite.Store
	appendErrs []error
}

func (s *lossySessionStore) AppendMessagesWithLock(
	ctx context.Context, owner store.SessionOwnerWrite, messages []store.SessionMessage,
) error {
	if len(s.appendErrs) == 0 {
		return s.Store.AppendMessagesWithLock(ctx, owner, messages)
	}
	err := s.appendErrs[0]
	s.appendErrs = s.appendErrs[1:]
	if errors.Is(err, store.ErrOutcomeUnknown) {
		if appendErr := s.Store.AppendMessagesWithLock(ctx, owner, messages); appendErr != nil {
			return appendErr
		}
	}
	return err
}

func TestCompleteTaskRetriesASessionAppendTheStoreHasNotAccepted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "append-task", Namespace: "default", UID: "append-task-uid"},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAI, Prompt: "summarize the release",
			SessionRef: &corev1alpha1.SessionReference{Name: "append-session", Append: true},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
	}
	r := newUnitReconciler(newTestScheme(), task)
	backend := r.SessionManager.store.(*sqlite.Store)
	sessions := &lossySessionStore{Store: backend, appendErrs: []error{
		fmt.Errorf("append: %w", store.ErrNotReady),
		fmt.Errorf("append: %w", store.ErrOutcomeUnknown),
	}}
	r.SessionManager = NewSessionManager(sessions)
	if err := backend.CreateSession(ctx, &store.SessionRecord{
		Namespace: "default", Name: "append-session", SessionType: "task",
		ActiveTask: task.Name, ActiveTaskUID: string(task.UID),
	}); err != nil {
		t.Fatal(err)
	}
	requireSession := func(locked bool, messages int) {
		t.Helper()
		session, err := backend.GetSession(ctx, "default", "append-session")
		if err != nil {
			t.Fatal(err)
		}
		transcript, err := backend.LoadTranscript(ctx, "default", "append-session", 0)
		if err != nil {
			t.Fatal(err)
		}
		if (session.ActiveTask == task.Name) != locked || len(transcript) != messages || session.MessageCount != messages {
			t.Fatalf("session active task %q, %d transcript messages (count %d); want locked=%v with %d",
				session.ActiveTask, len(transcript), session.MessageCount, locked, messages)
		}
	}

	for _, want := range []error{store.ErrNotReady, store.ErrOutcomeUnknown} {
		if _, err := r.completeTask(ctx, task.DeepCopy(), corev1alpha1.TaskPhaseSucceeded, "done"); !errors.Is(err, want) {
			t.Fatalf("completion = %v, want %v so the Task is retried", err, want)
		}
	}
	requireSession(true, 1)

	if _, err := r.completeTask(ctx, task.DeepCopy(), corev1alpha1.TaskPhaseSucceeded, "done"); err != nil {
		t.Fatalf("completion after the store accepts writes: %v", err)
	}
	requireSession(false, 1)
}

func TestSessionAppendOfATaskTurnCanBeRepeated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "repeat-task", Namespace: "default", UID: "repeat-task-uid"},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAI, Prompt: "summarize the release",
			SessionRef: &corev1alpha1.SessionReference{Name: "repeat-session", Append: true},
		},
	}
	r := newUnitReconciler(newTestScheme(), task)
	backend := r.SessionManager.store.(*sqlite.Store)
	if err := backend.CreateSession(ctx, &store.SessionRecord{
		Namespace: "default", Name: "repeat-session", SessionType: "task",
		ActiveTask: task.Name, ActiveTaskUID: string(task.UID),
	}); err != nil {
		t.Fatal(err)
	}
	requireTranscript := func(roles ...string) {
		t.Helper()
		transcript, err := backend.LoadTranscript(ctx, "default", "repeat-session", 0)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(transcript))
		for _, message := range transcript {
			got = append(got, message.Role)
		}
		if fmt.Sprint(got) != fmt.Sprint(roles) {
			t.Fatalf("transcript roles = %v, want %v", got, roles)
		}
	}

	if err := r.SessionManager.AppendMessages(ctx, task, r.ResultStore); err != nil {
		t.Fatalf("first append: %v", err)
	}
	requireTranscript("user")
	if err := r.SessionManager.AppendMessages(ctx, task, r.ResultStore); err != nil {
		t.Fatalf("repeated append: %v", err)
	}
	requireTranscript("user")

	if err := r.ResultStore.SaveResult(ctx, task.Namespace, task.Name, []byte("release summary")); err != nil {
		t.Fatal(err)
	}
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	if err := r.SessionManager.AppendMessages(ctx, task, r.ResultStore); err != nil {
		t.Fatalf("append once the result is available: %v", err)
	}
	requireTranscript("user", "assistant")
}

type sessionResultReadFailure struct {
	store.ResultStore
	reads int
	err   error
}

func (s *sessionResultReadFailure) GetResult(ctx context.Context, namespace, name string) ([]byte, error) {
	s.reads++
	if s.reads == 2 {
		return nil, s.err
	}
	return s.ResultStore.GetResult(ctx, namespace, name)
}

func TestCompleteTaskRetriesSessionResultRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		err            error
		promptIncluded bool
	}{
		{name: "unavailable", err: store.ErrUnavailable},
		{name: "read failure with existing prompt", err: errors.New("read failed"), promptIncluded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Name: "result-task", Namespace: "default", UID: "result-task-uid"},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeAI, Prompt: "question",
					SessionRef: &corev1alpha1.SessionReference{Name: "result-session", Create: true, Append: true, PromptIncluded: tc.promptIncluded},
				},
				Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseRunning},
			}
			r := newUnitReconciler(newTestScheme(), task)
			backend := r.SessionManager.store.(*sqlite.Store)
			require.NoError(t, r.SessionManager.AcquireLock(ctx, task))
			initialCount := 0
			if tc.promptIncluded {
				require.NoError(t, backend.AppendMessages(ctx, task.Namespace, task.Spec.SessionRef.Name, []store.SessionMessage{
					{Role: sessionTestRoleUser, Content: task.Spec.Prompt},
				}))
				initialCount = 1
			}
			require.NoError(t, r.ResultStore.SaveResult(ctx, task.Namespace, task.Name, []byte("answer")))
			r.ResultStore = &sessionResultReadFailure{ResultStore: r.ResultStore, err: tc.err}
			_, err := r.completeTask(ctx, task.DeepCopy(), corev1alpha1.TaskPhaseSucceeded, "done")
			require.True(t, store.IsTemporaryStorageError(err))
			session, err := backend.GetSession(ctx, task.Namespace, task.Spec.SessionRef.Name)
			require.NoError(t, err)
			require.Equal(t, task.Name, session.ActiveTask)
			require.EqualValues(t, initialCount, session.MessageCount)

			_, err = r.completeTask(ctx, task.DeepCopy(), corev1alpha1.TaskPhaseSucceeded, "done")
			require.NoError(t, err)
			session, err = backend.GetSession(ctx, task.Namespace, task.Spec.SessionRef.Name)
			require.NoError(t, err)
			require.Empty(t, session.ActiveTask)
			messages, err := backend.LoadTranscript(ctx, task.Namespace, task.Spec.SessionRef.Name, 0)
			require.NoError(t, err)
			require.Len(t, messages, 2)
			require.Equal(t, task.Spec.Prompt, messages[0].Content)
			require.Equal(t, sessionTestRoleAssistant, messages[1].Role)
			require.Equal(t, "answer", messages[1].Content)
		})
	}
}
