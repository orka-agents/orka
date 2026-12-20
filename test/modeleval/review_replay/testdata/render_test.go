package controller

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
)

type replayRequest struct {
	PreviousGap      bool
	Input            PullRequestReviewEvalInput
	PreviousBaseSHA  string
	PreviousFiles    []PullRequestReviewEvalFile
	PreviousSHA      string
	Delta            []PullRequestReviewEvalFile
	Ledger           []repositoryMonitorReviewFinding
	Threads          []repositoryMonitorReviewContextThread
	BlockingPriority string
	ValidationImage  string
	ChangedFiles     int
	Unavailable      string
	Result           string
	Fixture          bool
}

func replayFiles(files []PullRequestReviewEvalFile) []repositoryMonitorPullRequestFileResponse {
	out := make([]repositoryMonitorPullRequestFileResponse, 0, len(files))
	for _, f := range files {
		out = append(out, repositoryMonitorPullRequestFileResponse{
			Filename: f.Path, PreviousFilename: f.PreviousPath, Status: f.Status,
			Additions: f.Additions, Deletions: f.Deletions, Patch: f.Patch,
		})
	}
	return out
}

func (r replayRequest) render(t *testing.T) map[string]any {
	t.Helper()
	in := r.Input
	monitor := &corev1alpha1.RepositoryMonitor{}
	monitor.Spec.RepoURL = in.RepoURL
	monitor.Spec.Review.Event = "COMMENT"
	monitor.Spec.Review.BlockingPriority = r.BlockingPriority
	monitor.Spec.Validation.Image = r.ValidationImage
	pr := repositoryMonitorPullRequest{
		Number: in.PRNumber, Title: in.Title, Body: in.Body, Author: in.Author,
		BaseBranch: in.BaseBranch, HeadBranch: in.HeadBranch, BaseSHA: in.BaseSHA, HeadSHA: in.HeadSHA,
		HeadRepo: in.Owner + "/" + in.Repository, HeadRepoURL: in.RepoURL, MergeableState: "clean",
		ChangedFiles: max(r.ChangedFiles, len(in.Files)),
	}
	files := replayFiles(in.Files[:min(len(in.Files), repositoryMonitorGitHubCompareMaxFiles)])
	full := repositoryMonitorReviewContextFromFiles(in.Owner, in.Repository, pr, files)
	full = repositoryMonitorReviewContextBindChangedFileCount(full, len(files), pr.ChangedFiles)
	if r.Unavailable != "" {
		full = newRepositoryMonitorReviewContext(in.Owner, in.Repository, pr)
		full.ContextUnavailable = r.Unavailable
	}
	full.ExistingThreads = r.Threads
	plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull, Ledger: r.Ledger}
	if r.PreviousSHA != "" {
		plan.Base = &store.ReviewRecord{ID: "review-1", HeadSHA: r.PreviousSHA}
		if !r.PreviousGap && len(r.Delta) < repositoryMonitorGitHubCompareMaxFiles {
			plan.Mode = repositoryMonitorReviewModeIncremental
		}
		if r.PreviousSHA == pr.HeadSHA {
			plan.Mode = repositoryMonitorReviewModeSameHead
		}
		var priorPaths map[string]struct{}
		if r.PreviousBaseSHA != "" && full.ContextUnavailable == "" {
			previous := pr
			previous.BaseSHA, previous.HeadSHA = r.PreviousBaseSHA, r.PreviousSHA
			previous.ChangedFiles = len(r.PreviousFiles)
			before := repositoryMonitorReviewContextFromFiles(in.Owner, in.Repository, previous, replayFiles(r.PreviousFiles))
			plan.BaseSHA, plan.MergeBaseSHA = previous.BaseSHA, previous.BaseSHA
			priorPaths = repositoryMonitorReviewContextPaths(before)
			plan.BaseFiles = repositoryMonitorReviewContextReviewedFiles(before)
			plan.BaseRawPatches = before.RawPatches
			full.MergeBaseSHA = pr.BaseSHA
		}
		paths := repositoryMonitorReviewContextPaths(full)
		for _, file := range replayFiles(r.Delta) {
			_, current := paths[file.Filename]
			_, previous := priorPaths[file.Filename]
			_, renamed := priorPaths[file.PreviousFilename]
			if current || previous || renamed || paths == nil {
				plan.Delta = append(plan.Delta, file)
			}
		}
	}
	prompt, plan := repositoryMonitorReviewTaskPrompt(monitor, in.Owner, in.Repository, pr, full, plan)
	if r.Fixture && prompt != BuildPullRequestReviewEvalPrompt(in) {
		t.Fatal("production prompt differed from the evaluation bridge")
	}
	out := map[string]any{"mode": plan.Mode, "rescan": plan.Rescan, "gap": repositoryMonitorReviewContextGap(prompt) != ""}
	if r.Result == "" {
		out["prompt"] = prompt
		return out
	}
	_, err := ParseAndValidatePullRequestReviewEvalResult([]byte(r.Result), in)
	out["valid"] = err == nil
	if err == nil {
		review, err := parseRepositoryMonitorReviewResult([]byte(r.Result))
		if err != nil {
			t.Fatal("result did not parse twice")
		}
		changed := repositoryMonitorReviewChangedLines(plan, prompt)
		ledger := repositoryMonitorMergeFindingLedger(plan, review, pr.HeadSHA, "review-2", changed)
		derived := repositoryMonitorDerivedReviewVerdict(monitor.Spec, review.Verdict, ledger)
		out["verdict"] = review.Verdict
		out["derived"] = derived
		out["contextBlocked"] = repositoryMonitorReviewVerdictGateReason(prompt, derived) != ""
		out["findings"] = review.Findings
		out["previousFindings"] = review.PreviousFindings
		out["tests"] = review.Tests.Status
	}
	return out
}

func TestReviewReplay(t *testing.T) {
	dec := json.NewDecoder(os.Stdin)
	dec.DisallowUnknownFields()
	enc := json.NewEncoder(os.Stdout)
	for {
		var r replayRequest
		if err := dec.Decode(&r); err == io.EOF {
			return
		} else if err != nil {
			t.Fatal("invalid replay input")
		}
		if err := enc.Encode(r.render(t)); err != nil {
			t.Fatal("replay output failed")
		}
	}
}
