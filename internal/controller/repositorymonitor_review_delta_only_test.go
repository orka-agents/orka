package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

func deltaOnlyTestFiles(count, lines int) []repositoryMonitorPullRequestFileResponse {
	files := make([]repositoryMonitorPullRequestFileResponse, 0, count)
	for i := range count {
		var patch strings.Builder
		fmt.Fprintf(&patch, "@@ -1,0 +1,%d @@\n", lines)
		for l := range lines {
			fmt.Fprintf(&patch, "+new line %d of file %d\n", l, i)
		}
		files = append(files, repositoryMonitorPullRequestFileResponse{Filename: fmt.Sprintf("pkg/f%02d.go", i), Status: "modified", Additions: lines, Patch: patch.String()})
	}
	return files
}

func deltaOnlyTestMonitor(mode string) *corev1alpha1.RepositoryMonitor {
	monitor := repositoryMonitorInventoryTestMonitor()
	monitor.Spec.Review.IncrementalContext = mode
	return monitor
}

func deltaOnlyTestPrompt(t *testing.T, mode string, files, delta []repositoryMonitorPullRequestFileResponse) string {
	t.Helper()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	reviewContext.MergeBaseSHA = "ancestor"
	plan := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: "reviewed"},
		Ledger: []repositoryMonitorReviewFinding{ledgerFinding("f-open", "P1", "pkg/f00.go", 3, "Open bug")}, Delta: delta,
		BaseRawPatches: reviewContext.RawPatches, BaseSHA: reviewContext.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(reviewContext), DeltaChangedLines: repositoryMonitorCompareChangedLines(delta),
	}
	return buildRepositoryMonitorReviewPrompt(deltaOnlyTestMonitor(mode), "orka-agents", "orka", pr, reviewContext, plan)
}

func TestRepositoryMonitorDeltaOnlyContextBoundsFollowUpPrompt(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(40, 120)
	changed := files[7]
	delta := []repositoryMonitorPullRequestFileResponse{{Filename: changed.Filename, Status: "modified", Additions: 2, Deletions: 1, Patch: "@@ -5,2 +5,3 @@\n-a\n+b\n+c\n d"}}

	full := deltaOnlyTestPrompt(t, "", files, delta)
	deltaOnly := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, delta)
	t.Logf("follow-up prompt bytes: full=%d deltaOnly=%d", len(full), len(deltaOnly))
	if len(deltaOnly)*5 > len(full) {
		t.Fatalf("deltaOnly prompt is %d bytes, want at most a fifth of the full prompt (%d)", len(deltaOnly), len(full))
	}
	if limit := 40 << 10; len(deltaOnly) > limit {
		t.Fatalf("deltaOnly prompt is %d bytes, want at most %d", len(deltaOnly), limit)
	}

	embedded, ok := repositoryMonitorReviewPromptContext(deltaOnly)
	if !ok {
		t.Fatal("deltaOnly pull request context does not parse")
	}
	if len(embedded.Files) != len(files) || embedded.ChangedFileCount != len(files) {
		t.Fatalf("deltaOnly context lists %d of %d changed files (count %d)", len(embedded.Files), len(files), embedded.ChangedFileCount)
	}
	for i, file := range embedded.Files {
		want := files[i]
		if file.Path != want.Filename || file.Status != want.Status || file.Additions != want.Additions || file.Deletions != want.Deletions {
			t.Fatalf("file %d metadata = %+v, want path %s status %s +%d -%d", i, file, want.Filename, want.Status, want.Additions, want.Deletions)
		}
		if file.Path == changed.Filename {
			if file.Patch == "" || file.PatchOmitted != "" {
				t.Fatalf("file changed since the last review lost its patch: %+v", file)
			}
			continue
		}
		if file.Patch != "" || file.PatchOmitted != repositoryMonitorReviewContextPatchIncremental {
			t.Fatalf("unchanged file %s = patch %d bytes, omitted %q, want an incremental omission", file.Path, len(file.Patch), file.PatchOmitted)
		}
	}
	if embedded.Truncated.Files || embedded.Truncated.Bytes {
		t.Fatalf("deltaOnly context is marked truncated: %+v", embedded.Truncated)
	}
	if reason := repositoryMonitorReviewVerdictGateReason(deltaOnly, repositoryMonitorReviewVerdictPassed); reason != "" {
		t.Fatalf("deltaOnly follow-up cannot pass: %s", reason)
	}
	if got, ok := repositoryMonitorReviewPromptDelta(deltaOnly); !ok || len(got.Files) != 1 || got.Files[0].Patch == "" {
		t.Fatalf("deltaOnly follow-up lost the delta patch: ok=%v %+v", ok, got.Files)
	}
	if !strings.Contains(deltaOnly, "read them from the checkout") || !strings.Contains(deltaOnly, `"patchOmitted": "incremental"`) {
		t.Fatal("deltaOnly prompt does not point the reviewer at the checkout")
	}
	if strings.Contains(full, "patchOmitted\": \"incremental") || strings.Contains(full, "read them from the checkout") {
		t.Fatal("default follow-up prompt carries deltaOnly markers")
	}
}

func TestRepositoryMonitorDeltaOnlyContextFallsBackToFullContext(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(10, 40)
	small := []repositoryMonitorPullRequestFileResponse{{Filename: files[0].Filename, Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}}
	deltaOnly := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, small)
	if !strings.Contains(deltaOnly, "read them from the checkout") {
		t.Fatal("fixture did not trigger deltaOnly")
	}

	large := files[:4]
	prompt := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, large)
	if want := deltaOnlyTestPrompt(t, "", files, large); prompt != want {
		t.Fatal("a delta touching a large share of the pull request did not keep the default prompt")
	}
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok {
		t.Fatal("context does not parse")
	}
	for _, file := range embedded.Files {
		if file.Patch == "" || file.PatchOmitted != "" {
			t.Fatalf("large delta dropped the patch of %s (omitted %q)", file.Path, file.PatchOmitted)
		}
	}
	if strings.Contains(prompt, "read them from the checkout") {
		t.Fatal("large delta carries the deltaOnly instruction")
	}

	truncated := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}, files)
	truncated.Truncated.Files = true
	if repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{}}, truncated, truncated) {
		t.Fatal("deltaOnly applies to a truncated context")
	}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", repositoryMonitorPullRequest{Number: 7, BaseSHA: "base"}, files)
	reviewContext.MergeBaseSHA = "ancestor"
	delta := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", repositoryMonitorPullRequest{Number: 7}, small)
	incremental := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{},
		BaseSHA: reviewContext.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(reviewContext), DeltaChangedLines: repositoryMonitorCompareChangedLines(small),
	}
	if !repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), incremental, reviewContext, delta) {
		t.Fatal("deltaOnly does not apply to a small complete delta")
	}
	for _, mode := range []string{repositoryMonitorReviewModeFull, repositoryMonitorReviewModeSameHead} {
		plan := incremental
		plan.Mode = mode
		if repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), plan, reviewContext, delta) {
			t.Fatalf("deltaOnly applies to a %s review", mode)
		}
	}
	truncatedDelta := delta
	truncatedDelta.Truncated.Files = true
	if repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), incremental, reviewContext, truncatedDelta) {
		t.Fatal("deltaOnly applies to a truncated delta")
	}
	if repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextFull), incremental, reviewContext, delta) {
		t.Fatal("deltaOnly applies when the monitor asks for the full context")
	}
}

func TestRepositoryMonitorDeltaOnlyContextKeepsRenamedDeltaFilePatch(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(10, 40)
	files[3].Filename, files[3].PreviousFilename, files[3].Status = "pkg/renamed.go", "pkg/f03.go", "renamed"
	delta := []repositoryMonitorPullRequestFileResponse{{Filename: "pkg/f03.go", Status: "removed", Deletions: 1, Patch: "@@ -1 +0,0 @@\n-a"}}
	prompt := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, delta)
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok {
		t.Fatal("context does not parse")
	}
	for _, file := range embedded.Files {
		if file.Path == "pkg/renamed.go" && file.Patch == "" {
			t.Fatal("renamed file lost its patch although its previous path changed since the last review")
		}
	}
}

func TestRepositoryMonitorDeltaOnlyContextRequiresTheBaseReviewToHaveSeenEveryFile(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(10, 40)
	small := []repositoryMonitorPullRequestFileResponse{{Filename: files[0].Filename, Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}}
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	reviewContext.MergeBaseSHA = "ancestor"
	delta := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, small)
	monitor := deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly)
	plan := func(baseFiles []repositoryMonitorReviewedFileKey) repositoryMonitorReviewPlan {
		return repositoryMonitorReviewPlan{
			Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{},
			BaseSHA: reviewContext.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: baseFiles, DeltaChangedLines: repositoryMonitorCompareChangedLines(small),
		}
	}
	reviewed := repositoryMonitorReviewContextReviewedFiles(reviewContext)
	if !repositoryMonitorReviewDeltaOnlyApplies(monitor, plan(reviewed), reviewContext, delta) {
		t.Fatal("deltaOnly does not apply when the base review saw every file")
	}
	if repositoryMonitorReviewDeltaOnlyApplies(monitor, plan(nil), reviewContext, delta) {
		t.Fatal("deltaOnly applies without a record of what the base review saw")
	}
	if repositoryMonitorReviewDeltaOnlyApplies(monitor, plan(slices.Delete(slices.Clone(reviewed), 4, 5)), reviewContext, delta) {
		t.Fatal("deltaOnly applies although the base review never saw a changed file outside the delta")
	}
	resized := slices.Clone(reviewed)
	resized[5].Additions++
	if repositoryMonitorReviewDeltaOnlyApplies(monitor, plan(resized), reviewContext, delta) {
		t.Fatal("deltaOnly applies although a file outside the delta changed size since the base review")
	}
}

func TestRepositoryMonitorDeltaOnlyContextChainsAcrossFollowUps(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(30, 60)
	first := []repositoryMonitorPullRequestFileResponse{{Filename: files[2].Filename, Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}}
	prompt := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, first)
	if !strings.Contains(prompt, "read them from the checkout") {
		t.Fatal("fixture did not trigger deltaOnly")
	}
	if reason := repositoryMonitorReviewVerdictGateReason(prompt, repositoryMonitorReviewVerdictPassed); reason != "" {
		t.Fatalf("deltaOnly review cannot be the base of the next follow-up: %s", reason)
	}
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok {
		t.Fatal("context does not parse")
	}
	baseFiles := repositoryMonitorReviewContextReviewedFiles(embedded)
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newest"}
	next := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	next.MergeBaseSHA = "ancestor"
	second := []repositoryMonitorPullRequestFileResponse{{Filename: files[9].Filename, Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}}
	delta := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, second)
	plan := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{},
		BaseSHA: embedded.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: baseFiles, DeltaChangedLines: repositoryMonitorCompareChangedLines(second),
	}
	if !repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), plan, next, delta) {
		t.Fatal("deltaOnly does not apply to a follow-up whose base review was itself deltaOnly")
	}
	monitor := deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly)
	for _, raw := range []bool{false, true} {
		plan.BaseRawPatches = raw
		result, _ := repositoryMonitorIncrementalReviewPromptContext(monitor, plan, next, delta)
		if result.Files[0].PatchOmitted != repositoryMonitorReviewContextPatchIncremental || result.RawPatches != raw {
			t.Fatalf("delta-only context did not preserve raw-patch provenance from previous review, raw=%t", raw)
		}
	}
	embedded.Files[0].PatchSHA256 = ""
	plan.BaseFiles = repositoryMonitorReviewContextReviewedFiles(embedded)
	if repositoryMonitorReviewDeltaOnlyApplies(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), plan, next, delta) {
		t.Fatal("deltaOnly applies to a legacy omission with no fingerprint")
	}
}

func TestRepositoryMonitorDeltaOnlyContextRequiresSameBaseAndPatch(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(3, 40)
	delta := []repositoryMonitorPullRequestFileResponse{{Filename: files[0].Filename, Status: "modified", Additions: 1, Deletions: 1, Patch: "@@ -1 +1 @@\n-a\n+b"}}
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	current.MergeBaseSHA = "ancestor"
	for _, scenario := range []struct {
		name            string
		previousSHA     string
		ancestorMoved   bool
		missingAncestor bool
		patchDrift      bool
	}{
		{name: "retarget with unchanged line counts", previousSHA: "old-base", patchDrift: true},
		{name: "different base with identical patch", previousSHA: "old-base"},
		{name: "missing base"},
		{name: "same path edited while merge base moves", previousSHA: pr.BaseSHA, ancestorMoved: true},
		{name: "legacy review without merge base", previousSHA: pr.BaseSHA, missingAncestor: true},
		{name: "moved merge base with same base tip", previousSHA: pr.BaseSHA, patchDrift: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			previous := current
			previous.BaseSHA = scenario.previousSHA
			previous.HeadSHA = "reviewed"
			previous.Files = slices.Clone(current.Files)
			if scenario.patchDrift {
				previous.Files[1].Patch = strings.Replace(previous.Files[1].Patch, "+new line 0", "+different new line 0", 1)
			}
			plan := repositoryMonitorReviewPlan{
				Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: previous.HeadSHA}, Delta: delta,
				BaseSHA: previous.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(previous), DeltaChangedLines: repositoryMonitorCompareChangedLines(delta),
			}
			if scenario.ancestorMoved {
				plan.MergeBaseSHA = "earlier-ancestor"
			}
			if scenario.missingAncestor {
				plan.MergeBaseSHA = ""
			}
			for _, setting := range []string{"", repositoryMonitorIncrementalContextFull, repositoryMonitorIncrementalContextDeltaOnly} {
				prompt := buildRepositoryMonitorReviewPrompt(deltaOnlyTestMonitor(setting), "orka-agents", "orka", pr, current, plan)
				if rendered, ok := repositoryMonitorReviewPromptPlan(prompt); !ok || rendered.Mode != repositoryMonitorReviewModeFull || !rendered.Rescan {
					t.Fatalf("review scope = %+v", rendered)
				}
				if _, ok := repositoryMonitorReviewPromptDelta(prompt); ok {
					t.Fatal("full rescan retained incremental instructions")
				}
				embedded, ok := repositoryMonitorReviewPromptContext(prompt)
				if !ok || len(embedded.Files) != len(files) {
					t.Fatal("prompt does not carry the complete pull request file list")
				}
				if file := embedded.Files[1]; file.Patch != current.Files[1].Patch || file.PatchOmitted != "" {
					t.Fatalf("prompt did not retain the current patch for %s", file.Path)
				}
			}
		})
	}
}

func TestRepositoryMonitorDeltaOnlyContextKeepsDeletionsOutsideDelta(t *testing.T) {
	t.Parallel()
	files := deltaOnlyTestFiles(10, 40)
	files[3].Deletions = 1
	files[3].Patch = "@@ -1 +1,40 @@\n-removed guard\n" + strings.Repeat("+new guard\n", 40)
	files[4].Status, files[4].Additions, files[4].Deletions = "removed", 0, 1
	files[4].Patch = "@@ -1 +0,0 @@\n-removed config\n"
	prompt := deltaOnlyTestPrompt(t, repositoryMonitorIncrementalContextDeltaOnly, files, files[:1])
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok || len(embedded.Files) != len(files) {
		t.Fatal("prompt lost file entries")
	}
	for _, index := range []int{3, 4} {
		if embedded.Files[index].Patch != files[index].Patch || embedded.Files[index].PatchOmitted != "" {
			t.Fatalf("prompt lost the deleted lines in %s", files[index].Filename)
		}
	}
	if file := embedded.Files[1]; file.Patch != "" || file.PatchOmitted != repositoryMonitorReviewContextPatchIncremental {
		t.Fatalf("unrelated covered patch %s was not omitted", file.Path)
	}
}

func TestRepositoryMonitorDeltaOnlyRejectsPerFileOmissions(t *testing.T) {
	t.Parallel()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	files := deltaOnlyTestFiles(10, 40)
	files[0].Status, files[1].Status = "added", "copied"
	current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	current.MergeBaseSHA = "ancestor"
	delta := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files[:1])
	monitor := deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly)
	plan := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{},
		BaseSHA: pr.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(current), DeltaChangedLines: files[0].Additions,
	}
	if !repositoryMonitorReviewDeltaOnlyApplies(monitor, plan, current, delta) {
		t.Fatal("fixture did not qualify for deltaOnly")
	}
	for _, omission := range []string{repositoryMonitorReviewContextPatchTruncated, repositoryMonitorReviewContextPatchCapped, repositoryMonitorReviewContextPatchUnavailable} {
		t.Run(omission, func(t *testing.T) {
			partial := func(original repositoryMonitorReviewContext, index int) repositoryMonitorReviewContext {
				original.Files = slices.Clone(original.Files)
				file := &original.Files[index]
				file.PatchOmitted = omission
				if omission != repositoryMonitorReviewContextPatchTruncated {
					file.Patch = ""
				}
				return repositoryMonitorReviewContextMarkUnreviewableOmissions(original)
			}
			incomplete := partial(current, 1)
			if incomplete.Truncated.Files || incomplete.Truncated.Bytes {
				t.Fatal("fixture did not isolate a per-file omission")
			}
			if repositoryMonitorReviewDeltaOnlyApplies(monitor, plan, incomplete, delta) {
				t.Fatal("accepted an omission in the current PR context")
			}
			if repositoryMonitorReviewDeltaOnlyApplies(monitor, plan, current, partial(delta, 0)) {
				t.Fatal("accepted an omission in the delta")
			}
			fromIncompleteBase := plan
			fromIncompleteBase.BaseFiles = repositoryMonitorReviewContextReviewedFiles(incomplete)
			if repositoryMonitorReviewDeltaOnlyApplies(monitor, fromIncompleteBase, current, delta) {
				t.Fatal("accepted an omission in the base")
			}
		})
	}
	current.Truncated.Bytes = true
	if repositoryMonitorReviewContextReviewedFiles(current) != nil {
		t.Fatal("recorded coverage from a byte-truncated base")
	}
}

func deltaOnlyNearBudgetFixture(t *testing.T, headroom, lastPatchPadding int) (repositoryMonitorPullRequest, repositoryMonitorReviewContext, repositoryMonitorReviewContext, repositoryMonitorReviewPlan) {
	t.Helper()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	files := deltaOnlyTestFiles(62, 1)
	deltaFiles := slices.Clone(files[:12])
	current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
	current.MergeBaseSHA = "ancestor"
	for index := range 11 {
		current.Files[index].Patch = "@@ -1,0 +1 @@\n+" + strings.Repeat("x", 60<<10)
	}
	last := &current.Files[len(current.Files)-1]
	last.Patch = strings.TrimSuffix(last.Patch, "\n") + strings.Repeat("x", lastPatchPadding) + "\n"
	since := pr
	since.BaseSHA = "reviewed"
	delta := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", since, deltaFiles)
	plan := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: since.BaseSHA},
		BaseSHA: pr.BaseSHA, Delta: deltaFiles, DeltaChangedLines: repositoryMonitorCompareChangedLines(deltaFiles),
	}
	fullInstructions := renderRepositoryMonitorFollowUpPrompt(plan, renderRepositoryMonitorReviewDelta(delta), false)
	remaining := repositoryMonitorReviewContextMaxBytes - len(fullInstructions) - repositoryMonitorReviewContextEncodedSize(current) - headroom
	if remaining <= 0 || remaining+len(current.Files[11].Patch) >= repositoryMonitorReviewContextMaxPatchBytes {
		t.Fatalf("fixture cannot fill the remaining budget with one patch: %d bytes", remaining)
	}
	current.Files[11].Patch = strings.TrimSuffix(current.Files[11].Patch, "\n") + strings.Repeat("x", remaining) + "\n"
	plan.MergeBaseSHA = "ancestor"
	plan.BaseFiles = repositoryMonitorReviewContextReviewedFiles(current)
	monitor := deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly)
	if !repositoryMonitorReviewDeltaOnlyApplies(monitor, plan, current, delta) {
		t.Fatal("fixture did not qualify for deltaOnly before sizing")
	}
	return pr, current, delta, plan
}

func TestRepositoryMonitorDeltaOnlyKeepsSmallerFullContextNearBudget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		headroom int
	}{
		{"delta exceeds budget", 0},
		{"both encodings fit", 16 << 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, current, delta, plan := deltaOnlyNearBudgetFixture(t, tc.headroom, 0)
			fullSize, deltaSize := deltaOnlyCandidateSizes(current, delta, plan)
			if fullSize > repositoryMonitorReviewContextMaxBytes || fullSize >= deltaSize || (deltaSize <= repositoryMonitorReviewContextMaxBytes) != (tc.headroom > 0) {
				t.Fatalf("unexpected fixture sizes: full = %d, deltaOnly = %d", fullSize, deltaSize)
			}
			want := slices.Clone(current.Files)
			prompt := buildRepositoryMonitorReviewPrompt(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), "orka-agents", "orka", pr, current, plan)
			embedded, ok := repositoryMonitorReviewPromptContext(prompt)
			if !ok || !slices.Equal(embedded.Files, want) || embedded.Truncated.Files || embedded.Truncated.Bytes || strings.Contains(prompt, "read them from the checkout") {
				t.Fatal("larger deltaOnly encoding displaced full patches or file entries")
			}
		})
	}
}

func deltaOnlyCandidateSizes(current, delta repositoryMonitorReviewContext, plan repositoryMonitorReviewPlan) (int, int) {
	deltaContext := renderRepositoryMonitorReviewDelta(delta)
	return repositoryMonitorReviewContextEncodedSize(current) + len(renderRepositoryMonitorFollowUpPrompt(plan, deltaContext, false)),
		repositoryMonitorReviewContextEncodedSize(repositoryMonitorReviewContextDeltaOnly(current, delta)) + len(renderRepositoryMonitorFollowUpPrompt(plan, deltaContext, true))
}

func TestRepositoryMonitorDeltaOnlyPrefersCompleteContextOverSmallerTruncatedFull(t *testing.T) {
	t.Parallel()
	pr, current, delta, plan := deltaOnlyNearBudgetFixture(t, -1, 16<<10)
	full := current
	full.Files = slices.Clone(current.Files)
	fullInstructions := renderRepositoryMonitorFollowUpPrompt(plan, renderRepositoryMonitorReviewDelta(delta), false)
	full = repositoryMonitorReviewContextWithin(full, repositoryMonitorReviewContextMaxBytes-len(fullInstructions))
	_, deltaSize := deltaOnlyCandidateSizes(current, delta, plan)
	if !full.Truncated.Files || deltaSize > repositoryMonitorReviewContextMaxBytes || deltaSize <= repositoryMonitorReviewContextEncodedSize(full)+len(fullInstructions) {
		t.Fatal("fixture must produce a fitting deltaOnly candidate larger than the truncated full candidate")
	}
	monitor := deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly)
	prompt := buildRepositoryMonitorReviewPrompt(monitor, "orka-agents", "orka", pr, current, plan)
	embedded, ok := repositoryMonitorReviewPromptContext(prompt)
	if !ok || len(embedded.Files) != len(current.Files) || embedded.Files[len(embedded.Files)-1].PatchOmitted != repositoryMonitorReviewContextPatchIncremental || repositoryMonitorReviewContextGap(prompt) != "" {
		t.Fatal("smaller truncated full encoding displaced complete deltaOnly context")
	}
}

func TestRepositoryMonitorDeltaOnlyContextStillGatesOtherOmissions(t *testing.T) {
	t.Parallel()
	pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
	reviewContext := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, deltaOnlyTestFiles(3, 5))
	reviewContext.MergeBaseSHA = "ancestor"
	reviewContext.Files[0].Patch = ""
	reviewContext.Files[0].PatchOmitted = repositoryMonitorReviewContextPatchIncremental
	reviewContext.Files[1].Patch = ""
	reviewContext.Files[1].PatchOmitted = repositoryMonitorReviewContextPatchCapped
	if got := repositoryMonitorReviewContextMarkUnreviewableOmissions(reviewContext); !got.Truncated.Files {
		t.Fatal("a capped omission no longer marks the change set incomplete")
	}
	reviewContext.Files[1] = deltaOnlyTestContextFileWithPatch(reviewContext.Files[1])
	if got := repositoryMonitorReviewContextMarkUnreviewableOmissions(reviewContext); got.Truncated.Files {
		t.Fatal("an incremental omission marks the change set incomplete")
	}
}

func deltaOnlyTestContextFileWithPatch(file repositoryMonitorReviewContextFile) repositoryMonitorReviewContextFile {
	file.PatchOmitted = ""
	file.Patch = "@@ -1,0 +1,5 @@\n" + strings.Repeat("+b\n", file.Additions)
	return file
}

func TestRepositoryMonitorDeltaOnlyLargeRevertRescansCurrentDiff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		fixed  bool
		mode   string
	}{{"modified", false, "deltaOnly"}, {"modified", true, "deltaOnly"}, {"added", true, "deltaOnly"}, {"copied", true, "deltaOnly"}, {"added", true, ""}, {"copied", true, ""}, {"empty", true, ""}, {"empty", true, "deltaOnly"}, {"empty", false, "deltaOnly"}} {
		t.Run(fmt.Sprintf("%s-%s-fixed-%t", tc.mode, tc.status, tc.fixed), func(t *testing.T) {
			fixed := tc.fixed
			f := newFullReviewLedgerFixture(t, "reverted")
			f.monitor.Spec.Review.IncrementalContext = tc.mode
			f.record("accepted", "old", repositoryMonitorReviewVerdictNeedsChanges, "", `[{"id":"f-open","priority":"P1","file":"pkg/f00.go","line":3,"title":"Unchecked error","status":"open","outsideChanges":true}]`)
			base, err := f.db.GetReviewRecord(f.ctx, "default", "accepted")
			if err != nil {
				t.Fatal(err)
			}
			pr := repositoryMonitorPullRequest{Number: 5, HeadSHA: "new", BaseSHA: "base"}
			files := deltaOnlyTestFiles(41, 300)
			remaining := 1
			if tc.status == "empty" {
				remaining = 0
			} else {
				files[0].Status = tc.status
			}
			previous := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
			previous.MergeBaseSHA = "ancestor"
			if remaining > 0 && tc.status != "modified" {
				files[0].Patch = ""
			}
			current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files[:remaining])
			current.MergeBaseSHA = "ancestor"
			if current.Truncated.Files || remaining > 0 && tc.status != "modified" && current.Files[0].PatchOmitted == "" {
				t.Fatal("expected a reviewable current diff")
			}
			delta := files[remaining:]
			for i := range delta {
				delta[i].Patch = "@@ -1,300 +0,0 @@\n" + strings.Repeat("-deleted line previously reviewed\n", 300)
				delta[i].Additions = 0
				delta[i].Deletions = 300
			}
			plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: fullReviewLedgerFindings(t, base), Delta: delta, BaseSHA: pr.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(previous), DeltaChangedLines: repositoryMonitorCompareChangedLines(delta)}
			prompt := buildRepositoryMonitorReviewPrompt(f.monitor, "orka-agents", "orka", pr, current, plan)
			if _, ok := repositoryMonitorReviewPromptDelta(prompt); ok || !strings.Contains(prompt, "Review the whole pull request") || !strings.Contains(prompt, "f-open") {
				t.Fatal("rescan must re-evaluate open findings against the current diff")
			}
			record, _, _ := f.ingestEdited("reverted-review", "new", repositoryMonitorReviewModeFull, "accepted", func(task *corev1alpha1.Task) { task.Spec.Prompt = prompt }, func(payload map[string]any) {
				payload["findings"] = []map[string]any{}
				if fixed {
					payload["previousFindings"] = []map[string]any{{"id": "f-open", "status": "fixed"}}
				}
			})
			verdict, status := repositoryMonitorReviewVerdictNeedsChanges, repositoryMonitorFindingStatusOpen
			if fixed {
				verdict, status = repositoryMonitorReviewVerdictPassed, repositoryMonitorFindingStatusFixed
			}
			findings := fullReviewLedgerFindings(t, record)
			if record.Verdict != verdict || len(findings) != 1 || findings[0].ID != "f-open" || findings[0].Status != status || findings[0].OutsideChanges {
				t.Fatalf("verdict %s with ledger %+v, want %s and %s", record.Verdict, findings, verdict, status)
			}
		})
	}
}

func TestRepositoryMonitorDeltaOnlyRetargetWithCheckoutReadableFiles(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"added", "copied"} {
		t.Run(status, func(t *testing.T) {
			pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "new-base", HeadSHA: "newer"}
			files := deltaOnlyTestFiles(4, 40)
			previous := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files[:3])
			previous.MergeBaseSHA = "ancestor"
			files[3].Status, files[3].Patch = status, ""
			current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
			current.MergeBaseSHA = "ancestor"
			if current.Truncated.Files || current.Files[3].PatchOmitted == "" {
				t.Fatal("expected checkout-readable omission")
			}
			plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: "old"}, BaseSHA: "old-base", MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(previous), Delta: files[:1], DeltaChangedLines: 40}
			prompt := buildRepositoryMonitorReviewPrompt(deltaOnlyTestMonitor(repositoryMonitorIncrementalContextDeltaOnly), "orka-agents", "orka", pr, current, plan)
			rendered, ok := repositoryMonitorReviewPromptPlan(prompt)
			if !ok || rendered.Mode != repositoryMonitorReviewModeFull || !rendered.Rescan || repositoryMonitorReviewContextGap(prompt) != "" {
				t.Fatalf("wanted reviewable full rescan, got %+v", rendered)
			}
			if _, ok := repositoryMonitorReviewPromptDelta(prompt); ok {
				t.Fatal("retarget retained the old comparison")
			}
		})
	}
}

func TestRepositoryMonitorDeltaOnlyCombinedBudgetRescans(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{repositoryMonitorIncrementalContextDeltaOnly, repositoryMonitorIncrementalContextFull} {
		t.Run(mode, func(t *testing.T) {
			pr := repositoryMonitorPullRequest{Number: 7, HeadSHA: "new", BaseSHA: "base"}
			files := deltaOnlyTestFiles(12, 1)
			for i := range files {
				files[i].Patch = "@@ -1 +1 @@\n-old\n+" + strings.Repeat("x", 54<<10) + "\n"
				files[i].Deletions = 1
			}
			current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
			current.MergeBaseSHA = "ancestor"
			deltaFiles := files[:3]
			delta := repositoryMonitorReviewContextFromFilesWithin("orka-agents", "orka", pr, deltaFiles, repositoryMonitorReviewDeltaMaxBytes)
			if !repositoryMonitorReviewContextSupportsDelta(current, false) || !repositoryMonitorReviewContextSupportsDelta(delta, false) {
				t.Fatal("each context must fit its own budget")
			}
			plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "previous", HeadSHA: "old"}, BaseSHA: pr.BaseSHA, MergeBaseSHA: "ancestor", BaseFiles: repositoryMonitorReviewContextReviewedFiles(current), Delta: deltaFiles, DeltaChangedLines: repositoryMonitorCompareChangedLines(deltaFiles)}
			monitor := deltaOnlyTestMonitor(mode)
			monitor.Spec.Review.Exhaustive = true
			prompt, selected := repositoryMonitorReviewTaskPrompt(monitor, "orka-agents", "orka", pr, current, plan)
			if selected.Mode != repositoryMonitorReviewModeFull || !selected.Rescan {
				t.Fatalf("selected mode %q", selected.Mode)
			}
			rendered, ok := repositoryMonitorReviewPromptPlan(prompt)
			if !ok || rendered.Mode != selected.Mode || !rendered.Rescan {
				t.Fatal("prompt and Task modes disagree")
			}
			embedded, ok := repositoryMonitorReviewPromptContext(prompt)
			if !ok || !slices.Equal(embedded.Files, current.Files) || embedded.Files[11].Patch == "" || repositoryMonitorReviewContextGap(prompt) != "" {
				t.Fatal("rescan lost a required current patch")
			}
			if _, ok := repositoryMonitorReviewPromptDelta(prompt); ok {
				t.Fatal("rescan retained delta")
			}
			same := repositoryMonitorReviewPlan{
				Mode: repositoryMonitorReviewModeSameHead, Base: &store.ReviewRecord{ID: "rescan", HeadSHA: pr.HeadSHA},
				Ledger: []repositoryMonitorReviewFinding{ledgerFinding("f-1", "P2", files[0].Filename, 1, "Open bug")},
			}
			for _, retry := range []struct {
				exhaustive bool
				verdict    string
			}{
				{true, repositoryMonitorReviewVerdictPassed},
				{false, repositoryMonitorReviewVerdictPassed},
				{false, repositoryMonitorReviewVerdictNeedsHuman},
			} {
				monitor.Spec.Review.Exhaustive = retry.exhaustive
				same.Base.Verdict = retry.verdict
				next, _ := repositoryMonitorReviewTaskPrompt(monitor, "orka-agents", "orka", pr, current, same)
				repeated, ok := repositoryMonitorReviewPromptContext(next)
				if !ok || !slices.Equal(repeated.Files, embedded.Files) || repositoryMonitorReviewContextGap(next) != "" {
					t.Fatalf("same-head pass lost a required patch: %+v", retry)
				}
			}
		})
	}
}

func TestRepositoryMonitorDefaultFollowUpKeepsUnchangedCheckoutFiles(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"added", "copied"} {
		t.Run(status, func(t *testing.T) {
			pr := repositoryMonitorPullRequest{Number: 7, BaseSHA: "base", HeadSHA: "newer"}
			files := deltaOnlyTestFiles(3, 40)
			files[1].Status, files[1].Patch = status, ""
			current := repositoryMonitorReviewContextFromFiles("orka-agents", "orka", pr, files)
			current.MergeBaseSHA = "ancestor"
			previous := current
			previous.HeadSHA = "old"
			for _, setting := range []string{"", repositoryMonitorIncrementalContextFull, repositoryMonitorIncrementalContextDeltaOnly} {
				monitor := deltaOnlyTestMonitor(setting)
				plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeIncremental, Base: &store.ReviewRecord{ID: "accepted", HeadSHA: previous.HeadSHA}, BaseSHA: previous.BaseSHA, MergeBaseSHA: previous.MergeBaseSHA, BaseFiles: repositoryMonitorReviewBaseFiles(monitor, previous), Delta: files[:1]}
				prompt, selected := repositoryMonitorReviewTaskPrompt(monitor, "orka-agents", "orka", pr, current, plan)
				_, delta := repositoryMonitorReviewPromptDelta(prompt)
				want := setting != repositoryMonitorIncrementalContextDeltaOnly
				if delta != want || selected.Rescan == want || repositoryMonitorReviewContextGap(prompt) != "" {
					t.Fatalf("setting %q delta=%v rescan=%v", setting, delta, selected.Rescan)
				}
				plan.MergeBaseSHA = "moved"
				if _, changed := repositoryMonitorReviewTaskPrompt(monitor, "orka-agents", "orka", pr, current, plan); !changed.Rescan {
					t.Fatal("accepted changed merge base")
				}
			}
		})
	}
}
