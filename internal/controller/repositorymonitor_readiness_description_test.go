package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryMonitorReadinessDescribesTheStateItReports(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, _ := repositoryMonitorInventoryTestObjects("describe-state")
	r := &RepositoryMonitorReconciler{Store: db}
	head := "head-describe"
	for _, tc := range []struct {
		name      string
		pr        repositoryMonitorPullRequest
		item      store.MonitorItem
		action    *store.WorkAction
		wantState string
		want      string
	}{
		{
			name:      "pause label",
			pr:        repositoryMonitorPullRequest{Number: 1, HeadSHA: head, Labels: []string{"orka:pause"}},
			wantState: repositoryMonitorStatusFailure,
			want:      "Automation is paused: the orka:pause label is set.",
		},
		{
			name:      "stopped by a command",
			pr:        repositoryMonitorPullRequest{Number: 2, HeadSHA: head},
			item:      store.MonitorItem{SkipReason: repositoryMonitorIssueSkipStoppedByCommand},
			wantState: repositoryMonitorStatusFailure,
			want:      "Automation is paused: a maintainer stopped it on this pull request.",
		},
		{
			name:      "review running",
			pr:        repositoryMonitorPullRequest{Number: 3, HeadSHA: head},
			action:    &store.WorkAction{ID: "wa-review", TargetNumber: 3, DesiredAction: "review", Status: "running", Attempt: 1},
			wantState: repositoryMonitorStatusPending,
			want:      "Reviewing this commit.",
		},
		{
			name:      "review retrying",
			pr:        repositoryMonitorPullRequest{Number: 4, HeadSHA: head},
			action:    &store.WorkAction{ID: "wa-retry", TargetNumber: 4, DesiredAction: "review", Status: "retry_pending", Attempt: 3},
			wantState: repositoryMonitorStatusPending,
			want:      "Retrying: reviewing this commit (attempt 3).",
		},
		{
			name:      "repair running",
			pr:        repositoryMonitorPullRequest{Number: 5, HeadSHA: head},
			action:    &store.WorkAction{ID: "wa-repair", TargetNumber: 5, DesiredAction: "repair", Status: "queued"},
			wantState: repositoryMonitorStatusPending,
			want:      "Repairing review findings on this commit.",
		},
		{
			name:      "unknown action keeps the generic wait",
			pr:        repositoryMonitorPullRequest{Number: 6, HeadSHA: head},
			action:    &store.WorkAction{ID: "wa-other", TargetNumber: 6, DesiredAction: "automerge", Status: "queued"},
			wantState: repositoryMonitorStatusPending,
			want:      "Waiting for current-head workflow actions to finish.",
		},
		{
			name:      "repair queued",
			pr:        repositoryMonitorPullRequest{Number: 7, HeadSHA: head},
			item:      store.MonitorItem{RepairState: repositoryMonitorRepairPhaseQueued},
			wantState: repositoryMonitorStatusPending,
			want:      "Repair is queued for this commit.",
		},
		{
			name:      "repair failed",
			pr:        repositoryMonitorPullRequest{Number: 8, HeadSHA: head},
			item:      store.MonitorItem{RepairState: repositoryMonitorRepairPhaseFailed},
			wantState: repositoryMonitorStatusFailure,
			want:      "Repair did not complete successfully.",
		},
		{
			name:      "review needs a person",
			pr:        repositoryMonitorPullRequest{Number: 9, HeadSHA: head},
			item:      store.MonitorItem{LastVerdict: repositoryMonitorReviewVerdictNeedsHuman, LastReviewedHeadSHA: head},
			wantState: repositoryMonitorStatusFailure,
			want:      "Needs you: the review of this commit asks for a person to decide.",
		},
		{
			name:      "review security sensitive",
			pr:        repositoryMonitorPullRequest{Number: 10, HeadSHA: head},
			item:      store.MonitorItem{LastVerdict: repositoryMonitorReviewVerdictSecuritySensitive, LastReviewedHeadSHA: head},
			wantState: repositoryMonitorStatusFailure,
			want:      "Needs you: the review marked this commit security-sensitive.",
		},
		{
			name:      "review failed",
			pr:        repositoryMonitorPullRequest{Number: 11, HeadSHA: head},
			item:      store.MonitorItem{LastVerdict: repositoryMonitorReviewVerdictFailed, LastReviewedHeadSHA: head},
			wantState: repositoryMonitorStatusFailure,
			want:      "The review of this commit did not complete, so readiness is not established.",
		},
	} {
		if tc.action != nil {
			tc.action.MonitorNamespace, tc.action.MonitorName = monitor.Namespace, monitor.Name
			tc.action.TargetKind, tc.action.TargetSHA = repositoryMonitorPullRequestKind, head
			if err := db.CreateWorkAction(ctx, tc.action); err != nil {
				t.Fatalf("%s: CreateWorkAction() error = %v", tc.name, err)
			}
		}
		tc.item.Number = tc.pr.Number
		state, description, err := r.repositoryMonitorReadyOutcome(ctx, monitor, tc.pr, &tc.item)
		if err != nil || state != tc.wantState || description != tc.want {
			t.Fatalf("%s: readiness = %s %q err=%v, want %s %q", tc.name, state, description, err, tc.wantState, tc.want)
		}
		if len(description) > repositoryMonitorReadinessDescriptionLimit {
			t.Fatalf("%s: description is %d bytes, over GitHub's limit", tc.name, len(description))
		}
	}
}

func TestRepositoryMonitorReadinessDescriptionStaysWithinGitHubLimit(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("é", 400)
	for _, in := range []string{long, "Automation is paused: the " + long + " label is set.", "  line\n\tbreak\x00 and\x1b spaces  "} {
		out := repositoryMonitorReadinessDescription(in)
		if utf8.RuneCountInString(out) > repositoryMonitorReadinessDescriptionLimit || !utf8.ValidString(out) {
			t.Fatalf("description %q exceeds %d characters or is invalid UTF-8", out, repositoryMonitorReadinessDescriptionLimit)
		}
		if strings.ContainsAny(out, "\n\t\x00\x1b") {
			t.Fatalf("description %q keeps control characters", out)
		}
	}
	if got := repositoryMonitorReadinessDescription("  line\n\tbreak\x00 and\x1b spaces  "); got != "line break and spaces" {
		t.Fatalf("description = %q, want collapsed whitespace", got)
	}
	monitor, _ := repositoryMonitorInventoryTestObjects("long-label")
	monitor.Spec.Policy.PauseLabels = []string{long}
	r := &RepositoryMonitorReconciler{Store: setupControllerSQLiteStore(t)}
	_, description, err := r.repositoryMonitorReadyOutcome(context.Background(), monitor, repositoryMonitorPullRequest{Number: 1, HeadSHA: "h", Labels: []string{long}}, &store.MonitorItem{})
	if err != nil || utf8.RuneCountInString(description) > repositoryMonitorReadinessDescriptionLimit {
		t.Fatalf("long label description = %q err=%v", description, err)
	}
}

func TestRepositoryMonitorReadinessLinksTheLatestReviewOfTheHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("ready-target")
	monitor.Spec.Review.Publish.Enabled = true
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sha := "head-target"
	var writes []repositoryMonitorCommitStatus
	latest := map[string]repositoryMonitorCommitStatus{}
	server := httptest.NewServer(repositoryMonitorTestWithoutHeldWorkflowRuns(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/pulls/1"):
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 1, "state": "open", "head": map[string]string{"sha": sha}, "base": map[string]string{"ref": "main"}})
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(`[]`))
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":99,"name":"tests","status":"completed","conclusion":"success"}]}`))
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/status"):
			statuses := []repositoryMonitorCommitStatus{}
			if status, ok := latest[strings.Split(strings.TrimPrefix(req.URL.Path[strings.Index(req.URL.Path, "/commits/"):], "/commits/"), "/")[0]]; ok {
				statuses = append(statuses, status)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "pending", "total_count": len(statuses), "statuses": statuses})
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/statuses/"):
			var status repositoryMonitorCommitStatus
			if err := json.NewDecoder(req.Body).Decode(&status); err != nil {
				t.Error(err)
			}
			status.ID = int64(100 + len(writes))
			writes = append(writes, status)
			latest[req.URL.Path[strings.LastIndex(req.URL.Path, "/")+1:]] = status
			_ = json.NewEncoder(w).Encode(status)
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.Error(w, "unexpected", 500)
		}
	}))
	defer server.Close()
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(), Store: db, GitHubAPIBaseURL: server.URL}
	linked := "https://github.com/orka-agents/orka/pull/1#pullrequestreview-42"
	publish := func(head, phase, otherHead, url string) *store.ReviewPublishRecord {
		t.Helper()
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{
			ID: "review-" + head, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: head,
			Verdict: repositoryMonitorReviewVerdictPassed, ValidationStatus: repositoryMonitorValidationStatusNotRun,
		}); err != nil {
			t.Fatalf("CreateReviewRecord(%s) error = %v", head, err)
		}
		record := &store.ReviewPublishRecord{
			ID: "publish-" + head, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 1, HeadSHA: otherHead,
			ReviewRecordID: "review-" + head, Phase: phase, Event: repositoryMonitorPublishEventComment,
			GitHubReviewURL: url,
		}
		if err := db.CreateReviewPublishRecord(ctx, record); err != nil {
			t.Fatalf("CreateReviewPublishRecord(%s) error = %v", head, err)
		}
		return record
	}
	reconcile := func(head string) {
		t.Helper()
		sha = head
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "1", State: "open", Number: 1, HeadSHA: head, LastReviewID: "review-" + head, LastReviewedHeadSHA: head, LastVerdict: repositoryMonitorReviewVerdictPassed}
		pr := repositoryMonitorPullRequest{Number: 1, HeadSHA: head, State: "open", BaseBranch: "main"}
		if err := r.reconcileRepositoryMonitorReadiness(ctx, monitor, &pr, item); err != nil {
			t.Fatalf("%s: reconcile error = %v", head, err)
		}
	}
	for _, tc := range []struct {
		head       string
		phase      string
		publishFor string
		url        string
		wantTarget string
	}{
		{head: "head-no-url", phase: repositoryMonitorPublishPhaseSucceeded, publishFor: "head-no-url"},
		{head: "head-http", phase: repositoryMonitorPublishPhaseSucceeded, publishFor: "head-http", url: "http://github.com/orka-agents/orka/pull/1#pullrequestreview-1"},
		{head: "head-userinfo", phase: repositoryMonitorPublishPhaseSucceeded, publishFor: "head-userinfo", url: "https://user:pw@github.com/orka-agents/orka/pull/1"},
		{head: "head-unpublished", phase: repositoryMonitorPublishPhaseStarted, publishFor: "head-unpublished", url: linked},
		{head: "head-other", phase: repositoryMonitorPublishPhaseSucceeded, publishFor: "older-head", url: linked},
		{head: "head-good", phase: repositoryMonitorPublishPhaseSucceeded, publishFor: "head-good", url: linked, wantTarget: linked},
	} {
		publish(tc.head, tc.phase, tc.publishFor, tc.url)
		reconcile(tc.head)
		if got := latest[tc.head]; got.TargetURL != tc.wantTarget || got.State != repositoryMonitorStatusSuccess {
			t.Fatalf("%s: status = %+v, want success with target_url %q (writes %+v)", tc.head, got, tc.wantTarget, writes)
		}
	}
	before := len(writes)
	reconcile("head-good")
	if len(writes) != before {
		t.Fatalf("unchanged state and link wrote again: %+v", writes[before:])
	}
	record, err := db.GetReviewPublishRecord(ctx, monitor.Namespace, "publish-head-no-url")
	if err != nil {
		t.Fatal(err)
	}
	record.GitHubReviewURL = linked
	if err := db.UpdateReviewPublishRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	reconcile("head-no-url")
	if got := latest["head-no-url"]; got.TargetURL != linked || got.State != repositoryMonitorStatusSuccess {
		t.Fatalf("a published review did not add its link: %+v", got)
	}
	settled := len(writes)
	reconcile("head-no-url")
	if len(writes) != settled {
		t.Fatalf("an unchanged link wrote again: %+v", writes[settled:])
	}
}

func TestRepositoryMonitorReadinessSharedHeadDoesNotFlapBetweenReviewLinks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, secret := repositoryMonitorInventoryTestObjects("shared-target")
	monitor.Spec.Review.Publish.Enabled = true
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	sha := "head-shared"
	var writes []repositoryMonitorCommitStatus
	latest := map[string]repositoryMonitorCommitStatus{}
	server := httptest.NewServer(repositoryMonitorTestWithoutHeldWorkflowRuns(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && (strings.HasSuffix(req.URL.Path, "/pulls/1") || strings.HasSuffix(req.URL.Path, "/pulls/2")):
			number := 1
			if strings.HasSuffix(req.URL.Path, "/pulls/2") {
				number = 2
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"number": number, "state": "open", "head": map[string]string{"sha": sha}, "base": map[string]string{"ref": "main"}})
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/check-runs"):
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":99,"name":"tests","status":"completed","conclusion":"success"}]}`))
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/status"):
			statuses := []repositoryMonitorCommitStatus{}
			if status, ok := latest[sha]; ok {
				statuses = append(statuses, status)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "pending", "total_count": len(statuses), "statuses": statuses})
		case req.Method == http.MethodPost && strings.Contains(req.URL.Path, "/statuses/"):
			var status repositoryMonitorCommitStatus
			if err := json.NewDecoder(req.Body).Decode(&status); err != nil {
				t.Error(err)
			}
			status.ID = int64(100 + len(writes))
			writes = append(writes, status)
			latest[sha] = status
			_ = json.NewEncoder(w).Encode(status)
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
			http.Error(w, "unexpected", 500)
		}
	}))
	defer server.Close()
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(secret).Build(), Store: db, GitHubAPIBaseURL: server.URL}
	peers := []repositoryMonitorPullRequest{
		{Number: 1, HeadSHA: sha, State: "open", BaseBranch: "main"},
		{Number: 2, HeadSHA: sha, State: "open", BaseBranch: "main"},
	}
	items := map[int64]*store.MonitorItem{}
	for _, number := range []int64{1, 2} {
		n := strconv.FormatInt(number, 10)
		id := "r-shared-" + n
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{
			ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Kind: repositoryMonitorPullRequestKind, Number: number, HeadSHA: sha,
			Verdict: repositoryMonitorReviewVerdictPassed, ValidationStatus: repositoryMonitorValidationStatusNotRun,
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.CreateReviewPublishRecord(ctx, &store.ReviewPublishRecord{
			ID: "publish-shared-" + n, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			ItemKind: repositoryMonitorPullRequestKind, ItemNumber: number, HeadSHA: sha,
			ReviewRecordID: id, Phase: repositoryMonitorPublishPhaseSucceeded, Event: repositoryMonitorPublishEventComment,
			GitHubReviewURL: "https://github.com/orka-agents/orka/pull/" + n + "#pullrequestreview-" + n,
		}); err != nil {
			t.Fatal(err)
		}
		item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: n, State: "open", Number: number, HeadSHA: sha, LastReviewID: id, LastReviewedHeadSHA: sha, LastVerdict: repositoryMonitorReviewVerdictPassed}
		if err := db.UpsertMonitorItem(ctx, item); err != nil {
			t.Fatal(err)
		}
		items[number] = item
	}
	pass := func() {
		t.Helper()
		for _, number := range []int64{1, 2} {
			pr := peers[number-1]
			if err := r.reconcileRepositoryMonitorReadiness(ctx, monitor, &pr, items[number], peers); err != nil {
				t.Fatalf("PR %d reconcile error = %v", number, err)
			}
		}
	}
	pass()
	settled := len(writes)
	pass()
	pass()
	if len(writes) != settled {
		t.Fatalf("shared head rewrote its status %d more times: %+v", len(writes)-settled, writes[settled:])
	}
	if latest[sha].TargetURL != "" || latest[sha].State != repositoryMonitorStatusSuccess {
		t.Fatalf("shared head status = %+v, want success without a single PR's review link", latest[sha])
	}
}
