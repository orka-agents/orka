package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

const (
	carryTestReviewedHead = "reviewed"
	carryTestMergedHead   = "merged"
	carryTestNextHead     = "next"
	carryTestOldBase      = "base-old"
	carryTestNewBase      = "base-new"
	carryTestSourceID     = "reviewed-record"
	carryTestSourceTask   = "reviewed-task"
	carryTestImage        = "registry.example/validate@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
)

func carryTestFile(name, status string, additions, deletions int, patch string) repositoryMonitorPullRequestFileResponse {
	return repositoryMonitorPullRequestFileResponse{Filename: name, Status: status, Additions: additions, Deletions: deletions, Patch: patch}
}

func carryTestReviewedFiles() []repositoryMonitorPullRequestFileResponse {
	return []repositoryMonitorPullRequestFileResponse{
		carryTestFile("pkg/a.go", "modified", 1, 1, "@@ -10,3 +10,3 @@ func A() {\n \tx := 1\n-\ty := 2\n+\ty := 3\n \treturn"),
		carryTestFile("pkg/b.go", "added", 2, 0, "@@ -0,0 +1,2 @@\n+package pkg\n+var B = 1"),
	}
}

type carryTestGitHub struct {
	mu            sync.Mutex
	head          string
	files         []repositoryMonitorPullRequestFileResponse
	compareStatus string
}

func (g *carryTestGitHub) set(head string, files []repositoryMonitorPullRequestFileResponse, compareStatus string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.head, g.files, g.compareStatus = head, files, compareStatus
}

func (g *carryTestGitHub) pullRequestJSON() string {
	return fmt.Sprintf(`{"number":7,"state":"open","title":"Change","user":{"login":"dev"},"base":{"ref":"main","sha":%q},"head":{"ref":"feature","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}`, carryTestNewBase, g.head)
}

func (g *carryTestGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if repositoryMonitorTestServesNoHeldWorkflowRuns(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/graphql":
		_, _ = w.Write([]byte(`{"data":{"repository":{"pullRequest":{"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}}`))
	case r.URL.Path == "/repos/orka-agents/orka/pulls":
		_, _ = w.Write([]byte("[" + g.pullRequestJSON() + "]"))
	case r.URL.Path == "/repos/orka-agents/orka/pulls/7":
		_, _ = w.Write([]byte(g.pullRequestJSON()))
	case r.URL.Path == "/repos/orka-agents/orka/compare/"+carryTestNewBase+"..."+g.head:
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ahead", "files": g.files})
	case strings.HasPrefix(r.URL.Path, "/repos/orka-agents/orka/compare/"):
		_ = json.NewEncoder(w).Encode(map[string]any{"status": g.compareStatus, "files": []repositoryMonitorPullRequestFileResponse{carryTestFile("from-main.go", "modified", 1, 1, "@@ -1 +1 @@\n-a\n+b")}})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"Not Found"}`))
	}
}

type carryTestFixture struct {
	t       *testing.T
	ctx     context.Context
	monitor *corev1alpha1.RepositoryMonitor
	r       *RepositoryMonitorReconciler
	db      *storageclient.Client
	github  *carryTestGitHub
}

func newCarryTestFixture(t *testing.T, name string, mutate func(*corev1alpha1.RepositoryMonitor)) *carryTestFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects(name)
	if mutate != nil {
		mutate(monitor)
	}
	github := &carryTestGitHub{}
	github.set(carryTestMergedHead, carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead)
	server := httptest.NewServer(http.HandlerFunc(github.serve))
	t.Cleanup(server.Close)
	db := setupControllerSQLiteStore(t)
	cl := withRepositoryMonitorTaskUIDs(fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1alpha1.RepositoryMonitor{}).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build())
	return &carryTestFixture{
		t:       t,
		ctx:     context.Background(),
		monitor: monitor,
		r:       &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL},
		db:      db,
		github:  github,
	}
}

func (f *carryTestFixture) store() *storageclient.Client {
	return f.db
}

func (f *carryTestFixture) seedSource(files []repositoryMonitorPullRequestFileResponse, mutate func(*repositoryMonitorReviewContext, *store.ReviewRecord)) {
	f.t.Helper()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: carryTestOldBase, HeadSHA: carryTestReviewedHead}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	record := &store.ReviewRecord{
		ID: carryTestSourceID, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7,
		HeadSHA: carryTestReviewedHead, TaskName: carryTestSourceTask, TaskNamespace: f.monitor.Namespace,
		Verdict: repositoryMonitorReviewVerdictPassed, Confidence: repositoryMonitorReviewConfidenceHigh, SecurityStatus: "clear",
		FindingsJSON: "[]", Summary: "The change is sound.", ValidationStatus: repositoryMonitorValidationStatusNotRun,
	}
	if mutate != nil {
		mutate(&reviewContext, record)
	}
	task := repositoryMonitorReviewIngestTestTask(carryTestSourceTask, f.monitor.Name, 7, carryTestReviewedHead)
	task.Namespace = f.monitor.Namespace
	task.Spec.Prompt = "review\n" + renderRepositoryMonitorReviewContext(reviewContext) + "\n"
	if err := f.r.Create(f.ctx, task); err != nil {
		f.t.Fatal(err)
	}
	if err := f.store().CreateReviewRecord(f.ctx, record); err != nil {
		f.t.Fatal(err)
	}
}

func (f *carryTestFixture) pr(head string) repositoryMonitorPullRequest {
	return repositoryMonitorPullRequest{Number: 7, State: repositoryMonitorItemStateOpen, BaseBranch: "main", BaseSHA: carryTestNewBase, HeadSHA: head, HeadBranch: "feature", HeadRepo: "orka-agents/orka", HeadRepoURL: canonicalWorkspaceRepositoryTestURL}
}

func (f *carryTestFixture) createOrCarry(run *store.MonitorRun) (string, bool, *store.ReviewRecord) {
	f.t.Helper()
	name, created, carried, err := f.r.createRepositoryMonitorReviewTaskOrCarry(f.ctx, f.monitor, run, "orka-agents", "orka", "token", f.pr(carryTestMergedHead), "", 0, nil, true)
	if err != nil {
		f.t.Fatalf("createRepositoryMonitorReviewTaskOrCarry() error = %v", err)
	}
	return name, created, carried
}

func (f *carryTestFixture) task(name string) *corev1alpha1.Task {
	f.t.Helper()
	var task corev1alpha1.Task
	if err := f.r.Get(f.ctx, types.NamespacedName{Namespace: f.monitor.Namespace, Name: name}, &task); err != nil {
		f.t.Fatal(err)
	}
	return &task
}

func shiftedReviewedFiles() []repositoryMonitorPullRequestFileResponse {
	files := carryTestReviewedFiles()
	files[0].Patch = strings.Replace(files[0].Patch, "@@ -10,3 +10,3 @@", "@@ -14,3 +14,3 @@", 1)
	return files
}

func TestRepositoryMonitorCarriesReviewToMergeOnlyHead(t *testing.T) {
	t.Parallel()
	f := newCarryTestFixture(t, "carry-merge", nil)
	f.seedSource(carryTestReviewedFiles(), nil)
	f.github.set(carryTestMergedHead, shiftedReviewedFiles(), repositoryMonitorGitHubCompareAhead)

	name, created, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
	if carried == nil || created || name != "" {
		t.Fatalf("merge-only head = task %q created %v carried %+v, want the review carried with no Task", name, created, carried)
	}
	if carried.HeadSHA != carryTestMergedHead || carried.Verdict != repositoryMonitorReviewVerdictPassed || carried.TaskName != "" ||
		carried.ValidationStatus != repositoryMonitorValidationStatusNotRun || !strings.Contains(carried.Summary, "carried this review forward from commit "+carryTestReviewedHead) {
		t.Fatalf("carried record = %+v", carried)
	}
	var tasks corev1alpha1.TaskList
	if err := f.r.List(f.ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	if len(tasks.Items) != 1 {
		t.Fatalf("tasks = %d, want only the source review Task", len(tasks.Items))
	}
	source, err := f.r.repositoryMonitorReviewCoverageRecord(f.ctx, f.monitor, carried)
	if err != nil || source == nil || source.ID != carryTestSourceID {
		t.Fatalf("coverage record = %+v err=%v, want the reviewed source", source, err)
	}
	if again, _, _ := f.createOrCarry(&store.MonitorRun{ID: "poll-2"}); again != "" {
		t.Fatalf("second pass on the carried head created Task %q", again)
	}

	f.github.set(carryTestNextHead, shiftedReviewedFiles(), repositoryMonitorGitHubCompareAhead)
	plan, err := f.r.planRepositoryMonitorReview(f.ctx, f.monitor, "orka-agents", "orka", "token", f.pr(carryTestNextHead), map[string]struct{}{"pkg/a.go": {}, "pkg/b.go": {}})
	if err != nil || plan.Mode != repositoryMonitorReviewModeIncremental || plan.baseID() != carried.ID {
		t.Fatalf("plan after a carried head = %+v err=%v, want an incremental review from the carried head", plan, err)
	}

	rounds, err := f.r.repositoryMonitorReviewRoundsFor(f.ctx, f.monitor, 7, carryTestNextHead)
	if err != nil || rounds.SincePass != 1 || !rounds.PassedEarlier {
		t.Fatalf("rounds = %+v err=%v, want the carried head not counted", rounds, err)
	}
}

func TestRepositoryMonitorCarryForwardFailsClosed(t *testing.T) {
	t.Parallel()
	changed := carryTestReviewedFiles()
	changed[0] = carryTestFile("pkg/a.go", "modified", 2, 1, "@@ -10,3 +10,4 @@ func A() {\n \tx := 1\n-\ty := 2\n+\ty := 3\n+\tz := 4\n \treturn")
	resolved := carryTestReviewedFiles()
	resolved[0].Patch = "@@ -10,3 +10,3 @@ func A() {\n \tx := 1\n-\ty := 5\n+\ty := 3\n \treturn"
	adjacent := carryTestReviewedFiles()
	adjacent[0].Patch = "@@ -10,3 +10,3 @@ func A() {\n \tx := 9\n-\ty := 2\n+\ty := 3\n \treturn"
	extraFile := append(carryTestReviewedFiles(), carryTestFile("pkg/c.go", "modified", 1, 1, "@@ -1 +1 @@\n-a\n+b"))
	noPatch := carryTestReviewedFiles()
	noPatch[1].Patch = ""
	hidden := shiftedReviewedFiles()
	hidden[0].Patch = strings.Replace(hidden[0].Patch, "+\ty := 3", "+\ty := 3\u202e", 1)
	moved := shiftedReviewedFiles()
	moved[0].Patch = strings.Replace(moved[0].Patch, "func A() {", "func Other() {", 1)
	sensitiveLedger, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{{ID: "f-sec", Priority: "P2", File: "pkg/a.go", Line: 12, Title: "Token", Status: repositoryMonitorFindingStatusOpen, SecuritySensitive: true, FirstHead: carryTestReviewedHead, FirstReview: carryTestSourceID}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name          string
		files         []repositoryMonitorPullRequestFileResponse
		compareStatus string
		run           *store.MonitorRun
		monitor       func(*corev1alpha1.RepositoryMonitor)
		source        func(*repositoryMonitorReviewContext, *store.ReviewRecord)
	}{
		{name: "the pull request's own patch changed", files: changed},
		{name: "a merge resolved a conflict in a pull request hunk", files: resolved},
		{name: "a merge changed a context line of a pull request hunk", files: adjacent},
		{name: "the merge added a file to the pull request's diff", files: extraFile},
		{name: "a patch is missing", files: noPatch},
		{name: "a patch differs only in characters the context strips", files: hidden},
		{name: "a hunk moved to another function", files: moved},
		{name: "an exhaustive pass is pending", monitor: func(monitor *corev1alpha1.RepositoryMonitor) {
			monitor.Spec.Review.Exhaustive = true
		}, source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
			record.FindingsJSON = `[{"id":"f-new","priority":"P1","file":"pkg/a.go","line":12,"title":"Bug","status":"open","firstHead":"` + carryTestReviewedHead + `","firstReview":"` + carryTestSourceID + `"}]`
		}},
		{name: "the head rewrote history", compareStatus: "diverged"},
		{name: "a security-sensitive review", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictSecuritySensitive
			record.SecurityStatus = repositoryMonitorReviewVerdictSecuritySensitive
		}},
		{name: "a passed review with a security-sensitive status", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.SecurityStatus = repositoryMonitorReviewVerdictSecuritySensitive
		}},
		{name: "an open security-sensitive finding", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
			record.FindingsJSON = sensitiveLedger
		}},
		{name: "a needs_human review", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictNeedsHuman
		}},
		{name: "a needs_changes verdict the ledger does not explain", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
		}},
		{name: "a review that did not see every change", source: func(reviewContext *repositoryMonitorReviewContext, _ *store.ReviewRecord) {
			reviewContext.Truncated.Files = true
		}},
		{name: "a review command", run: &store.MonitorRun{ID: "command", CommandEventID: "cmd-1"}},
		{name: "carry forward turned off", monitor: func(monitor *corev1alpha1.RepositoryMonitor) {
			monitor.Spec.Review.CarryForward = repositoryMonitorReviewCarryForwardNone
		}},
		{name: "a stale review TTL", monitor: func(monitor *corev1alpha1.RepositoryMonitor) {
			monitor.Spec.Review.StaleReviewTTL = &metav1.Duration{Duration: time.Hour}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCarryTestFixture(t, "carry-closed", tc.monitor)
			f.seedSource(carryTestReviewedFiles(), tc.source)
			files, status := shiftedReviewedFiles(), repositoryMonitorGitHubCompareAhead
			if tc.files != nil {
				files = tc.files
			}
			if tc.compareStatus != "" {
				status = tc.compareStatus
			}
			f.github.set(carryTestMergedHead, files, status)
			run := tc.run
			if run == nil {
				run = &store.MonitorRun{ID: "poll"}
			}
			name, created, carried := f.createOrCarry(run)
			if carried != nil || !created || name == "" {
				t.Fatalf("head = task %q created %v carried %+v, want a review Task", name, created, carried)
			}
			if mode := f.task(name).Annotations[repositoryMonitorAnnotationReviewMode]; mode == repositoryMonitorReviewModeCarriedForward {
				t.Fatalf("review Task mode = %q, want a review", mode)
			}
		})
	}
}

func TestRepositoryMonitorCarriedHeadStillRunsValidation(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-validate")
	if task.Annotations[repositoryMonitorAnnotationReviewMode] != repositoryMonitorReviewModeCarriedForward || task.Annotations[repositoryMonitorAnnotationReviewBase] != carryTestSourceID {
		t.Fatalf("validation Task annotations = %v", task.Annotations)
	}
	if !strings.Contains(task.Spec.Prompt, "Validate this exact pull request head. Do not review the code.") || strings.Contains(task.Spec.Prompt, repositoryMonitorReviewContextBeginMarker) {
		t.Fatalf("validation Task prompt:\n%s", task.Spec.Prompt)
	}
	if !slices.Contains(task.Spec.AgentRuntime.AllowedTools, tools.RunValidationToolName) {
		t.Fatalf("validation Task tools = %v, want run_validation", task.Spec.AgentRuntime.AllowedTools)
	}

	task.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	if err := f.store().SaveResult(f.ctx, task.Namespace, task.Name, repositoryMonitorReviewResultEnvelopeWith(t, 7, carryTestMergedHead, repositoryMonitorReviewVerdictPassed, func(payload map[string]any) {
		payload["findings"] = []map[string]any{}
	})); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: task.Name}
	if err := f.store().UpsertMonitorItem(f.ctx, item); err != nil {
		t.Fatal(err)
	}
	if handled, err := f.r.ingestCompletedRepositoryMonitorReviewTask(f.ctx, f.monitor, item, task); err != nil || !handled {
		t.Fatalf("ingest = (%v, %v)", handled, err)
	}
	record, err := f.store().GetReviewRecord(f.ctx, f.monitor.Namespace, repositoryMonitorReviewRecordID(task))
	if err != nil {
		t.Fatal(err)
	}
	if record.Verdict != repositoryMonitorReviewVerdictNeedsHuman || record.ValidationStatus != repositoryMonitorValidationStatusNotRun {
		t.Fatalf("carried head without validation = verdict %q validation %q, want needs_human", record.Verdict, record.ValidationStatus)
	}
	if sourceID, carried, err := f.r.repositoryMonitorCarriedReviewSourceID(f.ctx, f.monitor, record); err != nil || !carried || sourceID != carryTestSourceID {
		t.Fatalf("carry link = %q %v %v", sourceID, carried, err)
	}
}

func newCarryValidationFixture(t *testing.T, name string) (*carryTestFixture, *corev1alpha1.Task) {
	t.Helper()
	f := newCarryTestFixture(t, name, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Validation.Image = carryTestImage
	})
	f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
		record.ValidationImage = carryTestImage
		record.ValidationStatus = repositoryMonitorValidationStatusPassed
	})
	f.github.set(carryTestMergedHead, shiftedReviewedFiles(), repositoryMonitorGitHubCompareAhead)
	name, created, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
	if carried != nil || !created || name == "" {
		t.Fatalf("head with a validation image = task %q created %v carried %+v, want a validation Task", name, created, carried)
	}
	return f, f.task(name)
}

func TestRepositoryMonitorCarriedVerdictFollowsValidation(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-validated")
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
	plan, err := f.r.repositoryMonitorReviewPlanForTask(f.ctx, f.monitor, item, task)
	if err != nil || plan.Mode != repositoryMonitorReviewModeCarriedForward || plan.sourceID() != carryTestSourceID {
		t.Fatalf("plan for the validation Task = %+v err=%v", plan, err)
	}
	for status, want := range map[string]string{
		repositoryMonitorValidationStatusPassed: repositoryMonitorReviewVerdictPassed,
		repositoryMonitorValidationStatusFailed: repositoryMonitorReviewVerdictNeedsChanges,
	} {
		item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
		validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: status, Required: true}
		recordID := "validated-" + status
		if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, nil, validation, recordID); err != nil || !handled {
			t.Fatalf("ingest with validation %s = (%v, %v)", status, handled, err)
		}
		got, err := f.store().GetReviewRecord(f.ctx, f.monitor.Namespace, recordID)
		if err != nil || got.Verdict != want || got.ValidationStatus != status {
			t.Fatalf("validation %s record = %+v err=%v, want verdict %s", status, got, err, want)
		}
		if status == repositoryMonitorValidationStatusPassed && (item.LastReviewedHeadSHA != carryTestMergedHead || item.LastVerdict != repositoryMonitorReviewVerdictPassed) {
			t.Fatalf("item after passed validation = %+v, want the carried head reviewed and passed", item)
		}
	}
	for name, reported := range map[string]*repositoryMonitorReviewResult{
		repositoryMonitorReviewVerdictNeedsHuman:        {Verdict: repositoryMonitorReviewVerdictNeedsHuman},
		repositoryMonitorReviewVerdictSecuritySensitive: {Verdict: repositoryMonitorReviewVerdictPassed, Security: repositoryMonitorReviewSecurity{Status: repositoryMonitorReviewVerdictSecuritySensitive}},
	} {
		item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
		validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: repositoryMonitorValidationStatusPassed, Required: true}
		recordID := "reported-" + name
		if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, reported, validation, recordID); err != nil || !handled {
			t.Fatalf("ingest with reported %s = (%v, %v)", name, handled, err)
		}
		got, err := f.store().GetReviewRecord(f.ctx, f.monitor.Namespace, recordID)
		if err != nil || got.Verdict != name {
			t.Fatalf("reported %s record = %+v err=%v, want the stricter verdict", name, got, err)
		}
	}
}

func TestRepositoryMonitorInventoryCarriesMergeOnlyHeadWithoutReviewTask(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		files     []repositoryMonitorPullRequestFileResponse
		wantTasks int
	}{
		{name: "merge only", files: shiftedReviewedFiles()},
		{name: "own change", files: append(carryTestReviewedFiles(), carryTestFile("pkg/c.go", "added", 1, 0, "@@ -0,0 +1 @@\n+package pkg")), wantTasks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newCarryTestFixture(t, "carry-inventory", nil)
			f.seedSource(carryTestReviewedFiles(), nil)
			f.github.set(carryTestMergedHead, tc.files, repositoryMonitorGitHubCompareAhead)
			if _, created, _, err := f.r.processPullRequestInventoryRun(f.ctx, f.monitor, &store.MonitorRun{ID: "poll", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || created != tc.wantTasks {
				t.Fatalf("created = %d err=%v, want %d review Tasks", created, err, tc.wantTasks)
			}
			item, err := f.store().GetMonitorItem(f.ctx, f.monitor.Namespace, f.monitor.Name, repositoryMonitorPullRequestKind, "7")
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantTasks == 0 && (item.LastVerdict != repositoryMonitorReviewVerdictPassed || item.LastReviewedHeadSHA != carryTestMergedHead) {
				t.Fatalf("item = %+v, want the merged head carried as passed", item)
			}
			if tc.wantTasks == 1 && item.LastVerdict != repositoryMonitorRunPhaseQueued {
				t.Fatalf("item = %+v, want a queued review", item)
			}
		})
	}
}

func TestRepositoryMonitorReviewContextsPatchEquivalent(t *testing.T) {
	t.Parallel()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: carryTestOldBase, HeadSHA: carryTestReviewedHead}
	reviewed := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, carryTestReviewedFiles())
	pr.HeadSHA, pr.BaseSHA = carryTestMergedHead, carryTestNewBase
	if !repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, shiftedReviewedFiles())) {
		t.Fatal("patches that differ only in hunk line numbers are not equivalent")
	}
	reordered := shiftedReviewedFiles()
	slices.Reverse(reordered)
	if !repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, reordered)) {
		t.Fatal("file order changed equivalence")
	}
	renamed := shiftedReviewedFiles()
	renamed[1].PreviousFilename = "pkg/old.go"
	if repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, renamed)) {
		t.Fatal("a renamed file is equivalent")
	}
	if repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, nil)) {
		t.Fatal("an empty diff is equivalent")
	}
}
