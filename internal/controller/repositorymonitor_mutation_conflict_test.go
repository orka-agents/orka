package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

type mutationCreateErrorStore struct {
	store.RepositoryMonitorStore
	err error
}

func (s *mutationCreateErrorStore) CreateGitHubMutationRecord(context.Context, *store.GitHubMutationRecord) error {
	return s.err
}

func TestRepositoryMonitorMutationDuplicateCreateUsesConflictContract(t *testing.T) {
	monitor, _ := repositoryMonitorInventoryTestObjects("mutation-conflict")
	db := setupControllerSQLiteStore(t)
	conflict := fmt.Errorf("%w: mutation create conflict", store.ErrConflict)
	aborted := fmt.Errorf("%w: %w", storagev1.ErrOperationAborted, store.ErrConflict)
	constraint := errors.New("check constraint violated")
	for _, tc := range []struct {
		name              string
		err               error
		existingOperation string
		wantErr           error
	}{
		{name: "typed conflict with matching audit", err: conflict, existingOperation: repositoryMonitorReadinessOperation},
		{name: "typed conflict without audit", err: conflict, wantErr: conflict},
		{name: "typed conflict with mismatched audit", err: conflict, existingOperation: "submit_review", wantErr: conflict},
		{name: "driver constraint wording without conflict", err: constraint, existingOperation: repositoryMonitorReadinessOperation, wantErr: constraint},
		{name: "aborted conflict without audit", err: aborted, wantErr: aborted},
		{name: "aborted conflict with matching audit", err: aborted, existingOperation: repositoryMonitorReadinessOperation, wantErr: aborted},
		{name: "fenced write", err: store.FencedErrorf("controller epoch fence is stale"), wantErr: store.ErrFenced},
		{name: "precondition failure", err: store.PreconditionFailedErrorf("record version changed"), wantErr: store.ErrPreconditionFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := "ghmut-" + repositoryMonitorShortHash(tc.name)
			if tc.existingOperation != "" {
				if err := db.CreateGitHubMutationRecord(t.Context(), &store.GitHubMutationRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Operation: tc.existingOperation}); err != nil {
					t.Fatal(err)
				}
			}
			r := &RepositoryMonitorReconciler{Store: &mutationCreateErrorStore{RepositoryMonitorStore: db, err: tc.err}}
			err := r.recordRepositoryMonitorGitHubMutation(t.Context(), monitor, &store.GitHubMutationRecord{ID: id, Operation: repositoryMonitorReadinessOperation})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("recordRepositoryMonitorGitHubMutation() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
