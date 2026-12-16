package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
)

func TestRepositoryMonitorChecksTheRepairBranchBeforeDeferring(t *testing.T) {
	const repo = "orka-agents/orka"
	const branch = "feature/nested"
	now := time.Now().UTC()
	done := now.Add(-time.Minute)
	expired := now.Add(-repositoryMonitorStaleHeadReadWindow)
	future := now.Add(time.Minute)
	for _, tc := range []struct {
		name        string
		change      func(*store.RepairJob)
		ref         string
		tip         string
		objectType  string
		status      int
		wantReads   int32
		deferReview bool
	}{
		{name: "confirmed delivery", wantReads: 1, deferReview: true},
		{name: "actual revert", tip: "source", wantReads: 1},
		{name: "unrelated branch tip", tip: "other", wantReads: 1},
		{name: "wrong ref", ref: "refs/heads/other", wantReads: 1},
		{name: "wrong type", objectType: "tag", wantReads: 1},
		{name: "unreadable ref", status: http.StatusNotFound, wantReads: 1},
		{name: "incomplete job", change: func(job *store.RepairJob) { job.CompletedAt = nil }},
		{name: "no push", change: func(job *store.RepairJob) { job.PushedSHA = "" }},
		{name: "same head validation", change: func(job *store.RepairJob) { job.PushedSHA = job.HeadSHA }},
		{name: "current delivery", change: func(job *store.RepairJob) { job.HeadSHA = "earlier"; job.PushedSHA = "source" }},
		{name: "old receipt", change: func(job *store.RepairJob) { job.CompletedAt = &expired }},
		{name: "future receipt", change: func(job *store.RepairJob) { job.CompletedAt = &future }},
		{name: "failed job", change: func(job *store.RepairJob) { job.Phase = repositoryMonitorRepairPhaseFailed }},
		{name: "different PR", change: func(job *store.RepairJob) { job.PRNumber++ }},
		{name: "different repository", change: func(job *store.RepairJob) { job.Repo = "org/other" }},
		{name: "different branch", change: func(job *store.RepairJob) { job.Branch = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("branch")
			pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: "source", HeadBranch: branch, HeadRepo: repo}
			job := &store.RepairJob{Repo: repo, PRNumber: 7, Branch: branch, HeadSHA: "source", PushedSHA: "delivered", Phase: repositoryMonitorRepairPhaseSucceeded, CompletedAt: &done}
			if tc.change != nil {
				tc.change(job)
			}
			var reads atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				reads.Add(1)
				if req.Method != http.MethodGet || req.URL.Path != "/repos/"+repo+"/git/ref/heads/"+branch {
					t.Errorf("unexpected endpoint %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.status != 0 {
					w.WriteHeader(tc.status)
					return
				}
				err := json.NewEncoder(w).Encode(map[string]any{
					"ref":    firstNonEmptyString(tc.ref, "refs/heads/"+branch),
					"object": map[string]string{"type": firstNonEmptyString(tc.objectType, "commit"), "sha": firstNonEmptyString(tc.tip, "delivered")},
				})
				if err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			r := &RepositoryMonitorReconciler{GitHubAPIBaseURL: server.URL}
			got := r.repositoryMonitorRepairPushAheadOfPullRequest(t.Context(), monitor, repo, "", pr, job, now)
			if got != tc.deferReview || reads.Load() != tc.wantReads {
				t.Fatalf("defer=%v reads=%d, want %v and %d", got, reads.Load(), tc.deferReview, tc.wantReads)
			}
		})
	}
}
