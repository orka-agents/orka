package controller

import (
	"fmt"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store"
)

func repositoryMonitorReviewPromptPrefix(t *testing.T, prompt string) string {
	t.Helper()
	prefix, _, ok := strings.Cut(prompt, "\nInput:\n")
	if !ok {
		t.Fatalf("review prompt has no input marker")
	}
	return prefix
}

func TestRepositoryMonitorReviewPromptPrefixStableAcrossTasksOnSameHead(t *testing.T) {
	t.Parallel()
	monitor := repositoryMonitorInventoryTestMonitor()
	files := make([]repositoryMonitorPullRequestFileResponse, 0, 12)
	for i := range 12 {
		files = append(files, repositoryMonitorPullRequestFileResponse{Filename: fmt.Sprintf("f%02d.go", i), Status: "added", Additions: 3000, Patch: "@@ -0,0 +1,3000 @@\n" + strings.Repeat("+line of code\n", 3000)})
	}
	base := &store.ReviewRecord{ID: "accepted", HeadSHA: "head"}
	short := []repositoryMonitorReviewFinding{ledgerFinding("f-1", "P1", "a.go", 3, "Open bug")}
	long := make([]repositoryMonitorReviewFinding, 0, 40)
	for i := range 40 {
		f := ledgerFinding(fmt.Sprintf("f-%02d", i), "P2", "a.go", int64(i+1), "Bug")
		f.Body = strings.Repeat("x", 1500)
		long = append(long, f)
	}
	build := func(title, mergeable string, labels []string, plan repositoryMonitorReviewPlan) string {
		pr := repositoryMonitorPullRequest{Number: 7, Title: title, Labels: labels, MergeableState: mergeable, BaseSHA: "base", HeadSHA: "head"}
		reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
		return buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, reviewContext, plan)
	}
	first := build("Title", "unknown", nil, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull})
	prefix := repositoryMonitorReviewPromptPrefix(t, first)
	if _, ok := repositoryMonitorReviewPromptContext(prefix + "\nInput:\n"); !ok {
		t.Fatal("diff context is not part of the stable prefix")
	}
	for name, prompt := range map[string]string{
		"edited title and labels": build("Retitled", "clean", []string{"bug"}, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}),
		"same-head one finding":   build("Title", "behind", nil, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: short}),
		"same-head many findings": build("Title", "clean", nil, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: long}),
	} {
		if got := repositoryMonitorReviewPromptPrefix(t, prompt); got != prefix {
			t.Fatalf("%s: stable prefix differs (len %d vs %d)", name, len(got), len(prefix))
		}
	}
	if first == build("Retitled", "clean", nil, repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}) {
		t.Fatal("per-Task values do not reach the prompt tail")
	}
}
