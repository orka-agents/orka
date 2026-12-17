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
		previous    string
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
		{name: "delivery before item reset", previous: "earlier", change: func(job *store.RepairJob) { job.HeadSHA = "earlier"; job.PushedSHA = "source" }},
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
			history := &repositoryMonitorRepairHistory{latest: job, pushes: []*store.RepairJob{job}}
			got := r.repositoryMonitorPullRequestHeadBehind(t.Context(), monitor, repo, "", pr, history, tc.previous, now)
			if got != tc.deferReview || reads.Load() != tc.wantReads {
				t.Fatalf("defer=%v reads=%d, want %v and %d", got, reads.Load(), tc.deferReview, tc.wantReads)
			}
			if tc.change == nil {
				reads.Store(0)
				got = r.repositoryMonitorPullRequestHeadBehind(t.Context(), monitor, repo, "", pr, nil, "delivered", now)
				if got != tc.deferReview || reads.Load() != 1 {
					t.Fatalf("without repair history got defer=%v reads=%d, want %v and 1", got, reads.Load(), tc.deferReview)
				}
			}
		})
	}
}

func TestRepositoryMonitorConfirmsOnlyContinuousRepairPushes(t *testing.T) {
	now := time.Now().UTC()
	earlier := now.Add(-3 * time.Minute)
	later := now.Add(-time.Minute)
	future := now.Add(time.Minute)
	for _, tc := range []struct {
		name        string
		change      func(*store.RepairJob)
		refresh     func(*repositoryMonitorPullRequest)
		thirdFrom   string
		tip         string
		deferReview bool
	}{
		{name: "connected pushes", deferReview: true},
		{name: "three pushes", thirdFrom: "c", tip: "d", deferReview: true},
		{name: "later unrelated push", thirdFrom: "unrelated", tip: "d"},
		{name: "ambiguous successor", thirdFrom: "b", tip: "d"},
		{name: "fork tip", refresh: func(pr *repositoryMonitorPullRequest) { pr.HeadRepo = "other/fork" }},
		{name: "pull base moved", refresh: func(pr *repositoryMonitorPullRequest) { pr.BaseSHA = "another" }},
		{name: "repository case", change: func(j *store.RepairJob) { j.Repo = "Orka-Agents/Orka" }, deferReview: true},
		{name: "reset to first head", tip: "a"},
		{name: "unrecorded new tip", tip: "other"},
		{name: "unknown head", change: func(j *store.RepairJob) { j.HeadSHA = "unknown" }},
		{name: "other branch", change: func(j *store.RepairJob) { j.Branch = "other" }},
		{name: "other repository", change: func(j *store.RepairJob) { j.Repo = "org/other" }},
		{name: "new base", change: func(j *store.RepairJob) { j.BaseSHA = "new-base" }},
		{name: "retargeted", change: func(j *store.RepairJob) { j.BaseBranch = "other" }},
		{name: "other PR", change: func(j *store.RepairJob) { j.PRNumber++ }},
		{name: "other monitor", change: func(j *store.RepairJob) { j.MonitorName = "other" }},
		{name: "missing completion", change: func(j *store.RepairJob) { j.CompletedAt = nil }},
		{name: "future completion", change: func(j *store.RepairJob) { j.CompletedAt = &future }},
		{name: "tied timestamps", change: func(j *store.RepairJob) { j.CreatedAt = earlier }},
		{name: "overlapping deliveries", change: func(j *store.RepairJob) { j.CreatedAt = earlier.Add(-time.Second) }},
		{name: "out of order", change: func(j *store.RepairJob) { j.CreatedAt = later.Add(time.Second) }},
		{name: "failed delivery", change: func(j *store.RepairJob) { j.Phase = repositoryMonitorRepairPhaseFailed }},
		{name: "validation only", change: func(j *store.RepairJob) { j.PushedSHA = j.HeadSHA }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			monitor, _ := repositoryMonitorInventoryTestObjects("chain")
			pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: "a", HeadBranch: "topic", HeadRepo: "orka-agents/orka", BaseSHA: "base", BaseBranch: "main"}
			first := store.RepairJob{
				ID: "first", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				PRNumber: pr.Number, Repo: pr.HeadRepo, Branch: pr.HeadBranch, HeadSHA: pr.HeadSHA, PushedSHA: "b",
				BaseSHA: pr.BaseSHA, BaseBranch: pr.BaseBranch, Phase: repositoryMonitorRepairPhaseSucceeded,
				CreatedAt: earlier.Add(-time.Minute), CompletedAt: &earlier,
			}
			second := first
			second.ID, second.HeadSHA, second.PushedSHA = "next", "b", "c"
			second.CreatedAt, second.CompletedAt = earlier.Add(time.Minute), &later
			if tc.change != nil {
				tc.change(&second)
			}
			db := setupControllerSQLiteStore(t)
			jobs := []*store.RepairJob{&second, &first}
			if tc.thirdFrom != "" {
				third := second
				third.ID, third.HeadSHA, third.PushedSHA = "third", tc.thirdFrom, "d"
				third.CreatedAt, third.CompletedAt = later.Add(time.Second), &now
				jobs = append(jobs, &third)
			}
			for _, job := range jobs {
				if err := db.CreateRepairJob(t.Context(), job); err != nil {
					t.Fatal(err)
				}
			}
			r := &RepositoryMonitorReconciler{Store: db}
			state, history, err := r.repositoryMonitorRepairHistoryForHead(t.Context(), monitor, pr.Number, pr.HeadSHA, now)
			if err != nil || state != first.Phase || history == nil || history.latest == nil || history.latest.ID != first.ID {
				t.Fatalf("source job was lost, state=%q err=%v", state, err)
			}
			if tc.refresh != nil {
				tc.refresh(&pr)
			}
			if got := history.reaches(pr, firstNonEmptyString(tc.tip, "c")); got != tc.deferReview {
				t.Fatalf("defer=%v, want %v", got, tc.deferReview)
			}
		})
	}
}
