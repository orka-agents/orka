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
	prOnly        bool
	compareFiles  []repositoryMonitorPullRequestFileResponse
	baseFiles     []repositoryMonitorPullRequestFileResponse
	baseRewritten bool
	requesters    *repositoryMonitorRequestersGitHub
}

func (g *carryTestGitHub) set(head string, files []repositoryMonitorPullRequestFileResponse, compareStatus string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.head, g.files, g.compareStatus = head, files, compareStatus
}

func (g *carryTestGitHub) pullRequestJSON() string {
	labels := `[]`
	if g.requesters != nil {
		labels = `[{"name":"orka:review"}]`
	}
	return fmt.Sprintf(`{"number":7,"state":"open","title":"Change","user":{"login":"dev"},"base":{"ref":"main","sha":%q},"head":{"ref":"feature","sha":%q,"repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":%s}`, carryTestNewBase, g.head, labels)
}

func (g *carryTestGitHub) serve(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if repositoryMonitorTestServesNoHeldWorkflowRuns(w, r) {
		return
	}
	if g.requesters != nil && g.requesters.serve(w, r) {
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
	case g.baseFiles != nil && r.URL.Path == "/repos/orka-agents/orka/compare/"+carryTestReviewedHead+"..."+carryTestNewBase:
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "diverged", "files": g.baseFiles})
	case g.baseRewritten && r.URL.Path == "/repos/orka-agents/orka/compare/"+carryTestOldBase+"..."+carryTestNewBase:
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "diverged", "files": []repositoryMonitorPullRequestFileResponse{}})
	case strings.HasPrefix(r.URL.Path, "/repos/orka-agents/orka/compare/"):
		parents := []map[string]string{{"sha": carryTestReviewedHead}}
		if !g.prOnly {
			parents = append(parents, map[string]string{"sha": carryTestNewBase})
		}
		compareFiles := []repositoryMonitorPullRequestFileResponse{carryTestFile("from-main.go", "modified", 1, 1, "@@ -1 +1 @@\n-a\n+b")}
		if g.compareFiles != nil {
			compareFiles = g.compareFiles
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":  g.compareStatus,
			"files":   compareFiles,
			"commits": []map[string]any{{"sha": g.head, "parents": parents}},
		})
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
	name, created, carried, err := f.r.createRepositoryMonitorReviewTaskOrCarry(f.ctx, f.monitor, run, "orka-agents", "orka", "token", f.pr(carryTestMergedHead), "", "", 0, nil, true)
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
	f.github.set(carryTestMergedHead, carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead)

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
		prOnly        bool
		compareFiles  []repositoryMonitorPullRequestFileResponse
		baseFiles     []repositoryMonitorPullRequestFileResponse
		baseRewritten bool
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
		{name: "a PR-only descendant relocates an otherwise identical hunk", files: shiftedReviewedFiles(), prOnly: true},
		{name: "the head does not merge the base", prOnly: true},
		{name: "the base changed a pull request file the merge kept unchanged", baseFiles: []repositoryMonitorPullRequestFileResponse{
			carryTestFile("from-main.go", "modified", 1, 1, "@@ -1 +1 @@\n-a\n+b"), carryTestFile("pkg/a.go", "changed", 0, 0, ""),
		}},
		{name: "the base branch was rewritten since the review", baseRewritten: true},
		{name: "a merge relocates an identical hunk inside a pull request file", compareFiles: []repositoryMonitorPullRequestFileResponse{
			carryTestFile("pkg/a.go", "modified", 2, 2, "@@ -10,3 +10,3 @@ func A() {\n \tx := 1\n-\ty := 3\n+\ty := 2\n \treturn\n@@ -20,3 +20,3 @@ func A() {\n \tx := 1\n-\ty := 2\n+\ty := 3\n \treturn"),
		}},
		{name: "a source publication is pending", monitor: func(monitor *corev1alpha1.RepositoryMonitor) {
			monitor.Spec.Review.Publish.Enabled = true
		}},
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
		{name: "a passed review with a needs_human security status", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.SecurityStatus = repositoryMonitorReviewVerdictNeedsHuman
		}},
		{name: "a finding path changed in the merge", source: func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
			record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
			record.FindingsJSON = `[{"id":"f-new","priority":"P1","file":"from-main.go","line":1,"title":"Bug","status":"open","firstHead":"` + carryTestReviewedHead + `","firstReview":"` + carryTestSourceID + `"}]`
		}},
		{name: "a legacy review has no raw patch provenance", source: func(reviewContext *repositoryMonitorReviewContext, _ *store.ReviewRecord) {
			reviewContext.RawPatches = false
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
			files, status := carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead
			if tc.files != nil {
				files = tc.files
			}
			if tc.compareStatus != "" {
				status = tc.compareStatus
			}
			f.github.set(carryTestMergedHead, files, status)
			f.github.mu.Lock()
			f.github.prOnly = tc.prOnly
			f.github.compareFiles = tc.compareFiles
			f.github.baseFiles = tc.baseFiles
			f.github.baseRewritten = tc.baseRewritten
			f.github.mu.Unlock()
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

func TestRepositoryMonitorSupersededCarryIsNotRecovered(t *testing.T) {
	t.Parallel()
	for _, supersedingHead := range []string{carryTestMergedHead, carryTestNextHead} {
		t.Run(supersedingHead, func(t *testing.T) {
			t.Parallel()
			f := newCarryTestFixture(t, "carry-superseded", nil)
			f.seedSource(carryTestReviewedFiles(), nil)
			_, _, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
			if carried == nil {
				t.Fatal("expected an initial carry")
			}
			for index, verdict := range []string{repositoryMonitorReviewVerdictSecuritySensitive, repositoryMonitorReviewVerdictFailed} {
				newer := &store.ReviewRecord{ID: verdict, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
					Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: supersedingHead, Verdict: verdict,
					CreatedAt: carried.CreatedAt.Add(time.Duration(index+1) * time.Second)}
				if err := f.store().CreateReviewRecord(f.ctx, newer); err != nil {
					t.Fatal(err)
				}
			}
			if name, created, carried := f.createOrCarry(&store.MonitorRun{ID: "retry"}); name == "" || !created || carried != nil {
				t.Fatalf("got task %q, created %v, carried %v; want a fresh review Task", name, created, carried)
			}
		})
	}
}

func TestRepositoryMonitorTasklessCarryPreservesReviewRequestBaseline(t *testing.T) {
	t.Parallel()
	f := newCarryTestFixture(t, "carry-watermark", nil)
	f.seedSource(carryTestReviewedFiles(), nil)
	task := f.task(carryTestSourceTask)
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	task.CreationTimestamp = metav1.NewTime(start)
	task.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation] = "10"
	if err := f.r.Update(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	_, _, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
	if carried == nil {
		t.Fatal("expected a taskless carry")
	}
	if err := f.r.Delete(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	pr := f.pr(carryTestMergedHead)
	item := &store.MonitorItem{LastReviewID: carried.ID}
	for _, test := range []struct {
		at    time.Time
		id    int64
		fresh bool
	}{
		{start, 10, false},
		{start, 11, true},
		{start.Add(time.Minute), 12, true},
	} {
		decision := repositoryMonitorReviewRequestDecision{gated: true, admitted: true, requestedBy: repositoryMonitorLabelRequest{id: test.id, at: test.at}}
		fresh, _, err := f.r.repositoryMonitorReviewRequestState(f.ctx, f.monitor, pr, item, decision)
		if err != nil || fresh != test.fresh {
			t.Fatalf("request %d freshness = (%v, %v), want %v", test.id, fresh, err, test.fresh)
		}
	}
}

func TestRepositoryMonitorCarryDoesNotReplaceRequestedReviewRetry(t *testing.T) {
	t.Parallel()
	for _, trigger := range []string{"open", "onPush"} {
		t.Run(trigger, func(t *testing.T) {
			t.Parallel()
			f := newCarryTestFixture(t, "carry-retry", func(monitor *corev1alpha1.RepositoryMonitor) {
				monitor.Spec.Review.Trigger = trigger
				monitor.Spec.Targets.PullRequests.IncludeLabels = []string{"orka:review"}
				monitor.Spec.Review.Requesters = &corev1alpha1.RepositoryMonitorReviewRequestersSpec{CodeOwners: repositoryMonitorCodeOwnersRepository}
			})
			now := time.Now()
			labelledAt := now.Add(-30 * time.Minute).Truncate(time.Second)
			f.github.mu.Lock()
			f.github.requesters = (&repositoryMonitorRequestersGitHub{
				codeOwners: repositoryMonitorRequestersOwners("* @maintainer\n"), collaborators: map[string]string{"maintainer": "write"},
			}).labeled("maintainer", labelledAt)
			f.github.mu.Unlock()
			f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
				record.CreatedAt = now.Add(-time.Hour)
			})
			pr := f.pr(carryTestMergedHead)
			request := repositoryMonitorLabelRequest{id: 1, at: labelledAt, actor: "maintainer", label: "orka:review"}
			if err := f.r.resetRepositoryMonitorReviewFailures(f.ctx, f.monitor, "requested", pr, request, "requested-task", now.Add(-20*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if err := f.r.consumeRepositoryMonitorReviewRequest(f.ctx, f.monitor, "requested", pr, request); err != nil {
				t.Fatal(err)
			}
			if err := f.store().CreateReviewRecord(f.ctx, &store.ReviewRecord{ID: "failed", MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
				Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: pr.HeadSHA, Verdict: repositoryMonitorReviewVerdictFailed, CreatedAt: now.Add(-10 * time.Minute)}); err != nil {
				t.Fatal(err)
			}
			if _, created, _, err := f.r.processPullRequestInventoryRun(f.ctx, f.monitor, repositoryMonitorRequestersPollRun("retry"), "orka-agents", "orka"); err != nil || created != 1 {
				t.Fatalf("created %d with error %v, want a real review retry", created, err)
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
	return carryValidationFixtureWithSource(t, name, nil)
}

func carryValidationFixtureWithSource(t *testing.T, name string, seed func(*store.ReviewRecord)) (*carryTestFixture, *corev1alpha1.Task) {
	t.Helper()
	f := newCarryTestFixture(t, name, func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Validation.Image = carryTestImage
	})
	f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
		record.ValidationImage = carryTestImage
		record.ValidationStatus = repositoryMonitorValidationStatusPassed
		if seed != nil {
			seed(record)
		}
	})
	f.github.set(carryTestMergedHead, carryTestReviewedFiles(), repositoryMonitorGitHubCompareAhead)
	name, created, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
	if carried != nil || !created || name == "" {
		t.Fatalf("head with a validation image = task %q created %v carried %+v, want a validation Task", name, created, carried)
	}
	return f, f.task(name)
}

func TestRepositoryMonitorCarriedReviewNormalizesEmptyEscalation(t *testing.T) {
	t.Parallel()
	fixture, task := newCarryValidationFixture(t, "carry-normalizes")
	item := &store.MonitorItem{MonitorNamespace: fixture.monitor.Namespace, MonitorName: fixture.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
	plan, err := fixture.r.repositoryMonitorReviewPlanForTask(fixture.ctx, fixture.monitor, item, task)
	if err != nil || plan.Mode != repositoryMonitorReviewModeCarriedForward {
		t.Fatalf("plan = %+v, err = %v; want carried plan", plan, err)
	}
	reported := &repositoryMonitorReviewResult{
		Verdict: repositoryMonitorReviewVerdictNeedsHuman, Summary: "Generic reviewer summary.", ReviewerConcern: " \t",
		Findings: []repositoryMonitorReviewFinding{{Priority: "P1", Title: "Ignore newly reported findings"}},
	}
	wantEvents := map[string]string{}
	for _, tc := range []struct{ status, want string }{
		{repositoryMonitorValidationStatusPassed, repositoryMonitorReviewVerdictPassed},
		{repositoryMonitorValidationStatusFailed, repositoryMonitorReviewVerdictNeedsChanges},
		{repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictNeedsHuman},
	} {
		attempt := task.DeepCopy()
		attempt.Name += "-" + tc.status
		recordID := repositoryMonitorReviewRecordID(attempt)
		validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: tc.status, Required: true, CommandFailed: tc.status == repositoryMonitorValidationStatusFailed}
		if handled, err := fixture.r.ingestCarriedRepositoryMonitorReview(fixture.ctx, fixture.monitor, item, attempt, plan, reported, validation, recordID); err != nil || !handled {
			t.Fatalf("ingest with %s validation = (%v, %v)", tc.status, handled, err)
		}
		got, err := fixture.store().GetReviewRecord(fixture.ctx, fixture.monitor.Namespace, recordID)
		if err != nil || got.Verdict != tc.want || item.LastVerdict != tc.want || got.FindingsJSON != "[]" {
			t.Fatalf("validation %s record = %+v, item verdict = %q, err = %v; want %q with no new findings", tc.status, got, item.LastVerdict, err, tc.want)
		}

		wantEvents[recordID] = repositoryMonitorReviewVerdictPassed
	}
	legacy := task.DeepCopy()
	legacy.Spec.Prompt = strings.TrimPrefix(legacy.Spec.Prompt, repositoryMonitorReviewerConcernContract)
	legacy.Name += "-legacy"
	validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: repositoryMonitorValidationStatusPassed, Required: true}
	if handled, err := fixture.r.ingestCarriedRepositoryMonitorReview(fixture.ctx, fixture.monitor, item, legacy, plan, reported, validation, repositoryMonitorReviewRecordID(legacy)); err != nil || !handled || item.LastVerdict != repositoryMonitorReviewVerdictNeedsHuman {
		t.Fatalf("legacy carried review handled=%v verdict=%s err=%v", handled, item.LastVerdict, err)
	}
	requireRepositoryMonitorCoercions(t, fixture.ctx, fixture.r, fixture.monitor, wantEvents)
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
		validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: status, Required: true, CommandFailed: status == repositoryMonitorValidationStatusFailed}
		recordID := "validated-" + status
		if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, nil, validation, recordID); err != nil || !handled {
			t.Fatalf("ingest with validation %s = (%v, %v)", status, handled, err)
		}
		got, err := f.store().GetReviewRecord(f.ctx, f.monitor.Namespace, recordID)
		if err != nil || got.Verdict != want || got.ValidationStatus != status || got.Repairable != validation.CommandFailed {
			t.Fatalf("validation %s record = %+v err=%v, want verdict %s", status, got, err, want)
		}
		if status == repositoryMonitorValidationStatusPassed && (item.LastReviewedHeadSHA != carryTestMergedHead || item.LastVerdict != repositoryMonitorReviewVerdictPassed) {
			t.Fatalf("item after passed validation = %+v, want the carried head reviewed and passed", item)
		}
	}
	for name, reported := range map[string]*repositoryMonitorReviewResult{
		repositoryMonitorReviewVerdictNeedsHuman:        {Verdict: repositoryMonitorReviewVerdictNeedsHuman, ReviewerConcern: "A maintainer must confirm the intended compatibility contract."},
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

func TestRepositoryMonitorCarriedNeedsChangesRequiresValidation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		status     string
		verdict    string
		repairable bool
	}{
		{"environment failure", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictNeedsChanges, true},
		{"unavailable", repositoryMonitorValidationStatusUnavailable, repositoryMonitorReviewVerdictNeedsChanges, true},
		{"non-repairable", repositoryMonitorValidationStatusUnavailable, repositoryMonitorReviewVerdictNeedsChanges, false},
		{"security-sensitive", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictSecuritySensitive, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f, task := carryValidationFixtureWithSource(t, "carry-blocking", func(record *store.ReviewRecord) {
				record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
				record.Repairable = test.repairable || test.verdict == repositoryMonitorReviewVerdictSecuritySensitive
				record.FindingsJSON = `[{"id":"f-new","priority":"P1","file":"pkg/a.go","line":12,"title":"Bug","status":"open","firstHead":"` + carryTestReviewedHead + `","firstReview":"` + carryTestSourceID + `"}]`
				record.Summary = "Blocking finding remains open."
			})
			item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
			plan, err := f.r.repositoryMonitorReviewPlanForTask(f.ctx, f.monitor, item, task)
			if err != nil || plan.Mode != repositoryMonitorReviewModeCarriedForward {
				t.Fatalf("plan = %+v err=%v, want carried review", plan, err)
			}
			var reported *repositoryMonitorReviewResult
			if test.verdict == repositoryMonitorReviewVerdictSecuritySensitive {
				reported = &repositoryMonitorReviewResult{Verdict: repositoryMonitorReviewVerdictSecuritySensitive}
			}
			validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: test.status, Required: true, Evidence: "Validation could not run."}
			recordID := "blocking-" + repositoryMonitorShortHash(test.name)
			if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, reported, validation, recordID); err != nil || !handled {
				t.Fatalf("ingest = (%v, %v)", handled, err)
			}
			assertRepositoryMonitorBlockingValidationRecord(t, f.r, f.monitor, item, test.verdict, test.repairable, test.status, validation.Evidence)
		})
	}
	f, task := newCarryValidationFixture(t, "carry-validation-missing")
	f.monitor.Spec.Review.BlockingPriority = "P1"
	base := &store.ReviewRecord{Verdict: repositoryMonitorReviewVerdictNeedsChanges, Repairable: true}
	plan := repositoryMonitorReviewPlan{Base: base, Source: base}
	for _, status := range []string{repositoryMonitorValidationStatusNotRun, repositoryMonitorValidationStatusRefused, repositoryMonitorValidationStatusUnavailable, repositoryMonitorValidationStatusEnvFailed, repositoryMonitorValidationStatusFailed} {
		validation := repositoryMonitorValidationResult{Status: status, Required: true}
		verdict, repairable, _, err := f.r.repositoryMonitorCarriedValidationVerdict(f.ctx, f.monitor, 7, task, carryTestMergedHead, validation, plan)
		if err != nil || verdict != repositoryMonitorReviewVerdictNeedsHuman || repairable {
			t.Fatalf("%s produced verdict %q, repairable %v, err %v", status, verdict, repairable, err)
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
		{name: "merge only", files: carryTestReviewedFiles()},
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
	if repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, shiftedReviewedFiles())) {
		t.Fatal("patches with different hunk coordinates carry without location proof")
	}
	reordered := carryTestReviewedFiles()
	slices.Reverse(reordered)
	if !repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, reordered)) {
		t.Fatal("file order changed equivalence")
	}
	renamed := carryTestReviewedFiles()
	renamed[1].PreviousFilename = "pkg/old.go"
	if repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, renamed)) {
		t.Fatal("a renamed file is equivalent")
	}
	if repositoryMonitorReviewContextsPatchEquivalent(reviewed, repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, nil)) {
		t.Fatal("an empty diff is equivalent")
	}
}

func TestRepositoryMonitorReviewCarryRejectsIncompleteOrSanitizedPatches(t *testing.T) {
	t.Parallel()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: carryTestOldBase, HeadSHA: carryTestReviewedHead}
	contextFor := func(files []repositoryMonitorPullRequestFileResponse) repositoryMonitorReviewContext {
		return repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	}
	truncated := carryTestReviewedFiles()
	truncated[0].Patch = strings.TrimSuffix(truncated[0].Patch, "\n \treturn")
	partial := contextFor(truncated)
	if !partial.Truncated.Files || repositoryMonitorReviewContextsPatchEquivalent(partial, partial) {
		t.Fatal("two patches missing trailing hunk context cannot be carried")
	}
	changed := carryTestReviewedFiles()
	changed[0].Patch = strings.Replace(changed[0].Patch, "+\ty := 3", "+\ty := \u200d3", 1)
	reviewed, ok := repositoryMonitorReviewPromptContext("review\n" + renderRepositoryMonitorReviewContext(contextFor(changed)) + "\n")
	current := contextFor(carryTestReviewedFiles())
	if !ok || reviewed.Files[0].Patch != current.Files[0].Patch || repositoryMonitorReviewContextsPatchEquivalent(reviewed, current) {
		t.Fatal("sanitized source patch must not match an identical-looking raw patch")
	}
}

func TestRepositoryMonitorCarriedValidationKeepsEnvironmentFailureMarker(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-env-failed")
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
	plan, err := f.r.repositoryMonitorReviewPlanForTask(f.ctx, f.monitor, item, task)
	if err != nil || plan.Mode != repositoryMonitorReviewModeCarriedForward {
		t.Fatalf("plan = %+v err=%v", plan, err)
	}
	validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: repositoryMonitorValidationStatusEnvFailed, Required: true}
	if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, nil, validation, "env-failed"); err != nil || !handled {
		t.Fatalf("ingest = (%v, %v)", handled, err)
	}
	item.LastReviewID = "env-failed"
	envFailed, err := f.r.repositoryMonitorReviewValidationEnvironmentFailed(f.ctx, f.monitor, item, carryTestMergedHead)
	if err != nil || !envFailed {
		t.Fatalf("environment failure detected = %v err=%v, want the validation image flagged", envFailed, err)
	}
}

func TestRepositoryMonitorValidationCarryUsesSourceReviewStart(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-validation-start")
	source := f.task(carryTestSourceTask)
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	source.CreationTimestamp = metav1.NewTime(start)
	source.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation] = "10"
	if err := f.r.Update(f.ctx, source); err != nil {
		t.Fatal(err)
	}
	task.CreationTimestamp = metav1.NewTime(start.Add(30 * time.Minute))
	if err := f.r.Update(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	got, watermark, err := f.r.repositoryMonitorLastReviewStart(f.ctx, f.monitor, 7, &store.MonitorItem{LastReviewID: task.Name})
	if err != nil || !got.Equal(start) || watermark != 10 {
		t.Fatalf("last review start = (%v, %d, %v), want the source review start %v and watermark 10", got, watermark, err, start)
	}
}

func TestRepositoryMonitorFailedReviewRetryDoesNotCarry(t *testing.T) {
	t.Parallel()
	f := newCarryTestFixture(t, "carry-failed-retry", func(monitor *corev1alpha1.RepositoryMonitor) {
		monitor.Spec.Review.Trigger = "onPush"
	})
	now := time.Now()
	f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
		record.CreatedAt = now.Add(-time.Hour)
	})
	pr := f.pr(carryTestMergedHead)
	if err := f.store().CreateReviewRecord(f.ctx, &store.ReviewRecord{ID: "failed", MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: pr.HeadSHA, Verdict: repositoryMonitorReviewVerdictFailed, CreatedAt: now.Add(-10 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, created, _, err := f.r.processPullRequestInventoryRun(f.ctx, f.monitor, &store.MonitorRun{ID: "retry", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || created != 1 {
		t.Fatalf("created %d with error %v, want a real review retry", created, err)
	}
}

func TestRepositoryMonitorCarryRequiresSourcePublication(t *testing.T) {
	t.Parallel()
	ledger := `[{"id":"f-new","priority":"P1","file":"pkg/a.go","line":12,"title":"Bug","status":"open","firstHead":"` + carryTestReviewedHead + `","firstReview":"` + carryTestSourceID + `"}]`
	for _, phase := range []string{repositoryMonitorPublishPhaseSkipped, repositoryMonitorPublishPhaseSucceeded} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			f := newCarryTestFixture(t, "carry-publish", func(monitor *corev1alpha1.RepositoryMonitor) {
				monitor.Spec.Review.Publish.Enabled = true
			})
			f.seedSource(carryTestReviewedFiles(), func(_ *repositoryMonitorReviewContext, record *store.ReviewRecord) {
				record.Verdict = repositoryMonitorReviewVerdictNeedsChanges
				record.Repairable = true
				record.FindingsJSON = ledger
			})
			publish := &store.ReviewPublishRecord{ID: "publish-" + phase, MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name,
				ItemKind: repositoryMonitorPullRequestKind, ItemNumber: 7, HeadSHA: carryTestReviewedHead, ReviewTaskName: carryTestSourceTask,
				ReviewRecordID: carryTestSourceID, Phase: phase}
			if phase == repositoryMonitorPublishPhaseSkipped {
				publish.SkipReason = repositoryMonitorPublishSkipHeadSHAChanged
			}
			if err := f.store().CreateReviewPublishRecord(f.ctx, publish); err != nil {
				t.Fatal(err)
			}
			_, carried, err := f.r.planRepositoryMonitorCarryForward(f.ctx, f.monitor, "orka-agents", "orka", "token", f.pr(carryTestMergedHead), repositoryMonitorReviewContextFromFiles("orka-agents", "orka", f.pr(carryTestMergedHead), carryTestReviewedFiles()))
			if err != nil || carried != (phase == repositoryMonitorPublishPhaseSucceeded) {
				t.Fatalf("carry with source publication %s = %v err=%v", phase, carried, err)
			}
		})
	}
}

func TestRepositoryMonitorCarriedNeedsChangesKeepsRepairability(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-keeps-repairable")
	for _, base := range []*store.ReviewRecord{
		{Verdict: repositoryMonitorReviewVerdictNeedsChanges, Repairable: false},
		{Verdict: repositoryMonitorReviewVerdictPassed},
	} {
		plan := repositoryMonitorReviewPlan{Base: base, Source: base}
		validation := repositoryMonitorValidationResult{Status: repositoryMonitorValidationStatusFailed, Required: true, CommandFailed: true}
		verdict, repairable, _, err := f.r.repositoryMonitorCarriedValidationVerdict(f.ctx, f.monitor, 7, task, carryTestMergedHead, validation, plan)
		want := base.Verdict == repositoryMonitorReviewVerdictPassed
		if err != nil || verdict != repositoryMonitorReviewVerdictNeedsChanges || repairable != want {
			t.Fatalf("base %s = verdict %q repairable %v err %v, want needs_changes repairable %v", base.Verdict, verdict, repairable, err, want)
		}
	}
}

func TestRepositoryMonitorCompletedValidationCarryKeepsSavedReviewStart(t *testing.T) {
	t.Parallel()
	f, task := newCarryValidationFixture(t, "carry-saved-start")
	source := f.task(carryTestSourceTask)
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	source.CreationTimestamp = metav1.NewTime(start)
	source.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation] = "10"
	if err := f.r.Update(f.ctx, source); err != nil {
		t.Fatal(err)
	}
	task.CreationTimestamp = metav1.NewTime(start.Add(30 * time.Minute))
	if err := f.r.Update(f.ctx, task); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: f.monitor.Namespace, MonitorName: f.monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "7", Number: 7, State: repositoryMonitorItemStateOpen, HeadSHA: carryTestMergedHead, BaseBranch: "main"}
	plan, err := f.r.repositoryMonitorReviewPlanForTask(f.ctx, f.monitor, item, task)
	if err != nil {
		t.Fatal(err)
	}
	validation := repositoryMonitorValidationResult{Image: carryTestImage, Status: repositoryMonitorValidationStatusPassed, Required: true}
	if handled, err := f.r.ingestCarriedRepositoryMonitorReview(f.ctx, f.monitor, item, task, plan, nil, validation, "validated"); err != nil || !handled {
		t.Fatalf("ingest = (%v, %v)", handled, err)
	}
	if err := f.r.Delete(f.ctx, source); err != nil {
		t.Fatal(err)
	}
	got, watermark, err := f.r.repositoryMonitorLastReviewStart(f.ctx, f.monitor, 7, &store.MonitorItem{LastReviewID: task.Name})
	if err != nil || !got.Equal(start) || watermark != 10 {
		t.Fatalf("last review start = (%v, %d, %v), want the saved source start %v and watermark 10", got, watermark, err, start)
	}
}

func TestRepositoryMonitorCarryAfterDeltaOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []string{"match", "changed", "sanitized", "invalid", "deleted"} {
		t.Run(tc, func(t *testing.T) {
			f := newCarryTestFixture(t, "delta-"+tc, nil)
			f.seedSource(carryTestReviewedFiles(), func(c *repositoryMonitorReviewContext, _ *store.ReviewRecord) {
				*c = repositoryMonitorReviewContextDeltaOnly(*c, repositoryMonitorReviewContext{Files: c.Files[:1]})
				if c.Files[1].PatchOmitted != repositoryMonitorReviewContextPatchIncremental {
					t.Fatal("fixture did not omit the unchanged patch")
				}
				switch tc {
				case "sanitized":
					c.RawPatches = false
				case "invalid":
					c.Files[1].PatchSHA256 = ""
				case "deleted":
					c.Files[1].Deletions = 1
				}
			})
			files := carryTestReviewedFiles()
			if tc == "changed" {
				files[1].Patch = strings.Replace(files[1].Patch, "B = 1", "B = 2", 1)
			}
			f.github.set(carryTestMergedHead, files, repositoryMonitorGitHubCompareAhead)
			name, created, carried := f.createOrCarry(&store.MonitorRun{ID: "poll"})
			if tc == "match" {
				if carried == nil || created || name != "" {
					t.Fatal("unchanged raw patches should carry without a new review Task")
				}
			} else if carried != nil || !created || name == "" {
				t.Fatal("unproven coverage must start a new review")
			}
		})
	}
}
