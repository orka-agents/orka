package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

const testRepositoryMonitorRepo = "orka-agents/orka"

func (r *RepositoryMonitorReconciler) buildRepositoryMonitorRepairPrompt(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, intent string, pr repositoryMonitorPullRequest, item *store.MonitorItem) (string, error) {
	var ciInput *repositoryMonitorRepairCIInput
	if intent == repositoryMonitorCommandIntentFixCI {
		input := r.buildRepositoryMonitorRepairCIInput(ctx, monitor, testRepositoryMonitorRepo, pr)
		ciInput = &input
	}
	return r.buildRepositoryMonitorRepairPromptWithCI(ctx, monitor, intent, testRepositoryMonitorRepo, pr, item, ciInput)
}

func TestRepositoryMonitorRepairPromptPrioritizesBoundedReviewEvidence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, _ := repositoryMonitorInventoryTestObjects("compact-repair-evidence")
	monitor.Spec.Review.BlockingPriority = "P2"
	r := &RepositoryMonitorReconciler{Store: db}
	pr := repositoryMonitorPullRequest{Number: 31, HeadSHA: "head"}
	item := &store.MonitorItem{LastReviewID: "repair-evidence"}
	findings := []repositoryMonitorReviewFinding{
		{ID: "f-outside", Priority: "P2", OutsideChanges: true, Title: "Out-of-scope concern", Body: strings.Repeat("Unrelated note. ", 800)},
		{ID: "f-fixed", Priority: "P0", Title: "Closed critical finding", Status: repositoryMonitorFindingStatusFixed},
		{ID: "f-sensitive", Priority: "P3", Title: "Sensitive concern", SecuritySensitive: true},
		{
			ID: "f-late", Priority: "P2", Title: "Late blocker", File: "internal/処理.go", Line: 42,
			Body:           "Check \"<界>\" and the path \\fixtures.\n" + strings.Repeat("検証界", 3000),
			Recommendation: "Handle the error in this file and sibling.go:27.",
		},
	}
	review := &store.ReviewRecord{
		ID: item.LastReviewID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: pr.Number, HeadSHA: pr.HeadSHA, Summary: strings.Repeat("Long review summary. ", 900),
		FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings), ValidationEvidence: "validation still present",
	}
	if err := db.CreateReviewRecord(ctx, review); err != nil {
		t.Fatal(err)
	}
	prompt, err := r.buildRepositoryMonitorRepairPromptWithCI(ctx, monitor, repositoryMonitorCommandIntentFix, testRepositoryMonitorRepo, pr, item, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := repositoryMonitorRepairPromptInput(prompt)
	if !ok || !repositoryMonitorRepairPromptForAttempt(prompt, repositoryMonitorCommandIntentFix, pr.HeadSHA) ||
		!repositoryMonitorRepairPromptInstructionsMatch(prompt, repositoryMonitorCommandIntentFix) {
		t.Fatal("repair prompt no longer matches its attempt")
	}
	var serialized string
	if err := json.Unmarshal(payload["reviewEvidence"], &serialized); err != nil {
		t.Fatal(err)
	}
	evidence := parseRepositoryMonitorRepairTestEvidence(t, serialized)
	if len(evidence.Findings) < 2 || evidence.Findings[0].ID != "f-sensitive" || !evidence.Findings[0].SecuritySensitive || evidence.Findings[0].Blocking {
		t.Fatal("security-sensitive non-blocker was not prioritized")
	}
	blocker := evidence.Findings[1]
	if blocker.ID != "f-late" || blocker.Priority != "P2" || blocker.Title != "Late blocker" || !blocker.Blocking ||
		blocker.File != findings[3].File || blocker.Line != 42 || blocker.Recommendation != findings[3].Recommendation ||
		!blocker.Truncated || !strings.HasPrefix(blocker.Body, "Check \"<界>\" and the path \\fixtures.\n検証界") {
		t.Fatal("late blocking finding lost its identity, location, or actionable details")
	}
	if evidence.OmittedFindings != 1 || evidence.OmittedBlockingFindings != 0 || !evidence.SummaryTruncated ||
		strings.Contains(serialized, "f-fixed") || !strings.Contains(prompt, "validation still present") {
		t.Fatal("prompt misstated omissions, included a closed finding, or dropped validation")
	}
}

func TestRepositoryMonitorRepairReviewEvidenceReportsOmittedBlockers(t *testing.T) {
	t.Parallel()
	const total = 250
	findings := make([]repositoryMonitorReviewFinding, 0, total)
	for i := range total {
		findings = append(findings, repositoryMonitorReviewFinding{
			ID: fmt.Sprintf("f-%03d", i), Priority: "P1", SecuritySensitive: i < total/2, Title: "Incorrect result for large inputs",
		})
	}
	record := &store.ReviewRecord{FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings)}
	evidence := parseRepositoryMonitorRepairTestEvidence(t, renderRepositoryMonitorRepairReviewEvidence(corev1alpha1.RepositoryMonitorSpec{}, record))
	shownSensitive := 0
	for _, finding := range evidence.Findings {
		if !finding.Blocking {
			t.Fatal("default P1 blocker was not marked blocking")
		}
		if finding.SecuritySensitive {
			shownSensitive++
		}
	}
	if shownSensitive == 0 || shownSensitive >= total/2 ||
		evidence.OmittedBlockingFindings != total-len(evidence.Findings) ||
		evidence.OmittedFindings != evidence.OmittedBlockingFindings || evidence.OmittedSecuritySensitiveFindings != total/2-shownSensitive {
		t.Fatal("omission counts do not account for all truncated blocker and security-sensitive records")
	}
}

func TestRepositoryMonitorRepairReviewEvidenceSharesDetailAcrossBlockers(t *testing.T) {
	t.Parallel()
	findings := []repositoryMonitorReviewFinding{
		{ID: "f-first", Priority: "P1", Title: "Retry loop overruns", Body: strings.Repeat("The retry loop does not stop on cancellation. ", 300)},
		{ID: "f-second", Priority: "P1", Title: "Missing error handling", Body: "Commit failures are ignored.", Recommendation: "Return the commit error to the caller."},
	}
	record := &store.ReviewRecord{FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings)}
	evidence := parseRepositoryMonitorRepairTestEvidence(t, renderRepositoryMonitorRepairReviewEvidence(corev1alpha1.RepositoryMonitorSpec{}, record))
	if len(evidence.Findings) != 2 || evidence.OmittedBlockingFindings != 0 {
		t.Fatal("repair evidence omitted a blocker")
	}
	first, second := evidence.Findings[0], evidence.Findings[1]
	if first.ID != "f-first" || !first.Truncated || !strings.Contains(first.Body, "does not stop on cancellation") {
		t.Fatal("first blocker did not retain useful truncated detail")
	}
	if second.ID != "f-second" || second.Truncated || second.Body != findings[1].Body || second.Recommendation != findings[1].Recommendation {
		t.Fatal("first blocker's long body crowded out the second blocker's diagnostic or recommendation")
	}
}

func TestRepositoryMonitorRepairReviewEvidencePreservesLiteralPaths(t *testing.T) {
	t.Parallel()
	const line = 23
	for _, tt := range []struct {
		name, path string
		wantPath   bool
	}{
		{name: "scoped package", path: "packages/@scope/name.go", wantPath: true},
		{name: "literal spaces", path: "packages/ name.go ", wantPath: true},
		{name: "control character", path: "packages/na\tme.go"},
		{name: "carriage return", path: "packages/na\rme.go"},
		{name: "credential", path: "packages/ghp_" + strings.Repeat("A", 36) + "/name.go"},
		{name: "oversized path", path: strings.Repeat("subdir/", 100) + "name.go"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings := []repositoryMonitorReviewFinding{{ID: "f-path", Priority: "P1", File: tt.path, Line: line, Title: "Handle missing result"}}
			record := &store.ReviewRecord{FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings)}
			evidence := parseRepositoryMonitorRepairTestEvidence(t, renderRepositoryMonitorRepairReviewEvidence(corev1alpha1.RepositoryMonitorSpec{}, record))
			if len(evidence.Findings) != 1 {
				t.Fatal("repair evidence lost the finding")
			}
			got := evidence.Findings[0]
			if tt.wantPath {
				if got.File != tt.path || got.Line != line {
					t.Fatal("repair evidence changed a literal file location")
				}
			} else if got.File != "" || got.Line != 0 || !got.Truncated {
				t.Fatal("repair evidence presented an unsafe or altered path as a literal file location")
			}
		})
	}
}

func TestRepositoryMonitorRepairReviewEvidenceReservesDetailsUnderPressure(t *testing.T) {
	t.Parallel()
	const recommendation = "Return ctx.Err()."
	for _, tt := range []struct {
		name       string
		total      int
		mustAllFit bool
	}{
		{name: "room after compacting locations", total: 40, mustAllFit: true},
		{name: "not enough room for every identity", total: 160},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings := make([]repositoryMonitorReviewFinding, 0, tt.total)
			for i := range tt.total {
				findings = append(findings, repositoryMonitorReviewFinding{
					ID: fmt.Sprintf("f-%03d", i), Priority: "P1", Title: "Work continues after cancellation",
					File: "configs/" + strings.Repeat("internal/", 27) + "worker.go", Line: 42,
					Body: "Cancellation is ignored.", Recommendation: recommendation,
				})
			}
			record := &store.ReviewRecord{FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings)}
			evidence := parseRepositoryMonitorRepairTestEvidence(t, renderRepositoryMonitorRepairReviewEvidence(corev1alpha1.RepositoryMonitorSpec{}, record))
			omitted := 0
			for _, finding := range evidence.Findings {
				if finding.Body == "" && finding.Recommendation == "" {
					if !finding.DetailsOmitted {
						t.Fatalf("finding %q lost all detail without saying so", finding.ID)
					}
					omitted++
				} else if tt.mustAllFit && finding.Recommendation != recommendation {
					t.Fatalf("finding %q lost its short recommendation", finding.ID)
				}
			}
			if tt.mustAllFit && (len(evidence.Findings) != tt.total || omitted != 0) {
				t.Fatal("repair evidence spent its budget on locations instead of preserving blocker identities and details")
			}
			if !tt.mustAllFit && (omitted == 0 || evidence.OmittedBlockingFindings != tt.total-len(evidence.Findings)) {
				t.Fatal("repair evidence did not account for missing blocker identities and details")
			}
		})
	}
}

func TestRepositoryMonitorRepairReviewEvidenceSanitizesLegacyAndMalformedRecords(t *testing.T) {
	t.Parallel()
	token := "ghp_" + strings.Repeat("A", 36)
	finding := repositoryMonitorReviewFinding{Priority: "P1", Title: "Handle nil", File: "worker.go", Line: 25,
		Body: "The result is unset. Also check sibling.go:19.", Recommendation: "Do not repeat " + token}
	review := &store.ReviewRecord{ID: "review", Summary: "Review @reader\n/approve\n<!-- hidden -->",
		FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, []repositoryMonitorReviewFinding{finding})}
	spec := corev1alpha1.RepositoryMonitorSpec{}
	encoded := renderRepositoryMonitorRepairReviewEvidence(spec, review)
	evidence := parseRepositoryMonitorRepairTestEvidence(t, encoded)
	if len(evidence.Findings) != 1 || evidence.OmittedFindings != 0 || evidence.SummaryTruncated {
		t.Fatal("small legacy finding was lost or truncated")
	}
	got := evidence.Findings[0]
	if got.ID != repositoryMonitorFindingID(review.ID, 0, finding) || got.Body != finding.Body || got.Truncated ||
		strings.Contains(encoded, token) || !strings.Contains(got.Recommendation, "[REDACTED]") {
		t.Fatal("legacy identifying details were lost or unsafe text was retained")
	}
	for _, want := range []string{"@\u200breader", "\u200b/approve", "<\u200b!-- hidden --\u200b>"} {
		if !strings.Contains(evidence.Summary, want) {
			t.Fatal("review summary did not neutralize active text")
		}
	}
	review.FindingsJSON = `[{"title":"broken evidence"`
	encoded = renderRepositoryMonitorRepairReviewEvidence(spec, review)
	evidence = parseRepositoryMonitorRepairTestEvidence(t, encoded)
	if !evidence.FindingsUnavailable || len(evidence.Findings) != 0 || evidence.Summary == "" || strings.Contains(encoded, "broken evidence") {
		t.Fatal("malformed evidence did not degrade safely")
	}
}

func encodeRepositoryMonitorRepairTestFindings(t *testing.T, findings []repositoryMonitorReviewFinding) string {
	t.Helper()
	encoded, err := repositoryMonitorReviewFindingsJSON(findings)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func parseRepositoryMonitorRepairTestEvidence(t *testing.T, encoded string) struct {
	repositoryMonitorRepairReviewEvidence
	Findings []repositoryMonitorRepairFinding `json:"findings"`
} {
	t.Helper()
	if !utf8.ValidString(encoded) || utf8.RuneCountInString(encoded) > repositoryMonitorValidationEvidenceLimit {
		t.Fatal("repair evidence exceeded its rune budget or contained invalid UTF-8")
	}
	var evidence struct {
		repositoryMonitorRepairReviewEvidence
		Findings []repositoryMonitorRepairFinding `json:"findings"`
	}
	if err := json.Unmarshal([]byte(encoded), &evidence); err != nil {
		t.Fatalf("repair evidence is not valid JSON: %v", err)
	}
	return evidence
}

func TestRepositoryMonitorRepairPromptDeliversEveryRecommendationInCrowdedReview(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := setupControllerSQLiteStore(t)
	monitor, _ := repositoryMonitorInventoryTestObjects("crowded-repair-evidence")
	r := &RepositoryMonitorReconciler{Store: db}
	pr := repositoryMonitorPullRequest{Number: 32, HeadSHA: "head"}
	item := &store.MonitorItem{LastReviewID: "crowded-evidence"}
	const count = 4
	findings := make([]repositoryMonitorReviewFinding, 0, count)
	for i := range count {
		findings = append(findings, repositoryMonitorReviewFinding{
			ID: fmt.Sprintf("f-%d", i), Priority: "P1", File: fmt.Sprintf("internal/pkg%d/handler.go", i), Line: int64(10 + i),
			Title:          fmt.Sprintf("Blocker %d", i),
			Body:           strings.Repeat("The handler ignores a failed write and reports success. ", 42),
			Recommendation: fmt.Sprintf("Return the write error from handler %d.", i),
		})
	}
	review := &store.ReviewRecord{
		ID: item.LastReviewID, MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
		Number: pr.Number, HeadSHA: pr.HeadSHA, Summary: strings.Repeat("s", 2000),
		FindingsJSON: encodeRepositoryMonitorRepairTestFindings(t, findings),
	}
	if err := db.CreateReviewRecord(ctx, review); err != nil {
		t.Fatal(err)
	}
	prompt, err := r.buildRepositoryMonitorRepairPromptWithCI(ctx, monitor, repositoryMonitorCommandIntentFix, testRepositoryMonitorRepo, pr, item, nil)
	if err != nil {
		t.Fatal(err)
	}
	payload, ok := repositoryMonitorRepairPromptInput(prompt)
	if !ok {
		t.Fatal("repair prompt has no input")
	}
	var serialized string
	if err := json.Unmarshal(payload["reviewEvidence"], &serialized); err != nil {
		t.Fatal(err)
	}
	for _, finding := range findings {
		if !strings.Contains(serialized, finding.Recommendation) {
			t.Fatalf("recommendation %q was not delivered", finding.Recommendation)
		}
	}
	evidence := parseRepositoryMonitorRepairTestEvidence(t, serialized)
	if len(evidence.Findings) != count || evidence.OmittedFindings != 0 || evidence.OmittedBlockingFindings != 0 {
		t.Fatal("a blocker was omitted")
	}
}
