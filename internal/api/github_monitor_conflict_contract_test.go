package api

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/store/sqlite"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type conflictReportingState struct {
	storagev1.StateProvider
}

func (conflictReportingState) CreateGitHubMutationRecord(context.Context, *storagev1.GitHubMutationRecord) error {
	return fmt.Errorf("%w: the mutation record conflicts with a stored one", storagev1.ErrConflict)
}

func githubMonitorWireConflict(t *testing.T) error {
	t.Helper()
	db, err := sqlite.NewDB(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	remote := wiretest.State(t, conflictReportingState{StateProvider: sqlite.NewStore(db, ":memory:")})
	err = remote.CreateGitHubMutationRecord(t.Context(), &storagev1.GitHubMutationRecord{ID: "ghmut-dup", MonitorNamespace: "demo", MonitorName: "repo-monitor", Operation: "comment"})
	if !errors.Is(err, store.ErrConflict) {
		t.Fatalf("CreateGitHubMutationRecord() over the storage wire error = %v, want a conflict outcome", err)
	}
	if err == store.ErrConflict {
		t.Fatal("storage wire returned the bare sentinel; the test no longer covers the decoded remote error")
	}
	if strings.Contains(strings.ToLower(err.Error()), "constraint") {
		t.Fatalf("wire conflict %q carries SQLite wording; the test no longer covers other backends", err)
	}
	return err
}

type racingCreateStore struct {
	store.RepositoryMonitorStore
	err   error
	calls int
}

func (s *racingCreateStore) CreateWorkAction(ctx context.Context, action *store.WorkAction) error {
	s.calls++
	if err := s.RepositoryMonitorStore.CreateWorkAction(ctx, action); err != nil {
		return err
	}
	return s.err
}

func (s *racingCreateStore) CreateGitHubMutationRecord(context.Context, *store.GitHubMutationRecord) error {
	s.calls++
	return s.err
}

func githubMonitorCreateErrorCases(t *testing.T) []struct {
	name    string
	err     error
	wantErr bool
} {
	t.Helper()
	return []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "typed conflict from the storage wire", err: githubMonitorWireConflict(t)},
		{name: "constraint wording without the conflict type", err: errors.New("CHECK constraint failed: record"), wantErr: true},
		{name: "fenced write", err: store.FencedErrorf("controller epoch fence does not match"), wantErr: true},
	}
}

func TestUpsertRepositoryMonitorCommandWorkActionUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range githubMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			_, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			racing := &racingCreateStore{RepositoryMonitorStore: handlers.repositoryMonitorStore, err: tc.err}
			handlers.repositoryMonitorStore = racing
			monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "repo-monitor", Namespace: "demo"}}
			command := &store.CommandEvent{ID: "cmd-race", Kind: repositoryMonitorTargetKindIssue, Number: 43, Intent: commandIntentPlan, Status: githubCommandStatusAccepted}
			err := handlers.upsertRepositoryMonitorCommandWorkAction(t.Context(), monitor, command, "")
			if racing.calls == 0 {
				t.Fatal("the work action was never created")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("upsertRepositoryMonitorCommandWorkAction() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestRecordRepositoryMonitorGitHubMutationUsesConflictContract(t *testing.T) {
	t.Parallel()
	for _, tc := range githubMonitorCreateErrorCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			_, handlers := setupRepositoryMonitorHandlers(t, ContextTokenConfig{}, ContextTokenAuthorizationModeOff)
			racing := &racingCreateStore{RepositoryMonitorStore: handlers.repositoryMonitorStore, err: tc.err}
			handlers.repositoryMonitorStore = racing
			monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "repo-monitor", Namespace: "demo"}}
			err := handlers.recordRepositoryMonitorGitHubMutation(t.Context(), monitor, &store.GitHubMutationRecord{ID: "ghmut-dup", Operation: "comment"})
			if racing.calls == 0 {
				t.Fatal("the mutation record was never created")
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("recordRepositoryMonitorGitHubMutation() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
