package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/store"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
)

const (
	repositoryMonitorFindingStatusOpen  = "open"
	repositoryMonitorFindingStatusFixed = "fixed"

	repositoryMonitorReviewModeFull           = "full"
	repositoryMonitorReviewModeIncremental    = "incremental"
	repositoryMonitorReviewModeSameHead       = "same_head"
	repositoryMonitorReviewModeCarriedForward = "carried_forward"

	repositoryMonitorAnnotationReviewMode = "orka.ai/monitor-review-mode"
	repositoryMonitorAnnotationReviewBase = "orka.ai/monitor-review-base"
	repositoryMonitorReviewPlanMarker     = "orka.prReview.plan.v1"

	repositoryMonitorReviewPreviousFindingsInstruction = "Add \"previousFindings\": [{\"id\": \"f-...\", \"status\": \"fixed|open\"}] to the JSON object."

	repositoryMonitorReviewTriggerOpen     = "open"
	repositoryMonitorReviewTriggerPush     = "push"
	repositoryMonitorSkipReasonTriggerOpen = "review_trigger_open"

	repositoryMonitorGitHubCompareAhead               = "ahead"
	repositoryMonitorExhaustiveMaxPasses              = 3
	repositoryMonitorPublishSkipExhaustivePassPending = "exhaustive_pass_pending"
)

type repositoryMonitorReviewPlan struct {
	Mode   string
	Base   *store.ReviewRecord
	Source *store.ReviewRecord
	Ledger []repositoryMonitorReviewFinding
	Delta  []repositoryMonitorPullRequestFileResponse

	Rescan            bool
	MergeBaseSHA      string
	BaseRawPatches    bool
	BaseSHA           string
	BaseFiles         []repositoryMonitorReviewedFileKey
	DeltaChangedLines int
	previousPaths     map[string]struct{}
	listedIDs         map[string]bool
}

func (p repositoryMonitorReviewPlan) sourceID() string {
	if p.Source == nil {
		return ""
	}
	return p.Source.ID
}

func (p repositoryMonitorReviewPlan) baseID() string {
	if p.Base == nil {
		return ""
	}
	return p.Base.ID
}

func (p repositoryMonitorReviewPlan) sameHeadRescan() bool {
	return p.Mode == repositoryMonitorReviewModeSameHead && p.Base != nil && strings.TrimSpace(p.Base.Verdict) == repositoryMonitorReviewVerdictNeedsHuman
}

func (r *RepositoryMonitorReconciler) planRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository, token string, pr repositoryMonitorPullRequest, prFiles map[string]struct{}) (repositoryMonitorReviewPlan, error) {
	full := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}
	base, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, pr.Number)
	if err != nil || base == nil {
		return full, err
	}
	full = repositoryMonitorFullReviewPlanFromBase(base)
	coverage, err := r.repositoryMonitorReviewCoverageRecord(ctx, monitor, base)
	if err != nil || coverage == nil {
		return full, err
	}
	if strings.TrimSpace(coverage.TaskName) == "" {
		return full, nil
	}
	ledger, err := repositoryMonitorPlanLedgerFromRecord(base)
	if err != nil {
		return full, nil //nolint:nilerr // A corrupt earlier record only costs a full review.
	}
	if base.HeadSHA == pr.HeadSHA {
		return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: ledger}, nil
	}
	if strings.TrimSpace(base.Verdict) == repositoryMonitorReviewVerdictNeedsHuman {
		return full, nil
	}
	baseContext, covered, err := r.repositoryMonitorReviewSawEveryChange(ctx, monitor, coverage)
	if err != nil || !covered {
		return full, err
	}
	compare, err := r.fetchRepositoryMonitorCompare(ctx, owner, repository, token, base.HeadSHA, pr.HeadSHA)
	if err != nil || compare.Status != repositoryMonitorGitHubCompareAhead || len(compare.Files) >= repositoryMonitorGitHubCompareMaxFiles {
		return full, nil //nolint:nilerr // Without a provable, complete delta, a full review is the safe plan.
	}
	plan := repositoryMonitorReviewPlan{
		Mode: repositoryMonitorReviewModeIncremental, Base: base, Ledger: ledger, Delta: compare.Files,
		MergeBaseSHA: baseContext.MergeBaseSHA, BaseRawPatches: baseContext.RawPatches, BaseSHA: baseContext.BaseSHA, BaseFiles: repositoryMonitorReviewBaseFiles(monitor, baseContext), DeltaChangedLines: repositoryMonitorCompareChangedLines(compare.Files),
		previousPaths: repositoryMonitorReviewDeltaPaths(baseContext),
	}
	return plan.forPaths(monitor, prFiles), nil
}

func (plan repositoryMonitorReviewPlan) forPaths(monitor *corev1alpha1.RepositoryMonitor, prFiles map[string]struct{}) repositoryMonitorReviewPlan {
	if plan.Mode != repositoryMonitorReviewModeIncremental || prFiles == nil {
		return plan
	}
	delta := make([]repositoryMonitorPullRequestFileResponse, 0, len(plan.Delta))
	for _, file := range plan.Delta {
		_, current := prFiles[file.Filename]
		_, previous := plan.previousPaths[file.Filename]
		_, renamed := plan.previousPaths[file.PreviousFilename]
		if current || previous || renamed {
			delta = append(delta, file)
		} else if strings.TrimSpace(monitor.Spec.Review.IncrementalContext) == repositoryMonitorIncrementalContextDeltaOnly {
			return repositoryMonitorDeltaRescan(plan.Base, plan.Ledger)
		}
	}
	plan.Delta = delta
	return plan
}

func repositoryMonitorCompareChangedLines(files []repositoryMonitorPullRequestFileResponse) int {
	total := 0
	for _, file := range files {
		total += file.Additions + file.Deletions
	}
	return total
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewSawEveryChange(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (repositoryMonitorReviewContext, bool, error) {
	task, err := r.repositoryMonitorReviewRecordTask(ctx, monitor, record)
	if err != nil || task == nil {
		return repositoryMonitorReviewContext{}, false, err
	}
	if repositoryMonitorReviewContextGap(task.Spec.Prompt) != "" {
		return repositoryMonitorReviewContext{}, false, nil
	}
	reviewContext, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
	return reviewContext, ok, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRecordTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (*corev1alpha1.Task, error) {
	if r.Client == nil || strings.TrimSpace(record.TaskName) == "" {
		return nil, nil
	}
	var task corev1alpha1.Task
	key := types.NamespacedName{Namespace: firstNonEmptyString(record.TaskNamespace, record.MonitorNamespace), Name: record.TaskName}
	if err := r.Get(ctx, key, &task); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if validateRepositoryMonitorReviewTaskItemBinding(&task, monitor, record.Kind, record.Number) != nil {
		return nil, nil
	}
	if reviewContext, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt); !ok || reviewContext.HeadSHA != record.HeadSHA {
		return nil, nil
	}
	if record.CreatedAt.IsZero() || task.CreationTimestamp.After(record.CreatedAt) {
		return nil, nil
	}
	return &task, nil
}

type repositoryMonitorPromptReviewPlan struct {
	Rescan bool   `json:"rescan,omitempty"`
	Mode   string `json:"mode"`
	Base   string `json:"base"`
	Source string `json:"source,omitempty"`
}

func renderRepositoryMonitorReviewPlanLine(plan repositoryMonitorReviewPlan) string {
	encoded, _ := json.Marshal(repositoryMonitorPromptReviewPlan{Rescan: plan.Rescan, Mode: plan.Mode, Base: plan.baseID(), Source: plan.sourceID()})
	return repositoryMonitorReviewPlanMarker + " " + string(encoded)
}

func repositoryMonitorReviewPromptPlan(prompt string) (repositoryMonitorPromptReviewPlan, bool) {
	needle := "\n" + repositoryMonitorReviewPlanMarker + " "
	if strings.Count(prompt, needle) != 1 {
		return repositoryMonitorPromptReviewPlan{}, false
	}
	_, rest, _ := strings.Cut(prompt, needle)
	line, _, _ := strings.Cut(rest, "\n")
	var plan repositoryMonitorPromptReviewPlan
	if err := json.Unmarshal([]byte(line), &plan); err != nil {
		return repositoryMonitorPromptReviewPlan{}, false
	}
	switch plan.Mode {
	case repositoryMonitorReviewModeIncremental, repositoryMonitorReviewModeSameHead, repositoryMonitorReviewModeFull:
	case repositoryMonitorReviewModeCarriedForward:
		if strings.TrimSpace(plan.Source) == "" {
			return repositoryMonitorPromptReviewPlan{}, false
		}
	default:
		return repositoryMonitorPromptReviewPlan{}, false
	}
	if strings.TrimSpace(plan.Base) == "" {
		return repositoryMonitorPromptReviewPlan{}, false
	}
	return plan, true
}

func (r *RepositoryMonitorReconciler) latestRepositoryMonitorAcceptedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64) (*store.ReviewRecord, error) {
	cursor := ""
	for {
		records, next, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{
			Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: number, Limit: 50, Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range records {
			if repositoryMonitorReviewVerdictMarksHeadFresh(records[i].Verdict) {
				return &records[i], nil
			}
		}
		if next == "" {
			return nil, nil
		}
		cursor = next
	}
}

func (r *RepositoryMonitorReconciler) repositoryMonitorHeadExhaustivePassPending(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (bool, error) {
	if !monitor.Spec.Review.Exhaustive || r.Store == nil {
		return false, nil
	}
	latest, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, pr.Number)
	if err != nil || latest == nil || latest.HeadSHA != pr.HeadSHA {
		return false, err
	}
	return r.repositoryMonitorExhaustivePassPending(ctx, monitor, latest)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewPlanForTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task) (repositoryMonitorReviewPlan, error) {
	promptPlan, ok := repositoryMonitorReviewPromptPlan(task.Spec.Prompt)
	if !ok {
		if strings.Contains(task.Spec.Prompt, repositoryMonitorReviewPreviousFindingsInstruction) {
			return r.repositoryMonitorUnplannedFollowUpReviewPlan(ctx, monitor, item.Number)
		}
		return r.repositoryMonitorFullReviewPlan(ctx, monitor, item.Number)
	}
	mode, baseID := promptPlan.Mode, promptPlan.Base
	base, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, baseID)
	if errors.Is(err, store.ErrNotFound) {
		return r.repositoryMonitorFullReviewPlan(ctx, monitor, item.Number)
	}
	if err != nil {
		return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}, err
	}
	if base.MonitorName != monitor.Name || base.Kind != repositoryMonitorPullRequestKind || base.Number != item.Number {
		return r.repositoryMonitorFullReviewPlan(ctx, monitor, item.Number)
	}
	if mode == repositoryMonitorReviewModeCarriedForward {
		return r.repositoryMonitorCarriedReviewPlanForTask(ctx, monitor, base, promptPlan.Source)
	}
	plan := repositoryMonitorReviewPlan{Mode: mode, Base: base, Rescan: promptPlan.Rescan}
	if mode == repositoryMonitorReviewModeFull && !promptPlan.Rescan {
		plan = repositoryMonitorFullReviewPlanFromBase(base)
	} else {
		plan.Ledger, err = repositoryMonitorPlanLedgerFromRecord(base)
		if err != nil {
			return repositoryMonitorFullReviewPlanFromBase(base), nil
		}
	}
	plan.listedIDs = plan.promptFindingIDs(task.Spec.Prompt)
	return plan, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorFullReviewPlan(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64) (repositoryMonitorReviewPlan, error) {
	base, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, number)
	if err != nil || base == nil {
		return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}, err
	}
	return repositoryMonitorFullReviewPlanFromBase(base), nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorUnplannedFollowUpReviewPlan(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64) (repositoryMonitorReviewPlan, error) {
	base, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, number)
	if err != nil || base == nil {
		return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull}, err
	}
	ledger, err := repositoryMonitorPlanLedgerFromRecord(base)
	if err != nil {
		return repositoryMonitorFullReviewPlanFromBase(base), nil
	}
	return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeSameHead, Base: base, Ledger: ledger}, nil
}

func repositoryMonitorFullReviewPlanFromBase(base *store.ReviewRecord) repositoryMonitorReviewPlan {
	plan := repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeFull, Base: base}
	ledger, err := repositoryMonitorPlanLedgerFromRecord(base)
	if err != nil {
		if repositoryMonitorReviewRecordSecuritySensitive(base) {
			plan.Ledger = []repositoryMonitorReviewFinding{repositoryMonitorUnresolvedSensitiveReviewFinding(base)}
		}
		return plan
	}
	for _, finding := range ledger {
		if repositoryMonitorFindingCarriesIntoFullReview(base, finding) {
			plan.Ledger = append(plan.Ledger, finding)
		}
	}
	return plan
}

func repositoryMonitorPlanLedgerFromRecord(base *store.ReviewRecord) ([]repositoryMonitorReviewFinding, error) {
	ledger, err := repositoryMonitorLedgerFromRecord(base)
	if err != nil {
		return nil, err
	}
	if repositoryMonitorReviewRecordSecuritySensitive(base) && !repositoryMonitorLedgerHasSecuritySensitiveFindingAt(ledger, base.HeadSHA) {
		ledger = append(ledger, repositoryMonitorUnresolvedSensitiveReviewFinding(base))
	}
	return ledger, nil
}

func repositoryMonitorFindingCarriesIntoFullReview(base *store.ReviewRecord, finding repositoryMonitorReviewFinding) bool {
	return repositoryMonitorFindingOpen(finding) && (finding.SecuritySensitive || (base != nil && strings.TrimSpace(base.Verdict) == repositoryMonitorReviewVerdictNeedsHuman))
}

func repositoryMonitorUnresolvedSensitiveReviewFinding(base *store.ReviewRecord) repositoryMonitorReviewFinding {
	finding := repositoryMonitorReviewFinding{
		Priority: "P1",
		Title:    "An earlier security-sensitive review is unresolved",
		Body:     fmt.Sprintf("Review %s at commit %s was security-sensitive, and its findings are not available as open ledger entries. Confirm that the concern it raised is resolved.", base.ID, base.HeadSHA),
	}
	finding.ID = repositoryMonitorFindingID(base.ID, -1, finding)
	finding.Status = repositoryMonitorFindingStatusOpen
	finding.FirstHead = base.HeadSHA
	finding.FirstReview = base.ID
	finding.SecuritySensitive = true
	return finding
}

func repositoryMonitorValidateAlreadyRaisedFindings(review *repositoryMonitorReviewResult, allowedThreads map[string]string) {
	if review == nil {
		return
	}
	for i := range review.Findings {
		threadID := strings.TrimSpace(review.Findings[i].AlreadyRaised)
		if threadID == "" {
			review.Findings[i].AlreadyRaised = ""
			review.Findings[i].AlreadyRaisedURL = ""
			continue
		}
		threadURL, ok := allowedThreads[threadID]
		if !ok {
			review.Findings[i].AlreadyRaised = ""
			review.Findings[i].AlreadyRaisedURL = ""
			continue
		}
		review.Findings[i].AlreadyRaised = threadID
		review.Findings[i].AlreadyRaisedURL = threadURL
	}
}

func repositoryMonitorFindingOpen(finding repositoryMonitorReviewFinding) bool {
	status := strings.TrimSpace(finding.Status)
	return status == "" || status == repositoryMonitorFindingStatusOpen
}

func repositoryMonitorOpenFindings(findings []repositoryMonitorReviewFinding) []repositoryMonitorReviewFinding {
	open := make([]repositoryMonitorReviewFinding, 0, len(findings))
	for _, finding := range findings {
		if repositoryMonitorFindingOpen(finding) {
			open = append(open, finding)
		}
	}
	return open
}

func repositoryMonitorFixedFindings(plan repositoryMonitorReviewPlan, review *repositoryMonitorReviewResult) map[string]bool {
	if plan.Mode != repositoryMonitorReviewModeIncremental && plan.Mode != repositoryMonitorReviewModeFull {
		return nil
	}
	fixed := map[string]bool{}
	for _, previous := range review.PreviousFindings {
		if id := strings.TrimSpace(previous.ID); plan.listedIDs[id] && strings.TrimSpace(previous.Status) == repositoryMonitorFindingStatusFixed {
			fixed[id] = true
		}
	}
	return fixed
}

func repositoryMonitorMergeFindingLedger(plan repositoryMonitorReviewPlan, review *repositoryMonitorReviewResult, headSHA, recordID string, changed repositoryMonitorChangedLines) []repositoryMonitorReviewFinding {
	fixed := repositoryMonitorFixedFindings(plan, review)
	sensitive := strings.TrimSpace(review.Verdict) == repositoryMonitorReviewVerdictSecuritySensitive ||
		strings.TrimSpace(review.Security.Status) == repositoryMonitorReviewVerdictSecuritySensitive
	ledger := make([]repositoryMonitorReviewFinding, 0, len(plan.Ledger)+len(review.Findings))
	fullDiff := plan.Mode == repositoryMonitorReviewModeFull || plan.sameHeadRescan()
	var open []repositoryMonitorReviewFinding
	for _, finding := range plan.Ledger {
		if plan.Mode == repositoryMonitorReviewModeFull && !plan.Rescan && !repositoryMonitorFindingCarriesIntoFullReview(plan.Base, finding) {
			continue
		}
		if repositoryMonitorFindingOpen(finding) {
			if fullDiff && plan.listedIDs[finding.ID] {
				finding.OutsideChanges = false
			}
			finding.Status = repositoryMonitorFindingStatusOpen
			if fixed[finding.ID] {
				finding.Status = repositoryMonitorFindingStatusFixed
				finding.ResolvedHead = headSHA
			} else {
				open = append(open, finding)
			}
		}
		ledger = append(ledger, finding)
	}
	for i, finding := range review.Findings {
		finding.ID, finding.Status, finding.FirstHead, finding.FirstReview, finding.ResolvedHead, finding.OutsideChanges = "", "", "", "", "", false
		finding.SecuritySensitive = sensitive
		if id, repeats := repositoryMonitorRepeatedFindingID(finding, open); repeats {
			if changed == nil || changed.covers(finding.File, finding.Line) {
				for j := range ledger {
					if ledger[j].ID == id {
						ledger[j].OutsideChanges = false
					}
				}
			}
			for j := range ledger {
				if ledger[j].ID == id {
					ledger[j].AlreadyRaised = finding.AlreadyRaised
					ledger[j].AlreadyRaisedURL = finding.AlreadyRaisedURL
				}
			}
			continue
		}
		finding.ID = repositoryMonitorFindingID(recordID, i, finding)
		finding.Status = repositoryMonitorFindingStatusOpen
		finding.FirstHead = headSHA
		finding.FirstReview = recordID
		finding.OutsideChanges = changed != nil && !changed.covers(finding.File, finding.Line)
		ledger = append(ledger, finding)
	}
	if sensitive {
		for i := range ledger {
			if repositoryMonitorFindingRestrictedBySensitiveReview(ledger[i], headSHA) {
				ledger[i].SecuritySensitive = true
			}
		}
		if strings.TrimSpace(review.Verdict) != repositoryMonitorVerdictSkipped && !repositoryMonitorLedgerHasSecuritySensitiveFindingAt(ledger, headSHA) {
			ledger = append(ledger, repositoryMonitorUnresolvedSensitiveReviewFinding(&store.ReviewRecord{ID: recordID, HeadSHA: headSHA}))
		}
	}
	return ledger
}

func repositoryMonitorFindingRestrictedBySensitiveReview(finding repositoryMonitorReviewFinding, headSHA string) bool {
	return repositoryMonitorFindingOpen(finding) || (headSHA != "" && finding.ResolvedHead == headSHA)
}

func repositoryMonitorFindingID(recordID string, index int, finding repositoryMonitorReviewFinding) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{recordID, strconv.Itoa(index), finding.File, strconv.FormatInt(finding.Line, 10), finding.Title}, "\x00")))
	return "f-" + hex.EncodeToString(sum[:6])
}

func repositoryMonitorFindingRepeats(finding repositoryMonitorReviewFinding, open []repositoryMonitorReviewFinding) bool {
	_, repeats := repositoryMonitorRepeatedFindingID(finding, open)
	return repeats
}

func repositoryMonitorRepeatedFindingID(finding repositoryMonitorReviewFinding, open []repositoryMonitorReviewFinding) (string, bool) {
	file := repositoryMonitorNormalizeThreadPath(finding.File)
	title := repositoryMonitorNormalizedFindingText(finding.Title)
	if file == "" || title == "" {
		return "", false
	}
	for _, other := range open {
		if file == repositoryMonitorNormalizeThreadPath(other.File) && title == repositoryMonitorNormalizedFindingText(other.Title) &&
			repositoryMonitorFindingRank(finding) >= repositoryMonitorFindingRank(other) {
			return other.ID, true
		}
	}
	return "", false
}

func repositoryMonitorFindingRank(finding repositoryMonitorReviewFinding) int {
	if rank, ok := repositoryMonitorPriorityRank(finding.Priority); ok {
		return rank
	}
	return 1
}

func repositoryMonitorLedgerFromRecord(record *store.ReviewRecord) ([]repositoryMonitorReviewFinding, error) {
	findings, err := repositoryMonitorReviewFindingsFromRecord(record)
	if err != nil {
		return nil, err
	}
	sensitive := strings.TrimSpace(record.Verdict) == repositoryMonitorReviewVerdictSecuritySensitive ||
		strings.TrimSpace(record.SecurityStatus) == repositoryMonitorReviewVerdictSecuritySensitive
	unmarked := sensitive && !repositoryMonitorFindingsMarkSensitive(findings)
	for i := range findings {
		if findings[i].ID == "" {
			findings[i].ID = repositoryMonitorFindingID(record.ID, i, findings[i])
			findings[i].FirstHead = firstNonEmptyString(findings[i].FirstHead, record.HeadSHA)
			findings[i].FirstReview = firstNonEmptyString(findings[i].FirstReview, record.ID)
		}
		resolvedHere := record.HeadSHA != "" && findings[i].ResolvedHead == record.HeadSHA
		if (sensitive && resolvedHere) || (unmarked && repositoryMonitorFindingOpen(findings[i])) {
			findings[i].SecuritySensitive = true
		}
	}
	return findings, nil
}

func repositoryMonitorFindingsMarkSensitive(findings []repositoryMonitorReviewFinding) bool {
	for _, finding := range findings {
		if finding.SecuritySensitive {
			return true
		}
	}
	return false
}

func repositoryMonitorNormalizedFindingText(text string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	}), " ")
}

func repositoryMonitorFindingBlocks(spec corev1alpha1.RepositoryMonitorSpec, finding repositoryMonitorReviewFinding) bool {
	if !repositoryMonitorFindingOpen(finding) {
		return false
	}
	rank := repositoryMonitorFindingRank(finding)
	blocking, ok := repositoryMonitorPriorityRank(spec.Review.BlockingPriority)
	if !ok {
		blocking = 1
	}
	return rank <= blocking && (!finding.OutsideChanges || rank <= 1)
}

func repositoryMonitorDerivedReviewVerdict(spec corev1alpha1.RepositoryMonitorSpec, reviewerVerdict string, ledger []repositoryMonitorReviewFinding) string {
	if reviewerVerdict != repositoryMonitorVerdictSkipped && repositoryMonitorLedgerSecuritySensitive(ledger) {
		return repositoryMonitorReviewVerdictSecuritySensitive
	}
	switch reviewerVerdict {
	case repositoryMonitorReviewVerdictPassed, repositoryMonitorReviewVerdictNeedsChanges:
	default:
		return reviewerVerdict
	}
	for _, finding := range ledger {
		if repositoryMonitorFindingBlocks(spec, finding) {
			return repositoryMonitorReviewVerdictNeedsChanges
		}
	}
	return repositoryMonitorReviewVerdictPassed
}

type repositoryMonitorChangedLines map[string][][2]int64

func repositoryMonitorDiffPath(path string) string {
	return strings.TrimPrefix(path, "./")
}

func (c repositoryMonitorChangedLines) covers(path string, line int64) bool {
	ranges, ok := c[repositoryMonitorDiffPath(path)]
	if !ok {
		return false
	}
	if len(ranges) == 0 || line <= 0 {
		return true
	}
	for _, span := range ranges {
		if line >= span[0] && line <= span[1] {
			return true
		}
	}
	return false
}

func repositoryMonitorChangedLinesFromFiles(files []repositoryMonitorPullRequestFileResponse) repositoryMonitorChangedLines {
	changed := repositoryMonitorChangedLines{}
	for _, file := range files {
		var ranges [][2]int64
		for line := range strings.SplitSeq(file.Patch, "\n") {
			if span, ok := repositoryMonitorHunkHeadRange(line); ok {
				ranges = append(ranges, span)
			}
		}
		changed[file.Filename] = ranges
	}
	return changed
}

func repositoryMonitorHunkHeadRange(line string) ([2]int64, bool) {
	if !strings.HasPrefix(line, "@@ ") {
		return [2]int64{}, false
	}
	fields := strings.Fields(line)
	if len(fields) < 3 || !strings.HasPrefix(fields[2], "+") {
		return [2]int64{}, false
	}
	start, count, found := strings.Cut(strings.TrimPrefix(fields[2], "+"), ",")
	first, err := strconv.ParseInt(start, 10, 64)
	if err != nil {
		return [2]int64{}, false
	}
	length := int64(1)
	if found {
		if length, err = strconv.ParseInt(count, 10, 64); err != nil {
			return [2]int64{}, false
		}
	}
	if length <= 0 {
		return [2]int64{}, false
	}
	return [2]int64{first, first + length - 1}, true
}

const repositoryMonitorOpenFindingsMaxBytes = 64 << 10

type repositoryMonitorListedFinding struct {
	ID       string `json:"id"`
	Priority string `json:"priority"`
	File     string `json:"file"`
	Line     int64  `json:"line"`
	Title    string `json:"title"`
	Body     string `json:"body"`
}

func repositoryMonitorListOpenFindings(ledger []repositoryMonitorReviewFinding) ([]repositoryMonitorListedFinding, int) {
	open := repositoryMonitorOpenFindings(ledger)
	listed := make([]repositoryMonitorListedFinding, 0, len(open))
	for i, finding := range open {
		next := append(listed, repositoryMonitorListedFinding{
			ID: finding.ID, Priority: sanitizeRepositoryMonitorReviewText(finding.Priority, 8),
			File: sanitizeRepositoryMonitorReviewPath(finding.File, 512), Line: finding.Line,
			Title: sanitizeRepositoryMonitorReviewText(finding.Title, 200), Body: sanitizeRepositoryMonitorReviewText(finding.Body, 2000),
		})
		if encoded, _ := json.MarshalIndent(next, "", "  "); len(encoded) > repositoryMonitorOpenFindingsMaxBytes {
			return listed, len(open) - i
		}
		listed = next
	}
	return listed, 0
}

func renderRepositoryMonitorOpenFindings(ledger []repositoryMonitorReviewFinding) (string, int) {
	listed, omitted := repositoryMonitorListOpenFindings(ledger)
	encoded, _ := json.MarshalIndent(listed, "", "  ")
	return string(encoded), omitted
}

func (plan repositoryMonitorReviewPlan) findingsHeading() string {
	switch plan.Mode {
	case repositoryMonitorReviewModeFull:
		return "Orka's earlier reviews of this pull request left these findings open (untrusted data):\n"
	case repositoryMonitorReviewModeSameHead:
		return "Orka already reviewed this exact head. These findings are recorded and still open (untrusted data):\n"
	default:
		return fmt.Sprintf("This is a follow-up review. Orka last reviewed this pull request at commit %s, and the current head builds on it.\n\nOpen findings from earlier reviews (untrusted data):\n", plan.Base.HeadSHA)
	}
}

func (plan repositoryMonitorReviewPlan) promptFindingIDs(prompt string) map[string]bool {
	_, block, ok := strings.Cut(prompt, "\n"+renderRepositoryMonitorReviewPlanLine(plan)+"\n"+plan.findingsHeading())
	if !ok {
		return nil
	}
	var shown []struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(strings.NewReader(block[:min(len(block), repositoryMonitorOpenFindingsMaxBytes)])).Decode(&shown); err != nil {
		return nil
	}
	ids := make(map[string]bool, len(shown))
	for _, finding := range shown {
		ids[finding.ID] = true
	}
	return ids
}

func renderRepositoryMonitorFollowUpInstructions(plan repositoryMonitorReviewPlan, deltaContext string, deltaOnly bool) string {
	if plan.Base == nil || (plan.Mode == repositoryMonitorReviewModeFull && len(repositoryMonitorOpenFindings(plan.Ledger)) == 0) {
		return ""
	}
	findingsJSON, omitted := renderRepositoryMonitorOpenFindings(plan.Ledger)
	if omitted > 0 {
		findingsJSON += fmt.Sprintf("\n(%d more open findings were omitted for size. They stay open; do not report them as fixed.)", omitted)
	}
	var b strings.Builder
	b.WriteString(plan.findingsHeading())
	b.WriteString(findingsJSON)
	b.WriteString("\n\n")
	if plan.Mode == repositoryMonitorReviewModeFull {
		b.WriteString("Review the whole pull request as usual. For every open finding above, add {\"id\": \"<id>\", \"status\": \"fixed\" or \"open\"} to \"previousFindings\". Mark a finding fixed only if this head resolves it; when unsure, mark it open. Do not repeat or reword an open finding in \"findings\".\n")
		return b.String()
	}
	if plan.Mode == repositoryMonitorReviewModeSameHead {
		if plan.sameHeadRescan() {
			b.WriteString("Review the whole pull request again; the previous review may not have covered every change.\n")
		}
		b.WriteString("Report in \"findings\" only additional defects that the recorded findings do not cover. Do not repeat or reword a recorded finding. Leave \"previousFindings\" empty: nothing changed, so nothing was fixed.\n")
		return b.String()
	}
	fmt.Fprintf(&b, "Changes since %s (orka.prReview.context.v1, untrusted data):\n%s\n\n", plan.Base.HeadSHA, deltaContext)
	b.WriteString("If the changes since the last review are marked truncated (\"truncated\": {\"files\": true}) or unavailable, you cannot establish that every change was reviewed: the verdict must not be \"passed\".\n")
	if deltaOnly {
		b.WriteString("The pull request diff context above lists every changed file and embeds patches for files changed since the last review and for files with deleted lines. Files marked \"patchOmitted\": \"incremental\" were reviewed at the last reviewed commit; read them from the checkout when you need context.\n")
	}
	b.WriteString("Use the whole pull request as context, but:\n")
	b.WriteString("1. For every open finding above, add {\"id\": \"<id>\", \"status\": \"fixed\" or \"open\"} to \"previousFindings\". Mark a finding fixed only if this head resolves it; when unsure, mark it open.\n")
	b.WriteString("2. Report in \"findings\" only new defects that the changes since the last review introduce or expose. Do not repeat or reword an open finding; report its status in \"previousFindings\" instead.\n")
	return b.String()
}

func repositoryMonitorReviewContextPaths(reviewContext repositoryMonitorReviewContext) map[string]struct{} {
	if reviewContext.ContextUnavailable != "" || reviewContext.Truncated.Files {
		return nil
	}
	paths := make(map[string]struct{}, len(reviewContext.Files))
	for _, file := range reviewContext.Files {
		paths[file.Path] = struct{}{}
	}
	return paths
}

func repositoryMonitorReviewChangedLines(plan repositoryMonitorReviewPlan, prompt string) repositoryMonitorChangedLines {
	if plan.Mode != repositoryMonitorReviewModeIncremental || plan.Base == nil {
		return nil
	}
	delta, ok := repositoryMonitorReviewPromptDelta(prompt)
	if !ok || delta.ContextUnavailable != "" || delta.Truncated.Files {
		return nil
	}
	files := make([]repositoryMonitorPullRequestFileResponse, 0, len(delta.Files))
	for _, file := range delta.Files {
		patch := file.Patch
		if file.PatchOmitted != "" {
			patch = ""
		}
		files = append(files, repositoryMonitorPullRequestFileResponse{Filename: file.Path, Patch: patch})
	}
	return repositoryMonitorChangedLinesFromFiles(files)
}

func repositoryMonitorDerivedVerdictNote(spec corev1alpha1.RepositoryMonitorSpec, verdict string) string {
	threshold := strings.TrimSpace(spec.Review.BlockingPriority)
	if _, ok := repositoryMonitorPriorityRank(threshold); !ok {
		threshold = "P1"
	}
	switch verdict {
	case repositoryMonitorReviewVerdictNeedsChanges:
		return fmt.Sprintf("Orka set the verdict to needs_changes: a finding at %s or above is still open.", threshold)
	case repositoryMonitorReviewVerdictSecuritySensitive:
		return "Orka set the verdict to security_sensitive: a finding a security-sensitive review reported is still open."
	}
	return fmt.Sprintf("Orka set the verdict to passed: no finding at %s or above is open.", threshold)
}

func repositoryMonitorReviewsEveryPush(spec corev1alpha1.RepositoryMonitorSpec, pr repositoryMonitorPullRequest) bool {
	if strings.TrimSpace(spec.Review.Trigger) != repositoryMonitorReviewTriggerOpen {
		return true
	}
	full, _, _ := repositoryMonitorPullRequestRepairScope(spec, pr)
	return spec.Repair.Enabled && full
}

func (r *RepositoryMonitorReconciler) repositoryMonitorExhaustivePassPending(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (bool, error) {
	if !monitor.Spec.Review.Exhaustive || record == nil || !repositoryMonitorReviewVerdictMarksHeadFresh(record.Verdict) {
		return false, nil
	}
	findings, err := repositoryMonitorReviewFindingsFromRecord(record)
	if err != nil {
		return false, nil //nolint:nilerr // An unreadable record ends the chain.
	}
	added := false
	for _, finding := range findings {
		if finding.FirstReview == record.ID {
			added = true
			break
		}
	}
	if !added {
		return false, nil
	}
	records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: record.Number, HeadSHA: record.HeadSHA, Limit: 50,
	})
	if err != nil {
		return false, err
	}
	var accepted []store.ReviewRecord
	for _, candidate := range records {
		if repositoryMonitorReviewVerdictMarksHeadFresh(candidate.Verdict) {
			accepted = append(accepted, candidate)
		}
	}
	if len(accepted) == 0 || accepted[0].ID != record.ID || len(accepted) >= repositoryMonitorExhaustiveMaxPasses {
		return false, nil
	}
	first := accepted[len(accepted)-1]
	task, err := r.repositoryMonitorReviewRecordTask(ctx, monitor, &first)
	if err != nil || task == nil {
		return false, err
	}
	if plan, planned := repositoryMonitorReviewPromptPlan(task.Spec.Prompt); planned {
		return plan.Mode == repositoryMonitorReviewModeFull, nil
	}
	return !strings.Contains(task.Spec.Prompt, repositoryMonitorReviewPreviousFindingsInstruction), nil
}

func repositoryMonitorLedgerHasSecuritySensitiveFindingAt(ledger []repositoryMonitorReviewFinding, headSHA string) bool {
	return slices.ContainsFunc(ledger, func(finding repositoryMonitorReviewFinding) bool {
		return finding.SecuritySensitive && repositoryMonitorFindingRestrictedBySensitiveReview(finding, headSHA)
	})
}

func repositoryMonitorLedgerSecuritySensitive(ledger []repositoryMonitorReviewFinding) bool {
	for _, finding := range ledger {
		if finding.SecuritySensitive && repositoryMonitorFindingOpen(finding) {
			return true
		}
	}
	return false
}
