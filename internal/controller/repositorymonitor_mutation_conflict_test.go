package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type mutationCreateErrorStore struct {
	store.RepositoryMonitorStore
	err      error
	existing *store.GitHubMutationRecord
}

func (s *mutationCreateErrorStore) CreateGitHubMutationRecord(ctx context.Context, _ *store.GitHubMutationRecord) error {
	if s.existing != nil {
		if err := s.RepositoryMonitorStore.CreateGitHubMutationRecord(ctx, s.existing); err != nil {
			return err
		}
	}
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
				if err := db.CreateGitHubMutationRecord(t.Context(), &store.GitHubMutationRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Operation: tc.existingOperation, Status: repositoryMonitorRunPhaseSucceeded, ExternalID: "9001"}); err != nil {
					t.Fatal(err)
				}
			}
			r := &RepositoryMonitorReconciler{Store: &mutationCreateErrorStore{RepositoryMonitorStore: db, err: tc.err}}
			mutation := &store.GitHubMutationRecord{ID: id, Operation: repositoryMonitorReadinessOperation, Status: repositoryMonitorAutomergeStateStarted}
			err := r.recordRepositoryMonitorGitHubMutation(t.Context(), monitor, mutation)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("recordRepositoryMonitorGitHubMutation() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && (mutation.Status != repositoryMonitorRunPhaseSucceeded || mutation.ExternalID != "9001") {
				t.Fatalf("recovered mutation status = %q, external ID = %q; want succeeded, 9001", mutation.Status, mutation.ExternalID)
			}
		})
	}
}

func TestRepositoryMonitorIssueStatusCommentRecoversSucceededMutationConflict(t *testing.T) {
	ctx := t.Context()
	monitor, forgeSecret := repositoryMonitorInventoryTestObjects("comment-conflict")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	db := setupControllerSQLiteStore(t)
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	record := &store.ActionRecord{ID: "plan-44", CommandEventID: "cmd-plan", ActionKind: repositoryMonitorIssueActionPlan}
	existing := &store.GitHubMutationRecord{
		ID:               "ghmut-" + repositoryMonitorShortHash(record.ID+"|create_comment"),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		CommandEventID:   record.CommandEventID,
		Operation:        "create_comment",
		TargetKind:       item.Kind,
		TargetNumber:     item.Number,
		Status:           repositoryMonitorRunPhaseSucceeded,
		ExternalID:       "9001",
		GitHubURL:        "https://github.com/orka-agents/orka/issues/44#issuecomment-9001",
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/graphql" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":{"repository":{"issue":{"comments":{"nodes":[],"pageInfo":{"hasPreviousPage":false,"startCursor":""}}}}}}`))
			return
		}
		t.Errorf("unexpected duplicate GitHub request: %s %s", req.Method, req.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	seeded := *item
	if err := db.UpsertMonitorItem(ctx, &seeded); err != nil {
		t.Fatal(err)
	}
	reconciler := &RepositoryMonitorReconciler{
		Client:           fake.NewClientBuilder().WithScheme(scheme).WithObjects(forgeSecret).Build(),
		Store:            &mutationCreateErrorStore{RepositoryMonitorStore: db, err: store.ErrConflict, existing: existing},
		GitHubAPIBaseURL: server.URL,
	}
	if err := reconciler.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, record); err != nil {
		t.Fatalf("upsertRepositoryMonitorIssueStatusComment() error = %v", err)
	}
	current, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, item.Kind, item.ItemKey)
	if err != nil {
		t.Fatal(err)
	}
	if current.StatusCommentID != existing.ExternalID || current.StatusCommentURL != existing.GitHubURL {
		t.Fatalf("persisted status comment = (%q, %q), want (%q, %q)", current.StatusCommentID, current.StatusCommentURL, existing.ExternalID, existing.GitHubURL)
	}
}

func TestRepositoryMonitorIssueStatusCommentDefersStartedMutation(t *testing.T) {
	ctx := t.Context()
	monitor, forgeSecret := repositoryMonitorInventoryTestObjects("comment-in-flight")
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	db := setupControllerSQLiteStore(t)
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "44", Number: 44, State: "open"}
	record := &store.ActionRecord{ID: "plan-44", CommandEventID: "cmd-plan", ActionKind: repositoryMonitorIssueActionPlan}
	startedAt := time.Now()
	existing := &store.GitHubMutationRecord{
		ID:               "ghmut-" + repositoryMonitorShortHash(record.ID+"|create_comment"),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		CommandEventID:   record.CommandEventID,
		Operation:        "create_comment",
		TargetKind:       item.Kind,
		TargetNumber:     item.Number,
		Status:           repositoryMonitorAutomergeStateStarted,
		PendingAt:        &startedAt,
	}
	transport := controlReadinessHTTPTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/graphql" {
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":{"repository":{"issue":{"comments":{"nodes":[],"pageInfo":{"hasPreviousPage":false,"startCursor":""}}}}}}`)), Request: req}, nil
		}
		t.Errorf("unexpected duplicate GitHub request: %s %s", req.Method, req.URL.Path)
		return nil, errors.New("unexpected duplicate GitHub request")
	})
	reconciler := &RepositoryMonitorReconciler{
		Client:     fake.NewClientBuilder().WithScheme(scheme).WithObjects(forgeSecret).Build(),
		Store:      &mutationCreateErrorStore{RepositoryMonitorStore: db, err: store.ErrConflict, existing: existing},
		HTTPClient: &http.Client{Transport: transport},
	}
	err := reconciler.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, record)
	if !errors.Is(err, store.ErrConflict) || !errors.Is(err, errRepositoryMonitorMutationInFlight) {
		t.Fatalf("create conflict with started mutation returned %v, want an in-flight conflict", err)
	}
	if got := repositoryMonitorRunFailureState(err); got != repositoryMonitorRunRetryScheduled {
		t.Fatalf("run failure state for a create that raced a fresh attempt = %q, want %q", got, repositoryMonitorRunRetryScheduled)
	}
	reconciler.Store = db
	if err := reconciler.upsertRepositoryMonitorIssueStatusComment(ctx, monitor, item, record); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("lookup of started mutation returned %v, want conflict", err)
	}
	current, err := db.GetGitHubMutationRecord(ctx, monitor.Namespace, existing.ID)
	if err != nil {
		t.Fatal(err)
	}
	if current.Status != repositoryMonitorAutomergeStateStarted {
		t.Fatalf("mutation status = %q, want started", current.Status)
	}
}
