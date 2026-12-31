package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func ledgerFinding(id, priority, file string, line int64, title string) repositoryMonitorReviewFinding {
	return repositoryMonitorReviewFinding{ID: id, Priority: priority, File: file, Line: line, Title: title, Status: repositoryMonitorFindingStatusOpen, FirstHead: "old", FirstReview: "review-old"}
}

func TestRepositoryMonitorMergeFindingLedger(t *testing.T) {
	t.Parallel()
	base := &store.ReviewRecord{ID: "review-old", HeadSHA: "old"}
	previous := []repositoryMonitorReviewFinding{
		ledgerFinding("f-fixed", "P1", "a.go", 10, "Nil dereference"),
		ledgerFinding("f-open", "P2", "b.go", 20, "Missing error check"),
		{ID: "f-history", Priority: "P1", File: "c.go", Line: 5, Title: "Old bug", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "older"},
	}
	review := &repositoryMonitorReviewResult{
		PreviousFindings: []repositoryMonitorReviewPreviousFinding{{ID: "f-fixed", Status: "fixed"}, {ID: "f-open", Status: "open"}, {ID: "f-unknown", Status: "fixed"}},
		Findings: []repositoryMonitorReviewFinding{
			{Priority: "P2", File: "b.go", Line: 31, Title: "Missing error-check!", ID: "f-forged", Status: repositoryMonitorFindingStatusFixed},
			{Priority: "P1", File: "./d.go", Line: 7, Title: "Race", OutsideChanges: true},
			{Priority: "P2", File: "e.go", Line: 99, Title: "Unrelated nit"},
		},
	}
	changed := repositoryMonitorChangedLines{"d.go": {{1, 30}}, "e.go": {{1, 10}}}

	t.Run("incremental", func(t *testing.T) {
		ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: previous, listedIDs: map[string]bool{"f-fixed": true, "f-open": true}}, review, "new", "review-new", changed)
		byTitle := map[string]repositoryMonitorReviewFinding{}
		for _, finding := range ledger {
			byTitle[finding.Title] = finding
		}
		if len(ledger) != 5 {
			t.Fatalf("ledger = %+v, want 3 earlier and 2 new findings (the repeat dropped)", ledger)
		}
		if got := byTitle["Nil dereference"]; got.Status != repositoryMonitorFindingStatusFixed || got.ResolvedHead != "new" {
			t.Fatalf("fixed finding = %+v", got)
		}
		if got := byTitle["Missing error check"]; got.Status != repositoryMonitorFindingStatusOpen || got.ResolvedHead != "" {
			t.Fatalf("still-open finding = %+v", got)
		}
		if got := byTitle["Old bug"]; got.ResolvedHead != "older" {
			t.Fatalf("history changed: %+v", got)
		}
		if _, ok := byTitle["Missing error-check!"]; ok {
			t.Fatal("a restatement of an open finding was recorded again")
		}
		race := byTitle["Race"]
		if race.ID == "" || race.ID == "f-forged" || race.Status != repositoryMonitorFindingStatusOpen || race.FirstHead != "new" || race.FirstReview != "review-new" || race.OutsideChanges {
			t.Fatalf("new finding = %+v, want Orka-assigned record fields inside the changes", race)
		}
		if nit := byTitle["Unrelated nit"]; !nit.OutsideChanges {
			t.Fatalf("finding outside the changed lines = %+v, want outsideChanges", nit)
		}
	})

	t.Run("same head fixes nothing", func(t *testing.T) {
		ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: previous}, review, "old", "review-again", nil)
		for _, finding := range ledger {
			if finding.ID == "f-fixed" && finding.Status != repositoryMonitorFindingStatusOpen {
				t.Fatalf("same-head review resolved %+v", finding)
			}
			if finding.OutsideChanges {
				t.Fatalf("same-head finding marked outside: %+v", finding)
			}
		}
	})

	t.Run("full review starts over", func(t *testing.T) {
		ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}, review, "rebased", "review-full", nil)
		if len(ledger) != 3 {
			t.Fatalf("full ledger = %+v, want only this review's findings", ledger)
		}
		for _, finding := range ledger {
			if finding.FirstHead != "rebased" || finding.Status != repositoryMonitorFindingStatusOpen {
				t.Fatalf("full finding = %+v", finding)
			}
		}
	})
}

func TestRepositoryMonitorDerivedReviewVerdict(t *testing.T) {
	t.Parallel()
	open := func(priority string, outside bool) repositoryMonitorReviewFinding {
		return repositoryMonitorReviewFinding{Priority: priority, Status: repositoryMonitorFindingStatusOpen, OutsideChanges: outside}
	}
	for _, tc := range []struct {
		name     string
		blocking string
		reviewer string
		ledger   []repositoryMonitorReviewFinding
		want     string
	}{
		{name: "open P1 overrides passed", reviewer: repositoryMonitorReviewVerdictPassed, ledger: []repositoryMonitorReviewFinding{open("P1", false)}, want: repositoryMonitorReviewVerdictNeedsChanges},
		{name: "only P2 passes at the default", reviewer: repositoryMonitorReviewVerdictNeedsChanges, ledger: []repositoryMonitorReviewFinding{open("P2", false)}, want: repositoryMonitorReviewVerdictPassed},
		{name: "P2 blocks when configured", blocking: "P2", reviewer: repositoryMonitorReviewVerdictPassed, ledger: []repositoryMonitorReviewFinding{open("P2", false)}, want: repositoryMonitorReviewVerdictNeedsChanges},
		{name: "P1 outside the changes still blocks", reviewer: repositoryMonitorReviewVerdictPassed, ledger: []repositoryMonitorReviewFinding{open("P1", true)}, want: repositoryMonitorReviewVerdictNeedsChanges},
		{name: "P2 outside the changes never blocks", blocking: "P2", reviewer: repositoryMonitorReviewVerdictNeedsChanges, ledger: []repositoryMonitorReviewFinding{open("P2", true)}, want: repositoryMonitorReviewVerdictPassed},
		{name: "fixed findings do not block", reviewer: repositoryMonitorReviewVerdictNeedsChanges, ledger: []repositoryMonitorReviewFinding{{Priority: "P0", Status: repositoryMonitorFindingStatusFixed}}, want: repositoryMonitorReviewVerdictPassed},
		{name: "unknown priority counts as P1", reviewer: repositoryMonitorReviewVerdictPassed, ledger: []repositoryMonitorReviewFinding{open("urgent", false)}, want: repositoryMonitorReviewVerdictNeedsChanges},
		{name: "needs_human stands", reviewer: repositoryMonitorReviewVerdictNeedsHuman, want: repositoryMonitorReviewVerdictNeedsHuman},
		{name: "security_sensitive stands", reviewer: repositoryMonitorReviewVerdictSecuritySensitive, ledger: []repositoryMonitorReviewFinding{open("P3", false)}, want: repositoryMonitorReviewVerdictSecuritySensitive},
		{name: "skipped stands", reviewer: repositoryMonitorVerdictSkipped, want: repositoryMonitorVerdictSkipped},
	} {
		spec := corev1alpha1.RepositoryMonitorSpec{}
		spec.Review.BlockingPriority = tc.blocking
		if got := repositoryMonitorDerivedReviewVerdict(spec, tc.reviewer, tc.ledger); got != tc.want {
			t.Errorf("%s: verdict = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRepositoryMonitorChangedLinesFromFiles(t *testing.T) {
	t.Parallel()
	changed := repositoryMonitorChangedLinesFromFiles([]repositoryMonitorPullRequestFileResponse{
		{Filename: "a.go", Patch: "@@ -1,3 +1,4 @@\n line\n+added\n@@ -40 +41 @@\n-old\n+new\n@@ -60,2 +62,0 @@\n-gone\n-gone"},
		{Filename: "image.png"},
	})
	for _, tc := range []struct {
		path string
		line int64
		want bool
	}{
		{"a.go", 1, true}, {"a.go", 4, true}, {"a.go", 5, false}, {"a.go", 41, true}, {"a.go", 62, false},
		{"image.png", 500, true}, {"b.go", 1, false}, {"a.go", 0, true},
	} {
		if got := changed.covers(tc.path, tc.line); got != tc.want {
			t.Errorf("covers(%s, %d) = %t, want %t", tc.path, tc.line, got, tc.want)
		}
	}
}

func TestRepositoryMonitorPlanReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, _ := repositoryMonitorInventoryTestObjects("plan")
	monitor.Spec.Review.IncrementalContext = repositoryMonitorIncrementalContextDeltaOnly
	compareStatus, capped := "ahead", false
	dependencyChanged := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path != "/repos/orka-agents/orka/compare/reviewed...newer" {
			http.NotFound(w, req)
			return
		}
		files := []map[string]any{
			{"filename": "pr.go", "status": "modified", "additions": 1, "deletions": 1, "patch": "@@ -1 +1 @@\n-a\n+b"},
			{"filename": "guard.go", "status": "modified", "deletions": 1, "patch": "@@ -1 +0,0 @@\n-guard()"},
		}
		if dependencyChanged {
			files = append(files, map[string]any{"filename": "dependency.go", "status": "modified", "additions": 1, "patch": "@@ -0,0 +1 @@\n+dependency()"})
		}
		for i := 0; capped && len(files) < repositoryMonitorGitHubCompareMaxFiles; i++ {
			files = append(files, map[string]any{"filename": fmt.Sprintf("merged-%d.go", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"status": compareStatus, "files": files})
	}))
	defer server.Close()
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Store: db, GitHubAPIBaseURL: server.URL}
	reviewPrompt := func(reviewContext repositoryMonitorReviewContext) string {
		reviewContext.SchemaVersion, reviewContext.Repo, reviewContext.PRNumber, reviewContext.HeadSHA = repositoryMonitorReviewContextSchemaVersion, "orka-agents/orka", 7, "reviewed"
		return "review\n" + renderRepositoryMonitorReviewContext(reviewContext) + "\n"
	}
	reviewTask := func(name, prompt string) {
		t.Helper()
		task := repositoryMonitorReviewIngestTestTask(name, monitor.Name, 7, "reviewed")
		task.Namespace = monitor.Namespace
		task.Spec.Prompt = prompt
		if err := cl.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "reviewed"}
	files := deltaOnlyTestFiles(2, 400)
	files[0].Filename = "pr.go"
	files[1].Filename = "caller.go"
	files[1].Patch = strings.Replace(files[1].Patch, "+new line 0 of file 1", "+callGuard()", 1)
	prFiles := map[string]struct{}{files[0].Filename: {}, files[1].Filename: {}}
	plan := func(head string) repositoryMonitorReviewPlan {
		t.Helper()
		pr.HeadSHA = head
		got, err := r.planRepositoryMonitorReview(ctx, monitor, "orka-agents", "orka", "token", pr, prFiles)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := plan("reviewed"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatalf("plan without a review = %+v, want full", got)
	}
	record := func(id, head, verdict string) {
		t.Helper()
		if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 7, HeadSHA: head, TaskName: id + "-task", TaskNamespace: monitor.Namespace, Verdict: verdict, FindingsJSON: "[]"}); err != nil {
			t.Fatal(err)
		}
	}
	record("accepted", "reviewed", repositoryMonitorReviewVerdictNeedsChanges)
	if got := plan("newer"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatalf("plan on a base without its Task = %+v, want full", got)
	}
	previousFiles := append(slices.Clone(files), repositoryMonitorPullRequestFileResponse{
		Filename: "guard.go", Status: "modified", Additions: 1,
		Patch: "@@ -0,0 +1 @@\n+guard()",
	})
	previous := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, previousFiles)
	previous.MergeBaseSHA = "ancestor"
	reviewTask("accepted-task", reviewPrompt(previous))
	record("rejected", "newer", repositoryMonitorReviewVerdictFailed)
	if got := plan("reviewed"); got.Mode != repositoryMonitorReviewModeSameHead || got.baseID() != "accepted" {
		t.Fatalf("same-head plan = %+v", got)
	}
	got := plan("newer")
	if got.Mode != repositoryMonitorReviewModeIncremental || got.baseID() != "accepted" {
		t.Fatalf("incremental plan = %+v, want the accepted base", got)
	}
	if got.DeltaChangedLines != 3 || got.BaseSHA != pr.BaseSHA {
		t.Fatalf("plan base SHA and changed lines = %q and %d, want %q and 3", got.BaseSHA, got.DeltaChangedLines, pr.BaseSHA)
	}
	current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	current.MergeBaseSHA = "ancestor"
	assertRepositoryMonitorRevertedFileDelta(t, monitor, pr, current, got)
	dependencyChanged = true
	if got := plan("newer"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatal("an unaccounted dependency change must force a full review even with the same base tip")
	}
	dependencyChanged = false
	compareStatus = "diverged"
	if got := plan("newer"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatalf("rewritten history plan = %+v, want full", got)
	}
	compareStatus, capped = "ahead", true
	if got := plan("newer"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatalf("plan for a comparison at GitHub's file limit = %+v, want full", got)
	}
	capped = false
	if got := plan("unknown"); got.Mode != repositoryMonitorReviewModeFull {
		t.Fatalf("compare failure plan = %+v, want full", got)
	}
	for name, gap := range map[string]repositoryMonitorReviewContext{
		"unavailable": {ContextUnavailable: repositoryMonitorReviewContextErrorTimeout},
		"truncated":   {Truncated: repositoryMonitorReviewContextTruncation{Files: true}},
	} {
		record("partial-"+name, "reviewed", repositoryMonitorReviewVerdictNeedsChanges)
		reviewTask("partial-"+name+"-task", reviewPrompt(gap))
		if got := plan("newer"); got.Mode != repositoryMonitorReviewModeFull {
			t.Fatalf("plan on a base with %s context = %+v, want full", name, got)
		}
		if got := plan("reviewed"); got.Mode != repositoryMonitorReviewModeSameHead {
			t.Fatalf("same-head plan on a base with %s context = %+v, want same-head", name, got)
		}
	}
	record("unfinished", "reviewed", repositoryMonitorReviewVerdictNeedsHuman)
	reviewTask("unfinished-task", reviewPrompt(current))
	for _, head := range []string{"newer", "reviewed"} {
		got := plan(head)
		assertRepositoryMonitorUnfinishedReviewPlan(t, monitor, pr, current, got)
	}
}

func assertRepositoryMonitorRevertedFileDelta(t *testing.T, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, current repositoryMonitorReviewContext, plan repositoryMonitorReviewPlan) {
	t.Helper()
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, current, plan)
	delta, ok := repositoryMonitorReviewPromptDelta(prompt)
	if !ok || len(delta.Files) != 2 || delta.Files[0].Path != "pr.go" || delta.Files[1].Path != "guard.go" || !strings.Contains(delta.Files[1].Patch, "-guard()") {
		t.Fatal("prompt delta must contain both the retained PR change and the reverted guard patch")
	}
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok || len(embedded.Files) != len(current.Files) || embedded.Files[1].Path != "caller.go" || embedded.Files[1].PatchOmitted != repositoryMonitorReviewContextPatchIncremental {
		t.Fatal("delta-only prompt must omit the unchanged caller patch but retain its file entry")
	}
}

func assertRepositoryMonitorUnfinishedReviewPlan(t *testing.T, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, current repositoryMonitorReviewContext, plan repositoryMonitorReviewPlan) {
	t.Helper()
	want := repositoryMonitorReviewModeFull
	if pr.HeadSHA == "reviewed" {
		want = repositoryMonitorReviewModeSameHead
	}
	if plan.Mode != want || plan.baseID() != "unfinished" {
		t.Fatalf("plan for %s from an unfinished review = %+v, want %s", pr.HeadSHA, plan, want)
	}
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, current, plan)
	if strings.Contains(prompt, `"patchOmitted": "incremental"`) || (want == repositoryMonitorReviewModeSameHead && !strings.Contains(prompt, "Review the whole pull request again")) {
		t.Fatalf("re-review of %s does not request a full rescan", pr.HeadSHA)
	}
}

func TestRepositoryMonitorFindingPathsInLinksAndFollowUps(t *testing.T) {
	t.Parallel()
	const blob = "https://github.com/orka-agents/orka/blob/abc"
	for _, path := range []string{"./main.go", "./main.go ", " main.go", "./two  spaces.go", "./two\u00a0spaces.go"} {
		finding := ledgerFinding("f-open", "P1", path, 10, "Missing check")
		want := "[`" + path + ":10`](" + blob + "/" + url.PathEscape(strings.TrimPrefix(path, "./")) + "#L10)"
		if got := repositoryMonitorReviewFindingLocation(finding, blob); got != want {
			t.Errorf("location = %q, want %q", got, want)
		}
		prompt, omitted := renderRepositoryMonitorOpenFindings([]repositoryMonitorReviewFinding{finding})
		var listed []repositoryMonitorListedFinding
		if err := json.Unmarshal([]byte(prompt), &listed); err != nil || omitted != 0 || len(listed) != 1 || listed[0].File != path {
			t.Errorf("follow-up for %q = %s, omitted %d, error %v", path, prompt, omitted, err)
		}
	}
}

func TestRepositoryMonitorFindingPathRedactionWithUnicodeWhitespace(t *testing.T) {
	t.Parallel()
	path := "api_key\u00a0=\u00a0" + strings.Repeat("x", 24)
	finding := ledgerFinding("f-open", "P1", path, 10, "Missing check")
	location := repositoryMonitorReviewFindingLocation(finding, "https://github.com/orka-agents/orka/blob/abc")
	if location != "`[REDACTED]:10`" {
		t.Error("expected a redacted location without a permalink")
	}
	listed, _ := repositoryMonitorListOpenFindings([]repositoryMonitorReviewFinding{finding})
	if len(listed) != 1 || listed[0].File != "[REDACTED]" {
		t.Error("expected a redacted filename in the follow-up")
	}
	file := repositoryMonitorReviewContextFileIdentity(repositoryMonitorPullRequestFileResponse{Filename: path, PreviousFilename: path}, false)
	if file.Path != "[REDACTED]" || file.PreviousPath != "[REDACTED]" {
		t.Error("expected both filenames redacted in the diff context")
	}
}

func TestRepositoryMonitorFollowUpPreservesFilenameSpaces(t *testing.T) {
	t.Parallel()
	plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{HeadSHA: "reviewed"}}
	files := []repositoryMonitorPullRequestFileResponse{
		{Filename: " main.go", PreviousFilename: "old.go ", Status: "renamed", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"},
		{Filename: "main.go", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -2 +2 @@\n-x\n+y"},
	}
	review := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", repositoryMonitorReviewContextTestPR(), files)
	prompt := renderRepositoryMonitorFollowUpInstructions(plan, renderRepositoryMonitorReviewDelta(review), false)
	delta, ok := repositoryMonitorReviewPromptDelta(prompt)
	if !ok || delta.Truncated.Files || len(delta.Files) != 2 || delta.Files[0].PreviousPath != "old.go " {
		t.Fatalf("expected complete delta with preserved rename, got %+v", delta)
	}
	changed := repositoryMonitorReviewChangedLines(plan, prompt)
	if !changed.covers("./ main.go", 1) || changed.covers("./ main.go", 2) || !changed.covers("main.go", 2) || changed.covers("main.go", 1) {
		t.Fatalf("expected distinct changed lines for the two filenames, got %v", changed)
	}
}

func TestRepositoryMonitorFollowUpReviewPrompt(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	reviewContext := newRepositoryMonitorReviewContext("orka-agents", "orka", pr)
	base := &store.ReviewRecord{ID: "accepted", HeadSHA: "reviewed"}
	ledger := []repositoryMonitorReviewFinding{
		ledgerFinding("f-open", "P1", "a.go", 3, "Open bug"),
		{ID: "f-done", Priority: "P1", Title: "Already fixed", Status: repositoryMonitorFindingStatusFixed},
	}
	incremental := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: ledger,
		Delta: []repositoryMonitorPullRequestFileResponse{{Filename: "a.go", Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}},
	})
	for _, want := range []string{"Orka last reviewed this pull request at commit reviewed", `"id": "f-open"`, `"baseSHA": "reviewed"`, `"path": "a.go"`, `"previousFindings": [{"id": "f-...", "status": "fixed|open"}]`} {
		if !strings.Contains(incremental, want) {
			t.Fatalf("incremental prompt missing %q:\n%s", want, incremental)
		}
	}
	if strings.Contains(incremental, "f-done") {
		t.Fatal("incremental prompt lists a fixed finding")
	}
	if reason := repositoryMonitorReviewVerdictGateReason(incremental, repositoryMonitorReviewVerdictPassed); reason != "" {
		t.Fatalf("passed follow-up review gated: %s", reason)
	}
	covered := repositoryMonitorReviewChangedLines(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base}, incremental)
	if !covered.covers("a.go", 1) || covered.covers("a.go", 2) || covered.covers("b.go", 1) {
		t.Fatalf("follow-up coverage = %v, want line 1 of a.go only", covered)
	}
	sameHead := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: ledger})
	if !strings.Contains(sameHead, "Orka already reviewed this exact head") || !strings.Contains(sameHead, `"id": "f-open"`) {
		t.Fatalf("same-head prompt:\n%s", sameHead)
	}
	full := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull})
	if strings.Contains(full, "previousFindings") || strings.Contains(full, "follow-up") {
		t.Fatalf("full prompt mentions follow-up review:\n%s", full)
	}
}

func TestRepositoryMonitorIngestsIncrementalReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "follow-up", Namespace: "default", UID: types.UID("uid-follow-up")}, Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: repositoryMonitorTestRepoURL, Branch: "main", Agents: corev1alpha1.RepositoryMonitorAgents{Reviewer: &corev1alpha1.AgentReference{Name: "reviewer"}}}}
	baseLedger, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{ledgerFinding("f-bug", "P1", "internal/example.go", 42, "Bug")})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "review-old", MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 91, HeadSHA: "old", Verdict: repositoryMonitorReviewVerdictNeedsChanges, FindingsJSON: baseLedger}); err != nil {
		t.Fatal(err)
	}
	ingest := func(taskName, head, mode, reviewerVerdict string) *store.ReviewRecord {
		t.Helper()
		task := repositoryMonitorReviewIngestTestTask(taskName, monitor.Name, 91, head)
		setRepositoryMonitorTestFollowUp(t, db, task, mode, "review-old")
		cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, task).Build()
		r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db}
		result := repositoryMonitorReviewResultEnvelopeWith(t, 91, head, reviewerVerdict, func(payload map[string]any) {
			payload["findings"] = []map[string]any{}
			payload["previousFindings"] = []map[string]any{{"id": "f-bug", "status": "fixed"}}
		})
		if err := db.SaveResult(ctx, "default", taskName, result); err != nil {
			t.Fatal(err)
		}
		item := &store.MonitorItem{MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "91", Number: 91, State: repositoryMonitorItemStateOpen, HeadSHA: head, BaseBranch: "main", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: taskName}
		if err := db.UpsertMonitorItem(ctx, item); err != nil {
			t.Fatal(err)
		}
		if handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !handled {
			t.Fatalf("ingest = (%v, %v)", handled, err)
		}
		record, err := db.GetReviewRecord(ctx, "default", repositoryMonitorReviewRecordID(task))
		if err != nil {
			t.Fatal(err)
		}
		return record
	}

	again := ingest("review-same-head", "old", repositoryMonitorReviewModeSameHead, repositoryMonitorReviewVerdictPassed)
	if again.Verdict != repositoryMonitorReviewVerdictNeedsChanges || !again.Repairable || !strings.HasPrefix(again.Summary, "Orka set the verdict to needs_changes") {
		t.Fatalf("same-head record = verdict %q repairable %t summary %q", again.Verdict, again.Repairable, again.Summary)
	}
	followUp := ingest("review-follow-up", "new", repositoryMonitorReviewModeIncremental, repositoryMonitorReviewVerdictNeedsChanges)
	findings, err := repositoryMonitorReviewFindingsFromRecord(followUp)
	if err != nil || len(findings) != 1 || findings[0].Status != repositoryMonitorFindingStatusFixed || findings[0].ResolvedHead != "new" {
		t.Fatalf("follow-up findings = %+v err=%v, want the finding fixed at new", findings, err)
	}
	if followUp.Verdict != repositoryMonitorReviewVerdictPassed {
		t.Fatalf("follow-up verdict = %q, want passed once the only finding is fixed", followUp.Verdict)
	}
}

func TestRepositoryMonitorRendersFindingRecord(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	record := &store.ReviewRecord{ID: "review-new", HeadSHA: "new1234567", Verdict: repositoryMonitorReviewVerdictNeedsChanges}
	findings := []repositoryMonitorReviewFinding{
		{ID: "f-carried", Priority: "P1", File: "a.go", Line: 1, Title: "Carried bug", Status: repositoryMonitorFindingStatusOpen, FirstHead: "old1234567"},
		{ID: "f-new", Priority: "P1", File: "a.go", Line: 2, Title: "New bug", Status: repositoryMonitorFindingStatusOpen, FirstHead: "new1234567"},
		{ID: "f-outside", Priority: "P3", File: "b.go", Line: 3, Title: "Old nit", Status: repositoryMonitorFindingStatusOpen, FirstHead: "new1234567", OutsideChanges: true},
		{ID: "f-fixed", Priority: "P1", File: "a.go", Line: 4, Title: "Fixed bug", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "new1234567"},
		{ID: "f-history", Priority: "P1", Title: "Fixed long ago", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "older"},
	}
	task := repositoryMonitorReviewIngestTestTask("review-task", monitor.Name, 1, "new1234567")
	item := &store.MonitorItem{Number: 1}
	body := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, item, task, record, "publish-1", findings)
	for _, want := range []string{"Carried bug", "_(open since `old12345`)_", "New bug", "### To fix (2)", "<details><summary>Fixed in this commit (1)</summary>\n\n- `P1` **Fixed bug**", "<details><summary>Not blocking (1)</summary>", "Old nit"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "Fixed long ago") {
		t.Fatalf("body lists a finding fixed at an earlier head:\n%s", body)
	}
	inline := repositoryMonitorNewInlineFindings(record, findings)
	if len(inline) != 1 || inline[0].ID != "f-new" {
		t.Fatalf("inline findings = %+v, want only the new one inside the changes", inline)
	}
	comment := renderRepositoryMonitorInlineFinding(repositoryMonitorCommentArt{}, record, inline[0])
	if !strings.Contains(comment, "finding=f-new -->") {
		t.Fatalf("inline comment lacks its finding marker: %q", comment)
	}
}

func TestRepositoryMonitorOpenTriggerReviewsOnce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		repairable bool
		wantTasks  int
	}{
		{name: "later head skipped"},
		{name: "repair label keeps reviewing", repairable: true, wantTasks: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			db := setupControllerSQLiteStore(t)
			scheme := runtime.NewScheme()
			if err := corev1alpha1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			labels := `[]`
			monitor, secret := repositoryMonitorInventoryTestObjects("open-trigger")
			monitor.Spec.Review.Trigger = repositoryMonitorReviewTriggerOpen
			if tc.repairable {
				labels = `[{"name":"orka:fix"}]`
				monitor.Spec.Repair.Enabled = true
				monitor.Spec.Repair.IncludeLabels = []string{"orka:fix"}
			}
			server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, fmt.Sprintf(`[
				{"number":1,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"second","repo":{"full_name":"orka-agents/orka"}},"labels":%s}
			]`, labels))
			defer server.Close()
			if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "first-review", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "first", Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: "[]"}); err != nil {
				t.Fatal(err)
			}
			cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).Build()
			r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, GitHubAPIBaseURL: server.URL}
			if _, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || created != tc.wantTasks {
				t.Fatalf("created = %d err=%v, want %d review tasks", created, err, tc.wantTasks)
			}
			if tc.wantTasks == 0 {
				item, err := db.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "1")
				if err != nil || item.SkipReason != repositoryMonitorSkipReasonTriggerOpen {
					t.Fatalf("item = %+v err=%v, want skipped by the open trigger", item, err)
				}
			}
		})
	}
}

func TestRepositoryMonitorExhaustiveReviewPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("exhaustive")
	monitor.Spec.Review.Exhaustive = true
	server := newRepositoryMonitorPullRequestInventoryServerWithBody(t, `[
		{"number":1,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"sha1","repo":{"full_name":"orka-agents/orka"}}}
	]`)
	defer server.Close()
	firstTask := repositoryMonitorReviewIngestTestTask("pass-1", monitor.Name, 1, "sha1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(repositoryMonitorControllerObjects(monitor, secret), firstTask)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
	record := func(id, task string, added bool) *store.ReviewRecord {
		t.Helper()
		finding := ledgerFinding("f-"+id, "P2", "a.go", 1, "Finding "+id)
		finding.FirstHead, finding.FirstReview = "sha1", "review-before"
		if added {
			finding.FirstReview = id
		}
		findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{finding})
		if err != nil {
			t.Fatal(err)
		}
		rec := &store.ReviewRecord{ID: id, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "sha1", TaskName: task, TaskNamespace: monitor.Namespace, Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: findingsJSON}
		if err := db.CreateReviewRecord(ctx, rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	pending := func(rec *store.ReviewRecord) bool {
		t.Helper()
		got, err := r.repositoryMonitorExhaustivePassPending(ctx, monitor, rec)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	first := record("pass-1", firstTask.Name, true)
	if !pending(first) {
		t.Fatal("a first full pass that added a finding must be followed by another pass")
	}
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1, State: repositoryMonitorItemStateOpen, HeadSHA: "sha1", BaseBranch: "main"}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, first, ""); err != nil {
		t.Fatal(err)
	}
	if item.LastReviewedHeadSHA != "" || item.AutomergeState != "" {
		t.Fatalf("head counted as reviewed or merge-ready while a pass is due: %+v", item)
	}
	assertRepositoryMonitorExhaustivePassAwaited(t, r, monitor, db)
	if fresh, err := r.repositoryMonitorReviewedHeadFresh(ctx, monitor, &store.MonitorItem{Number: 1, LastReviewedHeadSHA: "sha1"}, "sha1"); err != nil || fresh {
		t.Fatalf("fresh = %t err=%v while a pass is due", fresh, err)
	}
	if _, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || created != 1 {
		t.Fatalf("next pass not queued: created=%d err=%v", created, err)
	}
	var tasks corev1alpha1.TaskList
	if err := cl.List(ctx, &tasks); err != nil {
		t.Fatal(err)
	}
	queued := false
	for _, task := range tasks.Items {
		if plan, ok := repositoryMonitorReviewPromptPlan(task.Spec.Prompt); ok && plan.Mode == repositoryMonitorReviewModeSameHead && plan.Base == "pass-1" {
			queued = true
		}
	}
	if !queued {
		t.Fatal("the next pass is not a same-head review built on the first pass")
	}
	monitor.Spec.Review.Publish.Enabled = true
	if err := r.publishRepositoryMonitorReview(ctx, monitor, item, firstTask, first); err != nil {
		t.Fatal(err)
	}
	publishes, _, err := db.ListReviewPublishRecords(ctx, store.ReviewPublishRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ReviewRecordID: first.ID, Limit: 5})
	if err != nil || len(publishes) != 1 || publishes[0].SkipReason != repositoryMonitorPublishSkipExhaustivePassPending {
		t.Fatalf("intermediate pass publish records = %+v err=%v, want a deferred skip", publishes, err)
	}
	monitor.Spec.Review.Publish.Enabled = false

	if second := record("pass-2", "pass-2-task", false); pending(second) {
		t.Fatal("a pass that added nothing must end the review")
	}
	if pending(first) {
		t.Fatal("only the head's latest review decides whether a pass is due")
	}
	if third := record("pass-3", "pass-3-task", true); pending(third) {
		t.Fatalf("a %d-pass review must stop", repositoryMonitorExhaustiveMaxPasses)
	}
	monitor.Spec.Review.Exhaustive = false
	if pending(first) {
		t.Fatal("exhaustive review is off")
	}
}

func TestRepositoryMonitorExhaustiveReviewSkipsFollowUps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, _ := repositoryMonitorInventoryTestObjects("exhaustive-follow-up")
	monitor.Spec.Review.Exhaustive = true
	task := repositoryMonitorReviewIngestTestTask("follow-up", monitor.Name, 1, "sha2")
	setRepositoryMonitorTestReviewPlan(task, repositoryMonitorReviewModeIncremental, "earlier-review")
	r := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(task).Build(), Scheme: scheme, Store: db}
	findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{{ID: "f-new", Priority: "P2", FirstHead: "sha2", FirstReview: "follow-up-review", Status: repositoryMonitorFindingStatusOpen}})
	if err != nil {
		t.Fatal(err)
	}
	rec := &store.ReviewRecord{ID: "follow-up-review", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "sha2", TaskName: task.Name, TaskNamespace: monitor.Namespace, Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: findingsJSON}
	if err := db.CreateReviewRecord(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.repositoryMonitorExhaustivePassPending(ctx, monitor, rec); err != nil || pending {
		t.Fatalf("pending = %t err=%v, want follow-up reviews to run once", pending, err)
	}
}

func TestRepositoryMonitorFindingRepeats(t *testing.T) {
	t.Parallel()
	open := []repositoryMonitorReviewFinding{{Priority: "P2", File: "a.go", Line: 10, Title: "Error ignored"}}
	for _, tc := range []struct {
		name    string
		finding repositoryMonitorReviewFinding
		want    bool
	}{
		{name: "unrelated defect on a nearby line", finding: repositoryMonitorReviewFinding{Priority: "P2", File: "a.go", Line: 12, Title: "Unchecked error"}},
		{name: "same title after lines moved", finding: repositoryMonitorReviewFinding{Priority: "P3", File: "a.go", Line: 90, Title: "error ignored!"}, want: true},
		{name: "more severe nearby finding is new", finding: repositoryMonitorReviewFinding{Priority: "P1", File: "a.go", Line: 12, Title: "Nil dereference"}},
		{name: "more severe same title is new", finding: repositoryMonitorReviewFinding{Priority: "P0", File: "a.go", Line: 10, Title: "Error ignored"}},
		{name: "less severe nearby finding at another priority is new", finding: repositoryMonitorReviewFinding{Priority: "P3", File: "a.go", Line: 11, Title: "Naming"}},
		{name: "other file", finding: repositoryMonitorReviewFinding{Priority: "P2", File: "b.go", Line: 10, Title: "Error ignored"}},
		{name: "same title with a leading ./ path", finding: repositoryMonitorReviewFinding{Priority: "P2", File: "./a.go", Line: 12, Title: "Error ignored"}, want: true},
		{name: "rephrased nearby finding is new", finding: repositoryMonitorReviewFinding{Priority: "P2", File: "a.go", Line: 12, Title: "Missing nil check on response", Body: "converting to int64"}},
		{name: "distinct bug on same line", finding: repositoryMonitorReviewFinding{Priority: "P2", File: "a.go", Line: 10, Title: "Race condition on shared map"}},
	} {
		if got := repositoryMonitorFindingRepeats(tc.finding, open); got != tc.want {
			t.Errorf("%s: repeats = %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestRepositoryMonitorLegacyFindingsGetIDs(t *testing.T) {
	t.Parallel()
	legacy := &store.ReviewRecord{ID: "review-legacy", HeadSHA: "old", FindingsJSON: `[{"priority":"P1","file":"a.go","line":1,"title":"One"},{"priority":"P1","file":"b.go","line":2,"title":"Two"}]`}
	ledger, err := repositoryMonitorLedgerFromRecord(legacy)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := repositoryMonitorLedgerFromRecord(legacy)
	if ledger[0].ID == "" || ledger[0].ID == ledger[1].ID || ledger[0].ID != again[0].ID || ledger[0].FirstHead != "old" {
		t.Fatalf("legacy ledger = %+v, want distinct, deterministic IDs", ledger)
	}
	review := &repositoryMonitorReviewResult{PreviousFindings: []repositoryMonitorReviewPreviousFinding{{ID: ledger[0].ID, Status: "fixed"}, {ID: "", Status: "fixed"}}}
	merged := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: legacy, Ledger: ledger, listedIDs: map[string]bool{ledger[0].ID: true, ledger[1].ID: true}}, review, "new", "review-new", nil)
	if merged[0].Status != repositoryMonitorFindingStatusFixed || merged[1].Status != repositoryMonitorFindingStatusOpen {
		t.Fatalf("merged = %+v, want only the named legacy finding fixed", merged)
	}
}

func TestRepositoryMonitorCarriedSensitiveFindingsStayRestricted(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "sensitive", Namespace: "default", UID: types.UID("uid-sensitive")}, Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: repositoryMonitorTestRepoURL, Branch: "main", Agents: corev1alpha1.RepositoryMonitorAgents{Reviewer: &corev1alpha1.AgentReference{Name: "reviewer"}}}}
	monitor.Spec.Review.Publish.Enabled = true
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "pass-1", MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 5, HeadSHA: "h5", Verdict: repositoryMonitorReviewVerdictSecuritySensitive, SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive,
		FindingsJSON: `[{"priority":"P1","file":"auth.go","line":9,"title":"Token logged","body":"secret detail"}]`}); err != nil {
		t.Fatal(err)
	}
	task := repositoryMonitorReviewIngestTestTask("pass-2", monitor.Name, 5, "h5")
	setRepositoryMonitorTestReviewPlan(task, repositoryMonitorReviewModeSameHead, "pass-1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, task).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db}
	if err := db.SaveResult(ctx, "default", task.Name, repositoryMonitorReviewResultEnvelope(t, 5, "h5", repositoryMonitorReviewVerdictPassed)); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "5", Number: 5, State: repositoryMonitorItemStateOpen, HeadSHA: "h5", BaseBranch: "main", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: task.Name}
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !handled {
		t.Fatalf("ingest = (%v, %v)", handled, err)
	}
	record, err := db.GetReviewRecord(ctx, "default", repositoryMonitorReviewRecordID(task))
	if err != nil {
		t.Fatal(err)
	}
	if record.Verdict != repositoryMonitorReviewVerdictSecuritySensitive || record.SecurityStatus != repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("combined record = verdict %q security %q, want both security_sensitive", record.Verdict, record.SecurityStatus)
	}
	publishes, _, err := db.ListReviewPublishRecords(ctx, store.ReviewPublishRecordFilter{Namespace: "default", MonitorName: monitor.Name, ReviewRecordID: record.ID, Limit: 5})
	if err != nil || len(publishes) != 1 || publishes[0].SkipReason != repositoryMonitorPublishSkipSecuritySensitiveNotPublic {
		t.Fatalf("publish records = %+v err=%v, want a security-sensitive skip", publishes, err)
	}

	body := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, item, task, &store.ReviewRecord{ID: "later", HeadSHA: "h6", Verdict: repositoryMonitorReviewVerdictPassed},
		"publish-2", []repositoryMonitorReviewFinding{{ID: "f-s", Priority: "P1", Title: "Token logged", Status: repositoryMonitorFindingStatusFixed, ResolvedHead: "h6", SecuritySensitive: true}})
	if strings.Contains(body, "Token logged") {
		t.Fatalf("published body names a security-sensitive finding:\n%s", body)
	}
}

func TestRepositoryMonitorReviewShownSensitiveFindingStaysUnpublished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "sensitive-fixed", Namespace: "default", UID: types.UID("uid-sensitive-fixed")}, Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: repositoryMonitorTestRepoURL, Branch: "main", Agents: corev1alpha1.RepositoryMonitorAgents{Reviewer: &corev1alpha1.AgentReference{Name: "reviewer"}}}}
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "sensitive-base", MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 6, HeadSHA: "h6", Verdict: repositoryMonitorReviewVerdictSecuritySensitive,
		FindingsJSON: `[{"id":"f-s","priority":"P1","file":"auth.go","line":9,"title":"Token logged","status":"open","securitySensitive":true}]`}); err != nil {
		t.Fatal(err)
	}
	task := repositoryMonitorReviewIngestTestTask("fixes-it", monitor.Name, 6, "h7")
	setRepositoryMonitorTestFollowUp(t, db, task, repositoryMonitorReviewModeIncremental, "sensitive-base")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, task).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db}
	result := repositoryMonitorReviewResultEnvelopeWith(t, 6, "h7", repositoryMonitorReviewVerdictPassed, func(payload map[string]any) {
		payload["summary"] = "The token was being written to the debug log; now fixed."
		payload["previousFindings"] = []map[string]any{{"id": "f-s", "status": "fixed"}}
	})
	if err := db.SaveResult(ctx, "default", task.Name, result); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "6", Number: 6, State: repositoryMonitorItemStateOpen, HeadSHA: "h7", BaseBranch: "main", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: task.Name}
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !handled {
		t.Fatalf("ingest = (%v, %v)", handled, err)
	}
	record, err := db.GetReviewRecord(ctx, "default", repositoryMonitorReviewRecordID(task))
	if err != nil {
		t.Fatal(err)
	}
	if record.Verdict != repositoryMonitorReviewVerdictPassed || record.SecurityStatus != repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("record = verdict %q security %q, want passed and still security_sensitive", record.Verdict, record.SecurityStatus)
	}
}

func TestRepositoryMonitorSensitiveReviewRestrictsCarriedFindings(t *testing.T) {
	t.Parallel()
	base := &store.ReviewRecord{ID: "review-old", HeadSHA: "old"}
	carried := []repositoryMonitorReviewFinding{ledgerFinding("f-carried", "P2", "a.go", 3, "Leaky log line")}
	review := &repositoryMonitorReviewResult{Verdict: repositoryMonitorReviewVerdictSecuritySensitive}
	ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: carried}, review, "new", "review-new", nil)
	if len(ledger) != 1 || !ledger[0].SecuritySensitive {
		t.Fatalf("ledger = %+v, want the carried finding restricted", ledger)
	}
	record := &store.ReviewRecord{ID: "review-new", HeadSHA: "new", Verdict: repositoryMonitorReviewVerdictSecuritySensitive, FindingsJSON: `[{"id":"f-carried","priority":"P2","title":"Leaky log line","status":"open"}]`}
	loaded, err := repositoryMonitorLedgerFromRecord(record)
	if err != nil || !loaded[0].SecuritySensitive {
		t.Fatalf("loaded = %+v err=%v, want the restriction kept", loaded, err)
	}
	if verdict := repositoryMonitorDerivedReviewVerdict(corev1alpha1.RepositoryMonitorSpec{}, repositoryMonitorReviewVerdictPassed, loaded); verdict != repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("verdict = %q, want security_sensitive while the finding is open", verdict)
	}
}

func TestRepositoryMonitorSensitiveReviewRestrictsFindingsItFixes(t *testing.T) {
	t.Parallel()
	base := &store.ReviewRecord{ID: "review-old", HeadSHA: "old"}
	carried := []repositoryMonitorReviewFinding{ledgerFinding("f-carried", "P2", "a.go", 3, "Leaky log line")}
	review := &repositoryMonitorReviewResult{
		Verdict:          repositoryMonitorReviewVerdictSecuritySensitive,
		PreviousFindings: []repositoryMonitorReviewPreviousFinding{{ID: "f-carried", Status: repositoryMonitorFindingStatusFixed}},
	}
	ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: carried, listedIDs: map[string]bool{"f-carried": true}}, review, "new", "review-new", nil)
	if len(ledger) != 1 || ledger[0].Status != repositoryMonitorFindingStatusFixed || !ledger[0].SecuritySensitive {
		t.Fatalf("ledger = %+v, want the fixed finding restricted", ledger)
	}
	record := &store.ReviewRecord{ID: "review-new", HeadSHA: "new", SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive, FindingsJSON: `[` +
		`{"id":"f-carried","priority":"P2","title":"Leaky log line","status":"fixed","resolvedHead":"new"},` +
		`{"id":"f-earlier","priority":"P2","title":"Typo","status":"fixed","resolvedHead":"old"}]`}
	loaded, err := repositoryMonitorLedgerFromRecord(record)
	if err != nil || len(loaded) != 2 || !loaded[0].SecuritySensitive || loaded[1].SecuritySensitive {
		t.Fatalf("loaded = %+v err=%v, want only the finding fixed at the sensitive head restricted", loaded, err)
	}
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "m", Namespace: "default"}}
	same := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Ledger: loaded}, &repositoryMonitorReviewResult{Verdict: repositoryMonitorReviewVerdictPassed}, "new", "review-same", nil)
	body := renderRepositoryMonitorReviewBody(repositoryMonitorCommentArt{}, monitor, &store.MonitorItem{Number: 1}, &corev1alpha1.Task{}, &store.ReviewRecord{ID: "review-same", HeadSHA: "new", Verdict: repositoryMonitorReviewVerdictPassed}, "publish-1", same)
	if strings.Contains(body, "Leaky log line") {
		t.Fatalf("published body names a finding a security-sensitive review fixed:\n%s", body)
	}
}

func TestRepositoryMonitorFollowUpReviewPromptBoundsFindingsAndContext(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	const credential = "ghp_0123456789abcdefghijklmnopqrstuvwxyzAB"
	ledger := make([]repositoryMonitorReviewFinding, 0, 200)
	for i := range 200 {
		ledger = append(ledger, ledgerFinding(fmt.Sprintf("f-%04x", i), "P2", "a.go", int64(i+1), "Bug "+credential))
		ledger[i].Body = strings.Repeat("x", 4000)
	}
	files := make([]repositoryMonitorPullRequestFileResponse, 0, 90)
	for i := range 90 {
		files = append(files, repositoryMonitorPullRequestFileResponse{Filename: fmt.Sprintf("f%02d.go", i), Status: "added", Additions: 2000, Patch: "@@ -0,0 +1,2000 @@\n" + strings.Repeat("+line of code\n", 2000)})
	}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: "reviewed"}, Ledger: ledger, Delta: files,
	})
	if strings.Contains(prompt, credential) {
		t.Fatal("follow-up prompt carries a credential from a finding")
	}
	if !strings.Contains(prompt, "more open findings were omitted for size") {
		t.Fatal("follow-up prompt does not say that open findings were omitted")
	}
	if limit := repositoryMonitorReviewContextMaxBytes + 16<<10; len(prompt) > limit {
		t.Fatalf("follow-up prompt is %d bytes, want at most %d", len(prompt), limit)
	}
	if _, ok := repositoryMonitorReviewPromptContext(prompt); !ok {
		t.Fatal("trimmed pull request context does not parse")
	}
	if plan, ok := repositoryMonitorReviewPromptPlan(prompt); !ok || plan.Mode != repositoryMonitorReviewModeFull || !plan.Rescan {
		t.Fatal("checkout-readable additions should use a full rescan when the delta is incomplete")
	}
	if _, ok := repositoryMonitorReviewPromptDelta(prompt); ok || repositoryMonitorReviewContextGap(prompt) != "" {
		t.Fatal("a bounded rescan retained incomplete comparison context")
	}
}

func assertRepositoryMonitorExhaustivePassAwaited(t *testing.T, r *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, db store.RepositoryMonitorStore) {
	t.Helper()
	ctx := context.Background()
	continuations, _, err := db.ListMonitorRuns(ctx, store.MonitorRunFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorRunPhaseQueued})
	if err != nil || len(continuations) != 1 || continuations[0].TargetNumber != 1 || continuations[0].TargetSHA != "sha1" {
		t.Fatalf("queued runs = %+v err=%v, want one run for the next pass", continuations, err)
	}
	if pending, err := r.repositoryMonitorHeadExhaustivePassPending(ctx, monitor, repositoryMonitorPullRequest{Number: 1, HeadSHA: "sha1"}); err != nil || !pending {
		t.Fatalf("head pass pending = %t err=%v, want true", pending, err)
	}
}

func TestRepositoryMonitorIngestUsesFindingsShownBeforeUpgrade(t *testing.T) {
	t.Parallel()
	f := newFullReviewLedgerFixture(t, "upgrade-budget")
	const visible = 32
	ledger := make([]repositoryMonitorReviewFinding, visible, visible+1)
	for i := range ledger {
		ledger[i] = ledgerFinding(fmt.Sprintf("f-%04x", i), "P1", "a.go", 1, "Bug")
		ledger[i].Body = strings.Repeat("x", 1900)
	}
	encoded, omitted := renderRepositoryMonitorOpenFindings(ledger)
	if omitted != 0 || len(encoded) > repositoryMonitorOpenFindingsMaxBytes {
		t.Fatal("unexpected starting size for finding list")
	}
	for i, remaining := 0, repositoryMonitorOpenFindingsMaxBytes-len(encoded); i < len(ledger) && remaining > 0; i++ {
		n := min(remaining, 100)
		ledger[i].Body += strings.Repeat("y", n)
		remaining -= n
	}
	ledger = append(ledger, ledgerFinding("f-hidden", "P1", "b.go", 2, "Not shown"))
	encoded, omitted = renderRepositoryMonitorOpenFindings(ledger)
	if omitted != 1 || len(encoded) != repositoryMonitorOpenFindingsMaxBytes {
		t.Fatal("expected exactly one omitted finding at the byte limit")
	}
	base := &store.ReviewRecord{ID: "prior", HeadSHA: "old"}
	prompt := renderRepositoryMonitorFollowUpPrompt(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: ledger}, "", false)
	ledger[0].File = " a.go"
	data, err := repositoryMonitorReviewFindingsJSON(ledger)
	if err != nil {
		t.Fatal(err)
	}
	f.record(base.ID, base.HeadSHA, repositoryMonitorReviewVerdictNeedsChanges, "clear", data)
	record, _, _ := f.ingestEdited("after-upgrade", "new", "", "", func(task *corev1alpha1.Task) {
		task.Spec.Prompt += prompt
	}, func(payload map[string]any) {
		payload["findings"] = []map[string]any{}
		payload["previousFindings"] = []map[string]any{{"id": ledger[visible-1].ID, "status": "fixed"}, {"id": "f-hidden", "status": "fixed"}}
	})
	got := fullReviewLedgerFindings(t, record)
	if len(got) != len(ledger) || got[visible-1].Status != repositoryMonitorFindingStatusFixed || got[visible].Status != repositoryMonitorFindingStatusOpen {
		t.Fatal("only the final visible finding should be fixed")
	}
}

func TestRepositoryMonitorFollowUpAcceptsFixesOnlyForShownFindings(t *testing.T) {
	t.Parallel()
	ledger := make([]repositoryMonitorReviewFinding, 0, 100)
	for i := range 100 {
		finding := ledgerFinding(fmt.Sprintf("f-%04x", i), "P1", "a.go", int64(i+1), fmt.Sprintf("Bug %d", i))
		finding.Body = strings.Repeat("x", 2000)
		ledger = append(ledger, finding)
	}
	shown, omitted := repositoryMonitorListOpenFindings(ledger)
	if omitted == 0 || len(shown) == 0 {
		t.Fatalf("shown=%d omitted=%d, want the list cut for size", len(shown), omitted)
	}
	listedID, omittedID := shown[0].ID, ledger[len(ledger)-1].ID
	review := &repositoryMonitorReviewResult{Verdict: repositoryMonitorReviewVerdictPassed, PreviousFindings: []repositoryMonitorReviewPreviousFinding{
		{ID: listedID, Status: repositoryMonitorFindingStatusFixed},
		{ID: omittedID, Status: repositoryMonitorFindingStatusFixed},
	}}
	incremental := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "base"}, Ledger: ledger}
	incremental.listedIDs = incremental.promptFindingIDs(renderRepositoryMonitorFollowUpPrompt(incremental, "", false))
	merged := repositoryMonitorMergeFindingLedger(incremental, review, "newer", "record", nil)
	status := map[string]string{}
	for _, finding := range merged {
		status[finding.ID] = finding.Status
	}
	if status[listedID] != repositoryMonitorFindingStatusFixed || status[omittedID] != repositoryMonitorFindingStatusOpen {
		t.Fatalf("listed %s=%q, omitted %s=%q; want only the shown finding fixed", listedID, status[listedID], omittedID, status[omittedID])
	}
	for i := range ledger {
		ledger[i].OutsideChanges = true
	}
	base := &store.ReviewRecord{ID: "base", Verdict: repositoryMonitorReviewVerdictNeedsHuman}
	for _, plan := range []repositoryMonitorReviewPlan{
		repositoryMonitorDeltaRescan(base, ledger),
		{Mode: repositoryMonitorReviewModeFull, Base: base, Ledger: ledger},
		{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: ledger},
	} {
		plan.listedIDs = plan.promptFindingIDs(renderRepositoryMonitorFollowUpPrompt(plan, "", false))
		after := repositoryMonitorMergeFindingLedger(plan, &repositoryMonitorReviewResult{}, "newer", "record", nil)
		if len(after) != len(ledger) || after[0].OutsideChanges || !after[len(after)-1].OutsideChanges {
			t.Fatalf("mode %s rescan %v: only visible findings should enter scope", plan.Mode, plan.Rescan)
		}
	}
}

func TestRepositoryMonitorFollowUpGateRequiresACompleteDelta(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	reviewContext := newRepositoryMonitorReviewContext("orka-agents", "orka", pr)
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: "reviewed"},
		Delta: []repositoryMonitorPullRequestFileResponse{{Filename: "big.go", Status: "modified", Additions: 5000, Deletions: 5000}},
	})
	if reason := repositoryMonitorReviewVerdictGateReason(prompt, repositoryMonitorReviewVerdictPassed); reason == "" {
		t.Fatal("a passed follow-up review with an incomplete delta was accepted")
	}
}

func TestRepositoryMonitorExhaustivePassDoesNotWaitForGreenCIAgain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor, secret := repositoryMonitorInventoryTestObjects("exhaustive-green-ci")
	monitor.Spec.Review.Exhaustive = true
	monitor.Spec.Review.RequireGreenCI = true
	inventory := newRepositoryMonitorPullRequestInventoryServerWithBody(t, `[
		{"number":1,"state":"open","base":{"ref":"main","sha":"base"},"head":{"ref":"feature","sha":"sha1","repo":{"full_name":"orka-agents/orka"}}}
	]`)
	defer inventory.Close()
	target, err := url.Parse(inventory.URL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/check-runs"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"total_count":1,"check_runs":[{"id":1,"name":"tests","status":"completed","conclusion":"failure"}]}`))
		case strings.HasSuffix(req.URL.Path, "/status"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"state":"success","total_count":0,"statuses":[]}`))
		default:
			proxy.ServeHTTP(w, req)
		}
	}))
	defer server.Close()
	firstTask := repositoryMonitorReviewIngestTestTask("pass-1", monitor.Name, 1, "sha1")
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(append(repositoryMonitorControllerObjects(monitor, secret), firstTask)...).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db, GitHubAPIBaseURL: server.URL}
	finding := ledgerFinding("f-pass-1", "P2", "a.go", 1, "Finding pass-1")
	finding.FirstHead, finding.FirstReview = "sha1", "pass-1"
	findingsJSON, err := repositoryMonitorReviewFindingsJSON([]repositoryMonitorReviewFinding{finding})
	if err != nil {
		t.Fatal(err)
	}
	first := &store.ReviewRecord{ID: "pass-1", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: "sha1", TaskName: firstTask.Name, TaskNamespace: monitor.Namespace, Verdict: repositoryMonitorReviewVerdictPassed, FindingsJSON: findingsJSON}
	if err := db.CreateReviewRecord(ctx, first); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1, State: repositoryMonitorItemStateOpen, HeadSHA: "sha1", BaseBranch: "main"}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, first, ""); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if _, created, _, err := r.processPullRequestInventoryRun(ctx, monitor, &store.MonitorRun{ID: "poll", TargetKind: repositoryMonitorPullRequestKind}, "orka-agents", "orka"); err != nil || created != 1 {
		t.Fatalf("the due pass waited for green CI: created=%d err=%v", created, err)
	}
}

func TestRepositoryMonitorReviewBodyFitsManyFindings(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	record := &store.ReviewRecord{ID: "review-many", HeadSHA: "head1", Verdict: repositoryMonitorReviewVerdictNeedsChanges, Summary: "Many findings."}
	findings := make([]repositoryMonitorReviewFinding, 0, 60)
	for i := range 60 {
		finding := ledgerFinding(fmt.Sprintf("f-%02d", i), "P1", "a.go", int64(i+1), fmt.Sprintf("Finding %02d", i))
		finding.FirstHead = "head1"
		finding.Body = strings.Repeat("b", repositoryMonitorReviewFindingMaxRunes)
		finding.Recommendation = strings.Repeat("r", repositoryMonitorReviewFindingMaxRunes)
		findings = append(findings, finding)
	}
	for _, art := range []repositoryMonitorCommentArt{{}, newRepositoryMonitorCommentArt("https://orka.example.orka.ai/bot")} {
		body := renderRepositoryMonitorReviewBody(art, monitor, &store.MonitorItem{Number: 1}, nil, record, "publish-1", findings)
		if len(body) > repositoryMonitorReviewBodyMaxBytes {
			t.Fatalf("body is %d bytes, over the %d-byte limit", len(body), repositoryMonitorReviewBodyMaxBytes)
		}
		if !strings.Contains(body, "Finding 59") || !strings.Contains(body, "are shown by title only and 0 are omitted") || !strings.Contains(body, "**Suggested fix:**\n\n  r") {
			t.Fatalf("body does not shorten findings past the budget:\n%s", body[len(body)-2000:])
		}
	}
}

func TestRepositoryMonitorRepeatInsideChangesBringsAFindingIntoThem(t *testing.T) {
	t.Parallel()
	outside := ledgerFinding("f-outside", "P2", "a.go", 40, "Missing error check")
	outside.OutsideChanges = true
	plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "review-old", HeadSHA: "old"}, Ledger: []repositoryMonitorReviewFinding{outside}}
	changed := repositoryMonitorChangedLines{"a.go": {{1, 5}}}
	review := &repositoryMonitorReviewResult{Verdict: repositoryMonitorReviewVerdictPassed, Findings: []repositoryMonitorReviewFinding{{Priority: "P2", File: "a.go", Line: 3, Title: "Missing error check"}}}
	ledger := repositoryMonitorMergeFindingLedger(plan, review, "new", "review-new", changed)
	if len(ledger) != 1 || ledger[0].ID != "f-outside" || ledger[0].OutsideChanges {
		t.Fatalf("ledger = %+v, want the open finding kept and brought inside the changes", ledger)
	}
	review.Findings[0].Line = 30
	if ledger := repositoryMonitorMergeFindingLedger(plan, review, "new", "review-new", changed); len(ledger) != 1 || !ledger[0].OutsideChanges {
		t.Fatalf("ledger = %+v, want a repeat outside the changes to leave coverage alone", ledger)
	}
}

func TestRepositoryMonitorSensitiveFindingDoesNotTaintLaterHeads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	scheme := runtime.NewScheme()
	if err := corev1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "sensitive-chain", Namespace: "default", UID: types.UID("uid-sensitive-chain")}, Spec: corev1alpha1.RepositoryMonitorSpec{RepoURL: repositoryMonitorTestRepoURL, Branch: "main", Agents: corev1alpha1.RepositoryMonitorAgents{Reviewer: &corev1alpha1.AgentReference{Name: "reviewer"}}}}
	if err := db.CreateReviewRecord(ctx, &store.ReviewRecord{ID: "sensitive-base", MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: 8, HeadSHA: "h1", Verdict: repositoryMonitorReviewVerdictSecuritySensitive, SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive,
		FindingsJSON: `[{"id":"f-s","priority":"P1","file":"auth.go","line":9,"title":"Token logged","status":"open","securitySensitive":true}]`}); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, Store: db, ResultStore: db}
	ingest := func(name, head, base, verdict string, mutate func(map[string]any)) *store.ReviewRecord {
		t.Helper()
		task := repositoryMonitorReviewIngestTestTask(name, monitor.Name, 8, head)
		setRepositoryMonitorTestFollowUp(t, db, task, repositoryMonitorReviewModeIncremental, base)
		if err := cl.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		if err := db.SaveResult(ctx, "default", task.Name, repositoryMonitorReviewResultEnvelopeWith(t, 8, head, verdict, mutate)); err != nil {
			t.Fatal(err)
		}
		item := &store.MonitorItem{MonitorNamespace: "default", MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, ItemKey: "8", Number: 8, State: repositoryMonitorItemStateOpen, HeadSHA: head, BaseBranch: "main", LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: task.Name}
		if err := db.UpsertMonitorItem(ctx, item); err != nil {
			t.Fatal(err)
		}
		if handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, task); err != nil || !handled {
			t.Fatalf("ingest %s = (%v, %v)", name, handled, err)
		}
		record, err := db.GetReviewRecord(ctx, "default", repositoryMonitorReviewRecordID(task))
		if err != nil {
			t.Fatal(err)
		}
		return record
	}

	fixHead := ingest("fix-head", "h2", "sensitive-base", repositoryMonitorReviewVerdictNeedsChanges, func(payload map[string]any) {
		payload["previousFindings"] = []map[string]any{{"id": "f-s", "status": "fixed"}}
	})
	if fixHead.Verdict != repositoryMonitorReviewVerdictNeedsChanges || fixHead.SecurityStatus != repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("fix head = verdict %q security %q, want needs_changes kept private as security_sensitive", fixHead.Verdict, fixHead.SecurityStatus)
	}
	loaded, err := repositoryMonitorLedgerFromRecord(fixHead)
	if err != nil {
		t.Fatal(err)
	}
	newFindingID := ""
	for _, finding := range loaded {
		if finding.ID == "f-s" {
			if !finding.SecuritySensitive {
				t.Fatalf("finding resolved at the fix head lost its restriction: %+v", finding)
			}
			continue
		}
		newFindingID = finding.ID
		if finding.SecuritySensitive {
			t.Fatalf("finding raised by a clear review loaded as security-sensitive: %+v", finding)
		}
	}
	if newFindingID == "" {
		t.Fatalf("fix head ledger = %+v, want the new finding", loaded)
	}

	stillOpen := ingest("still-open", "h3", fixHead.ID, repositoryMonitorReviewVerdictNeedsChanges, nil)
	if stillOpen.Verdict != repositoryMonitorReviewVerdictNeedsChanges || stillOpen.SecurityStatus == repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("next head = verdict %q security %q, want a publishable needs_changes review", stillOpen.Verdict, stillOpen.SecurityStatus)
	}

	clean := ingest("clean", "h4", stillOpen.ID, repositoryMonitorReviewVerdictPassed, func(payload map[string]any) {
		payload["previousFindings"] = []map[string]any{{"id": newFindingID, "status": "fixed"}}
	})
	if clean.Verdict != repositoryMonitorReviewVerdictPassed || clean.SecurityStatus == repositoryMonitorReviewVerdictSecuritySensitive {
		t.Fatalf("clean head = verdict %q security %q, want a publishable passed review", clean.Verdict, clean.SecurityStatus)
	}
}

func TestRepositoryMonitorLedgerFromRecordKeepsPerFindingSensitivity(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-new", HeadSHA: "new", Verdict: repositoryMonitorReviewVerdictSecuritySensitive, SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive, FindingsJSON: `[` +
		`{"id":"f-s","priority":"P1","title":"Token logged","status":"open","securitySensitive":true},` +
		`{"id":"f-plain","priority":"P2","title":"Typo","status":"open"}]`}
	loaded, err := repositoryMonitorLedgerFromRecord(record)
	if err != nil || len(loaded) != 2 || !loaded[0].SecuritySensitive || loaded[1].SecuritySensitive {
		t.Fatalf("loaded = %+v err=%v, want only the finding marked sensitive restricted", loaded, err)
	}
	loaded[0].Status = repositoryMonitorFindingStatusFixed
	loaded[0].ResolvedHead = "newer"
	if repositoryMonitorLedgerSecuritySensitive(loaded) {
		t.Fatalf("ledger = %+v, want no restriction once the sensitive finding is fixed", loaded)
	}
}

func TestRepositoryMonitorLedgerFromUnmarkedSensitiveRecordStaysRestricted(t *testing.T) {
	t.Parallel()
	record := &store.ReviewRecord{ID: "review-legacy", HeadSHA: "legacy", Verdict: repositoryMonitorReviewVerdictNeedsChanges, SecurityStatus: repositoryMonitorReviewVerdictSecuritySensitive,
		FindingsJSON: `[{"priority":"P1","file":"auth.go","line":9,"title":"Token logged"}]`}
	loaded, err := repositoryMonitorLedgerFromRecord(record)
	if err != nil || len(loaded) != 1 || !loaded[0].SecuritySensitive || !repositoryMonitorLedgerSecuritySensitive(loaded) {
		t.Fatalf("loaded = %+v err=%v, want the unmarked finding of a security-sensitive record restricted", loaded, err)
	}
}

func TestRepositoryMonitorMergeFindingLedgerKeepsAlreadyRaisedOnRepeat(t *testing.T) {
	t.Parallel()
	previous := []repositoryMonitorReviewFinding{{ID: "f-open", Priority: "P1", File: "a.go", Line: 10, Title: "Error ignored", Status: repositoryMonitorFindingStatusOpen, FirstHead: "old", FirstReview: "review-old"}}
	review := &repositoryMonitorReviewResult{Findings: []repositoryMonitorReviewFinding{{Priority: "P1", File: "a.go", Line: 10, Title: "Error ignored", AlreadyRaised: "T-human", AlreadyRaisedURL: "https://github.com/orka-agents/orka/pull/1#discussion_r1"}}}
	ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Ledger: previous}, review, "new", "review-new", nil)
	if len(ledger) != 1 || ledger[0].ID != "f-open" || ledger[0].AlreadyRaised != "T-human" || ledger[0].AlreadyRaisedURL == "" {
		t.Fatalf("ledger = %+v, want the repeated finding to carry alreadyRaised", ledger)
	}
}

func TestRepositoryMonitorMergeFindingLedgerClearsStaleAlreadyRaisedOnRepeat(t *testing.T) {
	t.Parallel()
	previous := []repositoryMonitorReviewFinding{{ID: "f-open", Priority: "P1", File: "a.go", Line: 10, Title: "Error ignored", Status: repositoryMonitorFindingStatusOpen, FirstHead: "old", FirstReview: "review-old", AlreadyRaised: "T-gone", AlreadyRaisedURL: "https://github.com/orka-agents/orka/pull/1#discussion_r1"}}
	review := &repositoryMonitorReviewResult{Findings: []repositoryMonitorReviewFinding{{Priority: "P1", File: "a.go", Line: 10, Title: "Error ignored"}}}
	ledger := repositoryMonitorMergeFindingLedger(repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Ledger: previous}, review, "new", "review-new", nil)
	if len(ledger) != 1 || ledger[0].AlreadyRaised != "" || ledger[0].AlreadyRaisedURL != "" {
		t.Fatalf("ledger = %+v, want stale alreadyRaised cleared", ledger)
	}
}
