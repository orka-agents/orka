package controller

import (
	"fmt"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type PullRequestReviewEvalFile struct {
	Path         string `json:"path"`
	PreviousPath string `json:"previousPath,omitempty"`
	Status       string `json:"status"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Patch        string `json:"patch,omitempty"`
}

type PullRequestReviewEvalInput struct {
	RepoURL    string                      `json:"repoURL"`
	Owner      string                      `json:"owner"`
	Repository string                      `json:"repository"`
	PRNumber   int64                       `json:"prNumber"`
	Title      string                      `json:"title"`
	Body       string                      `json:"body,omitempty"`
	Author     string                      `json:"author"`
	BaseBranch string                      `json:"baseBranch"`
	BaseSHA    string                      `json:"baseSHA"`
	HeadBranch string                      `json:"headBranch"`
	HeadSHA    string                      `json:"headSHA"`
	Files      []PullRequestReviewEvalFile `json:"files"`
}

type PullRequestReviewEvalFinding struct {
	Priority       string `json:"priority"`
	Confidence     string `json:"confidence"`
	File           string `json:"file"`
	Line           int64  `json:"line"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Recommendation string `json:"recommendation"`
}

type PullRequestReviewEvalResult struct {
	SchemaVersion string                         `json:"schemaVersion"`
	Repo          string                         `json:"repo"`
	PRNumber      int64                          `json:"prNumber"`
	HeadSHA       string                         `json:"headSHA"`
	Verdict       string                         `json:"verdict"`
	Confidence    string                         `json:"confidence"`
	Summary       string                         `json:"summary"`
	Findings      []PullRequestReviewEvalFinding `json:"findings"`
}

func BuildPullRequestReviewEvalPrompt(input PullRequestReviewEvalInput) string {
	repoFull := strings.TrimSpace(input.Owner) + "/" + strings.TrimSpace(input.Repository)
	repoURL := strings.TrimSpace(input.RepoURL)
	if repoURL == "" {
		repoURL = "https://github.com/" + repoFull
	}
	baseBranch := strings.TrimSpace(input.BaseBranch)
	if baseBranch == "" {
		baseBranch = "main"
	}
	author := strings.TrimSpace(input.Author)
	if author == "" {
		author = "contributor"
	}
	monitor := &corev1alpha1.RepositoryMonitor{
		Spec: corev1alpha1.RepositoryMonitorSpec{
			RepoURL: repoURL,
			Review: corev1alpha1.RepositoryMonitorReviewSpec{
				Event: "COMMENT",
			},
		},
	}
	pr := repositoryMonitorPullRequest{
		Number:         input.PRNumber,
		Title:          input.Title,
		Body:           input.Body,
		Author:         author,
		BaseBranch:     baseBranch,
		BaseSHA:        input.BaseSHA,
		HeadBranch:     input.HeadBranch,
		HeadRepo:       repoFull,
		HeadRepoURL:    repoURL,
		HeadSHA:        input.HeadSHA,
		MergeableState: "clean",
		ChangedFiles:   len(input.Files),
	}
	ctxFiles := make([]repositoryMonitorReviewContextFile, 0, len(input.Files))
	for _, f := range input.Files {
		ctxFiles = append(ctxFiles, repositoryMonitorReviewContextFile{
			Path:         f.Path,
			PreviousPath: f.PreviousPath,
			Status:       f.Status,
			Additions:    f.Additions,
			Deletions:    f.Deletions,
			Patch:        f.Patch,
		})
	}
	reviewCtx := newRepositoryMonitorReviewContext(input.Owner, input.Repository, pr)
	reviewCtx.ChangedFileCount = len(ctxFiles)
	reviewCtx.Files = ctxFiles
	return buildRepositoryMonitorReviewPrompt(monitor, input.Owner, input.Repository, pr, reviewCtx, repositoryMonitorReviewPlan{})
}

func ParseAndValidatePullRequestReviewEvalResult(raw []byte, input PullRequestReviewEvalInput) (*PullRequestReviewEvalResult, error) {
	parsed, err := parseRepositoryMonitorReviewResult(raw)
	if err != nil {
		return nil, err
	}
	repoFull := strings.TrimSpace(input.Owner) + "/" + strings.TrimSpace(input.Repository)
	item := &store.MonitorItem{
		Number:  input.PRNumber,
		HeadSHA: input.HeadSHA,
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				labels.AnnotationGitHubRepository: repoFull,
				labels.AnnotationMonitorHeadSHA:   input.HeadSHA,
			},
		},
	}
	if err := validateRepositoryMonitorReviewResult(parsed, item, task); err != nil {
		return nil, fmt.Errorf("validate review result: %w", err)
	}
	findings := make([]PullRequestReviewEvalFinding, 0, len(parsed.Findings))
	for _, f := range parsed.Findings {
		findings = append(findings, PullRequestReviewEvalFinding{
			Priority:       f.Priority,
			Confidence:     f.Confidence,
			File:           f.File,
			Line:           f.Line,
			Title:          f.Title,
			Body:           f.Body,
			Recommendation: f.Recommendation,
		})
	}
	return &PullRequestReviewEvalResult{
		SchemaVersion: strings.TrimSpace(parsed.SchemaVersion),
		Repo:          strings.TrimSpace(parsed.Repo),
		PRNumber:      parsed.PRNumber,
		HeadSHA:       strings.TrimSpace(parsed.HeadSHA),
		Verdict:       strings.TrimSpace(parsed.Verdict),
		Confidence:    strings.TrimSpace(parsed.Confidence),
		Summary:       strings.TrimSpace(parsed.Summary),
		Findings:      findings,
	}, nil
}
