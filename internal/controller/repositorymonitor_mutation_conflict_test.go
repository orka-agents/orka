package controller

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/orka-agents/orka/internal/store"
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
	for _, tc := range []struct {
		name    string
		err     error
		wantErr bool
	}{
		{name: "typed conflict without driver wording", err: fmt.Errorf("%w: mutation already exists", store.ErrConflict)},
		{name: "driver constraint wording without conflict", err: errors.New("check constraint violated"), wantErr: true},
		{name: "fenced write", err: store.FencedErrorf("controller epoch fence is stale"), wantErr: true},
		{name: "precondition failure", err: store.PreconditionFailedErrorf("record version changed"), wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &RepositoryMonitorReconciler{Store: &mutationCreateErrorStore{RepositoryMonitorStore: db, err: tc.err}}
			err := r.recordRepositoryMonitorGitHubMutation(t.Context(), monitor, &store.GitHubMutationRecord{ID: "ghmut-dup", Operation: repositoryMonitorReadinessOperation})
			if (err != nil) != tc.wantErr {
				t.Fatalf("recordRepositoryMonitorGitHubMutation() error = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
