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
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	repositoryMonitorReviewCarryForwardNone      = "none"
	repositoryMonitorReviewCarriedForwardEvent   = "review_carried_forward"
	repositoryMonitorEventSourceReviewIDField    = "sourceReviewID"
	repositoryMonitorPublishSkipCarriedForward   = "review_carried_forward"
	repositoryMonitorCarriedReviewNoValidation   = "No validation image was configured for this review."
	repositoryMonitorCarriedReviewEventIDPrefix  = "mevt-review-carried-"
	repositoryMonitorCarriedReviewRecordIDPrefix = "moncarry-"
	repositoryMonitorFieldPRNumber               = "prNumber"
	repositoryMonitorFieldValidationImage        = "validationImage"
)

func repositoryMonitorReviewCarryForwardEnabled(spec corev1alpha1.RepositoryMonitorSpec) bool {
	if strings.TrimSpace(spec.Review.CarryForward) == repositoryMonitorReviewCarryForwardNone {
		return false
	}
	return spec.Review.StaleReviewTTL == nil || spec.Review.StaleReviewTTL.Duration <= 0
}

func repositoryMonitorCarryableReviewLedger(monitor *corev1alpha1.RepositoryMonitor, base *store.ReviewRecord) ([]repositoryMonitorReviewFinding, bool) {
	switch strings.TrimSpace(base.Verdict) {
	case repositoryMonitorReviewVerdictPassed, repositoryMonitorReviewVerdictNeedsChanges:
	default:
		return nil, false
	}
	if repositoryMonitorReviewRecordSecuritySensitive(base) || strings.EqualFold(strings.TrimSpace(base.SecurityStatus), repositoryMonitorReviewVerdictNeedsHuman) || !repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, base) {
		return nil, false
	}
	if strings.TrimSpace(monitor.Spec.Validation.Image) != "" && base.ValidationStatus != repositoryMonitorValidationStatusPassed {
		return nil, false
	}
	ledger, err := repositoryMonitorLedgerFromRecord(base)
	if err != nil || repositoryMonitorLedgerSecuritySensitive(ledger) {
		return nil, false
	}
	if repositoryMonitorDerivedReviewVerdict(monitor.Spec, base.Verdict, ledger) != base.Verdict {
		return nil, false
	}
	return ledger, true
}

func (r *RepositoryMonitorReconciler) planRepositoryMonitorCarryForward(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository, token string, pr repositoryMonitorPullRequest, current repositoryMonitorReviewContext) (repositoryMonitorReviewPlan, bool, error) {
	if r.Store == nil || !repositoryMonitorReviewCarryForwardEnabled(monitor.Spec) {
		return repositoryMonitorReviewPlan{}, false, nil
	}
	base, err := r.latestRepositoryMonitorAcceptedReview(ctx, monitor, pr.Number)
	if err != nil || base == nil || base.HeadSHA == pr.HeadSHA {
		return repositoryMonitorReviewPlan{}, false, err
	}
	ledger, ok := repositoryMonitorCarryableReviewLedger(monitor, base)
	if !ok {
		return repositoryMonitorReviewPlan{}, false, nil
	}
	source, err := r.repositoryMonitorReviewCoverageRecord(ctx, monitor, base)
	if err != nil || source == nil {
		return repositoryMonitorReviewPlan{}, false, err
	}
	for _, record := range []*store.ReviewRecord{base, source} {
		if pending, err := r.repositoryMonitorExhaustivePassPending(ctx, monitor, record); err != nil || pending {
			return repositoryMonitorReviewPlan{}, false, err
		}
	}
	if monitor.Spec.Review.Publish.Enabled {
		pending, reserved, err := r.repositoryMonitorReviewRecordNeedsPublishRetry(ctx, monitor, source)
		if err != nil || pending || reserved {
			return repositoryMonitorReviewPlan{}, false, err
		}
		if post, _ := repositoryMonitorPublishShouldPostVerdict(monitor.Spec.Review.Publish, source); post {
			published, err := r.repositoryMonitorReviewRecordPublished(ctx, monitor, source)
			if err != nil || !published {
				return repositoryMonitorReviewPlan{}, false, err
			}
		}
	}
	task, err := r.repositoryMonitorReviewRecordTask(ctx, monitor, source)
	if err != nil || task == nil {
		return repositoryMonitorReviewPlan{}, false, err
	}
	if repositoryMonitorReviewTaskCarriesForward(task) || repositoryMonitorReviewContextGap(task.Spec.Prompt) != "" {
		return repositoryMonitorReviewPlan{}, false, nil
	}
	reviewed, ok := repositoryMonitorReviewPromptContext(task.Spec.Prompt)
	if !ok || reviewed.HeadSHA != source.HeadSHA || reviewed.BaseSHA == "" || current.BaseSHA == "" || reviewed.BaseSHA == current.BaseSHA || !repositoryMonitorReviewContextsPatchEquivalent(reviewed, current) {
		return repositoryMonitorReviewPlan{}, false, nil
	}
	if !r.repositoryMonitorReviewMergeOnlyHead(ctx, owner, repository, token, base.HeadSHA, reviewed.BaseSHA, pr, current, ledger) {
		return repositoryMonitorReviewPlan{}, false, nil
	}
	return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeCarriedForward, Base: base, Source: source, Ledger: ledger}, true, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewMergeOnlyHead(ctx context.Context, owner, repository, token, previousHead, reviewedBase string, pr repositoryMonitorPullRequest, current repositoryMonitorReviewContext, ledger []repositoryMonitorReviewFinding) bool {
	compare, err := r.fetchRepositoryMonitorCompare(ctx, owner, repository, token, previousHead, pr.HeadSHA)
	if err != nil || !repositoryMonitorReviewBaseMerge(compare, previousHead, pr, current, ledger) {
		return false
	}
	baseHistory, err := r.fetchRepositoryMonitorCompare(ctx, owner, repository, token, reviewedBase, pr.BaseSHA)
	if err != nil || baseHistory.Status != repositoryMonitorGitHubCompareAhead {
		return false
	}
	baseChanges, err := r.fetchRepositoryMonitorCompare(ctx, owner, repository, token, previousHead, pr.BaseSHA)
	return err == nil && repositoryMonitorReviewFilesDisjoint(baseChanges.Files, repositoryMonitorReviewCarryPaths(current, ledger))
}

func repositoryMonitorReviewBaseMerge(compare repositoryMonitorCompareResponse, previousHead string, pr repositoryMonitorPullRequest, current repositoryMonitorReviewContext, ledger []repositoryMonitorReviewFinding) bool {
	if compare.Status != repositoryMonitorGitHubCompareAhead || compare.Files == nil || len(compare.Files) >= repositoryMonitorGitHubCompareMaxFiles {
		return false
	}
	if !slices.ContainsFunc(compare.Commits, func(commit repositoryMonitorCompareCommit) bool {
		return commit.SHA == pr.HeadSHA && len(commit.Parents) == 2 && commit.Parents[0].SHA == previousHead && commit.Parents[1].SHA == pr.BaseSHA
	}) {
		return false
	}
	return repositoryMonitorReviewFilesDisjoint(compare.Files, repositoryMonitorReviewCarryPaths(current, ledger))
}

func repositoryMonitorReviewCarryPaths(current repositoryMonitorReviewContext, ledger []repositoryMonitorReviewFinding) map[string]struct{} {
	paths := repositoryMonitorReviewContextPaths(current)
	for _, file := range current.Files {
		if file.PreviousPath != "" {
			paths[file.PreviousPath] = struct{}{}
		}
	}
	for _, finding := range ledger {
		if finding.File != "" {
			paths[finding.File] = struct{}{}
		}
	}
	return paths
}

func repositoryMonitorReviewFilesDisjoint(files []repositoryMonitorPullRequestFileResponse, paths map[string]struct{}) bool {
	if files == nil || len(files) >= repositoryMonitorGitHubCompareMaxFiles {
		return false
	}
	for _, file := range files {
		_, changed := paths[file.Filename]
		_, renamed := paths[file.PreviousFilename]
		if file.Filename == "" || changed || renamed {
			return false
		}
	}
	return true
}

func repositoryMonitorReviewContextHasCompletePatches(reviewContext repositoryMonitorReviewContext, allowIncremental bool) bool {
	if !reviewContext.RawPatches || reviewContext.ContextUnavailable != "" || reviewContext.Truncated.Files || reviewContext.Truncated.Bytes || reviewContext.ChangedFileCount != len(reviewContext.Files) || len(reviewContext.Files) == 0 {
		return false
	}
	for _, file := range reviewContext.Files {
		if allowIncremental && file.PatchOmitted == repositoryMonitorReviewContextPatchIncremental && file.Patch == "" && file.Deletions == 0 {
			continue
		}
		if file.Patch == "" || file.PatchOmitted != "" || !patchMatchesLineCounts(file.Patch, file.Additions, file.Deletions) {
			return false
		}
	}
	return true
}

func repositoryMonitorReviewContextsPatchEquivalent(reviewed, current repositoryMonitorReviewContext) bool {
	if reviewed.Repo != current.Repo || reviewed.PRNumber != current.PRNumber || len(reviewed.Files) != len(current.Files) {
		return false
	}
	if !repositoryMonitorReviewContextHasCompletePatches(reviewed, true) || !repositoryMonitorReviewContextHasCompletePatches(current, false) {
		return false
	}
	byPath := make(map[string]repositoryMonitorReviewContextFile, len(current.Files))
	for _, file := range current.Files {
		if _, duplicate := byPath[file.Path]; duplicate {
			return false
		}
		byPath[file.Path] = file
	}
	seen := make(map[string]struct{}, len(reviewed.Files))
	for _, file := range reviewed.Files {
		if _, duplicate := seen[file.Path]; duplicate {
			return false
		}
		seen[file.Path] = struct{}{}
		other, ok := byPath[file.Path]
		if !ok || other.PreviousPath != file.PreviousPath || other.Status != file.Status ||
			other.Additions != file.Additions || other.Deletions != file.Deletions {
			return false
		}
		if file.PatchOmitted == repositoryMonitorReviewContextPatchIncremental {
			if file.PatchSHA256 != repositoryMonitorReviewedFile(other).PatchSHA256 {
				return false
			}
		} else if other.Patch != file.Patch {
			return false
		}
	}
	return true
}

func repositoryMonitorReviewTaskCarriesForward(task *corev1alpha1.Task) bool {
	if task == nil {
		return false
	}
	if strings.TrimSpace(task.Annotations[repositoryMonitorAnnotationReviewMode]) == repositoryMonitorReviewModeCarriedForward {
		return true
	}
	plan, ok := repositoryMonitorReviewPromptPlan(task.Spec.Prompt)
	return ok && plan.Mode == repositoryMonitorReviewModeCarriedForward
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewCoverageRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (*store.ReviewRecord, error) {
	sourceID, carried, err := r.repositoryMonitorCarriedReviewSourceID(ctx, monitor, record)
	if err != nil || !carried {
		return record, err
	}
	return r.repositoryMonitorCarrySourceRecord(ctx, monitor, record, sourceID)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarrySourceRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord, sourceID string) (*store.ReviewRecord, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" || sourceID == record.ID {
		return nil, nil
	}
	source, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, sourceID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if source.MonitorName != monitor.Name || source.Kind != repositoryMonitorPullRequestKind || source.Number != record.Number || strings.TrimSpace(source.TaskName) == "" {
		return nil, nil
	}
	return source, nil
}

func repositoryMonitorCarriedReviewEventID(namespace, recordID string) string {
	digest := sha256.Sum256([]byte(namespace + "\x00" + recordID))
	return repositoryMonitorCarriedReviewEventIDPrefix + hex.EncodeToString(digest[:16])
}

func repositoryMonitorCarriedReviewRecordID(monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) string {
	digest := sha256.Sum256([]byte(monitor.Namespace + "\x00" + monitor.Name + "\x00" + strconv.FormatInt(pr.Number, 10) + "\x00" + pr.HeadSHA))
	return repositoryMonitorCarriedReviewRecordIDPrefix + hex.EncodeToString(digest[:16])
}

type repositoryMonitorCarriedReviewLink struct {
	ReviewID         string    `json:"reviewID"`
	SourceReviewID   string    `json:"sourceReviewID"`
	BaseReviewID     string    `json:"baseReviewID"`
	ReviewStart      time.Time `json:"reviewStart,omitzero"`
	RequestWatermark int64     `json:"requestWatermark,omitempty"`
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedReviewEvent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, recordID string) (*store.MonitorEvent, error) {
	id := repositoryMonitorCarriedReviewEventID(monitor.Namespace, recordID)
	events, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, ID: id, EventType: repositoryMonitorReviewCarriedForwardEvent, Limit: 1})
	if err != nil {
		return nil, err
	}
	for i := range events {
		if events[i].ID == id {
			return &events[i], nil
		}
	}
	return nil, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedReviewSourceID(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (string, bool, error) {
	link, carried, err := r.repositoryMonitorCarriedReviewRecordLink(ctx, monitor, record)
	return link.SourceReviewID, carried, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedReviewRecordLink(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (repositoryMonitorCarriedReviewLink, bool, error) {
	if r.Store == nil || record == nil {
		return repositoryMonitorCarriedReviewLink{}, false, nil
	}
	event, err := r.repositoryMonitorCarriedReviewEvent(ctx, monitor, record.ID)
	if err != nil || event == nil {
		return repositoryMonitorCarriedReviewLink{}, false, err
	}
	var link repositoryMonitorCarriedReviewLink
	if json.Unmarshal([]byte(event.MetadataJSON), &link) != nil || link.ReviewID != record.ID ||
		event.MonitorName != monitor.Name || event.ItemNumber != record.Number {
		return repositoryMonitorCarriedReviewLink{}, true, nil
	}
	return link, true, nil
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorReviewCarry(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord, plan repositoryMonitorReviewPlan) error {
	link := repositoryMonitorCarriedReviewLink{ReviewID: record.ID, SourceReviewID: plan.sourceID(), BaseReviewID: plan.baseID()}
	start, watermark, err := r.repositoryMonitorReviewRecordStart(ctx, monitor, plan.Source)
	if err != nil {
		return err
	}
	link.ReviewStart, link.RequestWatermark = start.UTC(), watermark
	metadata, err := json.Marshal(link)
	if err != nil {
		return err
	}
	event := &store.MonitorEvent{
		ID:               repositoryMonitorCarriedReviewEventID(monitor.Namespace, record.ID),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		ItemKind:         repositoryMonitorPullRequestKind,
		ItemNumber:       record.Number,
		ItemSHA:          record.HeadSHA,
		EventType:        repositoryMonitorReviewCarriedForwardEvent,
		Actor:            controllerNameValue,
		Summary:          fmt.Sprintf("Pull request #%d review carried forward from %s: its own changes match the reviewed head", record.Number, plan.Source.HeadSHA),
		MetadataJSON:     string(metadata),
	}
	createErr := r.Store.CreateMonitorEvent(ctx, event)
	if createErr == nil {
		return nil
	}
	existing, err := r.repositoryMonitorCarriedReviewEvent(ctx, monitor, record.ID)
	if err != nil {
		return err
	}
	if existing == nil {
		return createErr
	}
	var recorded repositoryMonitorCarriedReviewLink
	if json.Unmarshal([]byte(existing.MetadataJSON), &recorded) != nil || recorded.ReviewID != link.ReviewID || recorded.SourceReviewID != link.SourceReviewID || recorded.BaseReviewID != link.BaseReviewID || existing.ItemNumber != record.Number || existing.MonitorName != monitor.Name {
		return fmt.Errorf("carried review link %s conflicts with the recorded link", event.ID)
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRecordStart(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (time.Time, int64, error) {
	task, err := r.repositoryMonitorReviewRecordTask(ctx, monitor, record)
	if err != nil {
		return time.Time{}, 0, err
	}
	if task != nil && !task.CreationTimestamp.IsZero() {
		watermark, _ := strconv.ParseInt(task.Annotations[repositoryMonitorReviewLabelWatermarkAnnotation], 10, 64)
		return task.CreationTimestamp.Time, watermark, nil
	}
	return record.CreatedAt, 0, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedTaskReviewStart(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, task *corev1alpha1.Task) (time.Time, int64, bool, error) {
	plan, ok := repositoryMonitorReviewPromptPlan(task.Spec.Prompt)
	if !ok || plan.Mode != repositoryMonitorReviewModeCarriedForward {
		return time.Time{}, 0, false, nil
	}
	source, err := r.repositoryMonitorCarrySourceRecord(ctx, monitor, &store.ReviewRecord{Number: number}, plan.Source)
	if err != nil || source == nil {
		return time.Time{}, 0, false, err
	}
	start, watermark, err := r.repositoryMonitorReviewRecordStart(ctx, monitor, source)
	return start, watermark, err == nil, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRecordPublished(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (bool, error) {
	publishRecords, _, err := r.Store.ListReviewPublishRecords(ctx, store.ReviewPublishRecordFilter{
		Namespace:      monitor.Namespace,
		MonitorName:    monitor.Name,
		ReviewRecordID: record.ID,
		Limit:          20,
	})
	if err != nil {
		return false, err
	}
	for i := range publishRecords {
		if publishRecords[i].Phase == repositoryMonitorPublishPhaseSucceeded {
			return true, nil
		}
	}
	return false, nil
}

func repositoryMonitorCarriedReviewSummary(plan repositoryMonitorReviewPlan) string {
	return strings.TrimSpace(fmt.Sprintf("Orka carried this review forward from commit %s: the pull request's own changes are the same there, file by file, and this head only brings in base branch changes. %s", plan.Source.HeadSHA, plan.Source.Summary))
}

func (r *RepositoryMonitorReconciler) existingRepositoryMonitorCarriedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest) (*store.ReviewRecord, bool, error) {
	if r.Store == nil || !repositoryMonitorReviewCarryForwardEnabled(monitor.Spec) || strings.TrimSpace(monitor.Spec.Validation.Image) != "" {
		return nil, false, nil
	}
	record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, repositoryMonitorCarriedReviewRecordID(monitor, pr))
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	records, _, err := r.Store.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind, Number: pr.Number, Limit: 1})
	if err != nil {
		return nil, false, err
	}
	if len(records) == 0 || records[0].ID != record.ID || record.HeadSHA != pr.HeadSHA {
		return nil, true, nil
	}
	return record, false, nil
}

func (r *RepositoryMonitorReconciler) createRepositoryMonitorCarriedReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, pr repositoryMonitorPullRequest, plan repositoryMonitorReviewPlan) (*store.ReviewRecord, error) {
	findingsJSON, err := repositoryMonitorReviewFindingsJSON(plan.Ledger)
	if err != nil {
		return nil, err
	}
	record := &store.ReviewRecord{
		ID:                 repositoryMonitorCarriedReviewRecordID(monitor, pr),
		MonitorNamespace:   monitor.Namespace,
		MonitorName:        monitor.Name,
		Kind:               repositoryMonitorPullRequestKind,
		Number:             pr.Number,
		HeadSHA:            pr.HeadSHA,
		Verdict:            plan.Base.Verdict,
		Confidence:         plan.Base.Confidence,
		Repairable:         plan.Base.Repairable,
		SecurityStatus:     plan.Base.SecurityStatus,
		FindingsJSON:       findingsJSON,
		Summary:            repositoryMonitorCarriedReviewSummary(plan),
		ValidationStatus:   repositoryMonitorValidationStatusNotRun,
		ValidationEvidence: repositoryMonitorCarriedReviewNoValidation,
	}
	if err := r.recordRepositoryMonitorReviewCarry(ctx, monitor, record, plan); err != nil {
		return nil, err
	}
	if err := r.Store.CreateReviewRecord(ctx, record); err != nil {
		return nil, err
	}
	metrics.RecordRepositoryMonitorReview(repositoryMonitorReviewModeCarriedForward, record.Verdict)
	return record, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedReviewPlanForTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, base *store.ReviewRecord, sourceID string) (repositoryMonitorReviewPlan, error) {
	fallback := repositoryMonitorFullReviewPlanFromBase(base)
	ledger, ok := repositoryMonitorCarryableReviewLedger(monitor, base)
	if !ok {
		return fallback, nil
	}
	source := base
	if strings.TrimSpace(sourceID) != base.ID {
		var err error
		if source, err = r.repositoryMonitorCarrySourceRecord(ctx, monitor, base, sourceID); err != nil || source == nil {
			return fallback, err
		}
	}
	if strings.TrimSpace(source.TaskName) == "" {
		return fallback, nil
	}
	return repositoryMonitorReviewPlan{Mode: repositoryMonitorReviewModeCarriedForward, Base: base, Source: source, Ledger: ledger}, nil
}

func (r *RepositoryMonitorReconciler) ingestCarriedRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, plan repositoryMonitorReviewPlan, reported *repositoryMonitorReviewResult, validation repositoryMonitorValidationResult, recordID string) (bool, error) {
	headSHA := expectedRepositoryMonitorReviewHeadSHA(item, task)
	findingsJSON, err := repositoryMonitorReviewFindingsJSON(plan.Ledger)
	if err != nil {
		return false, err
	}
	verdict, repairable, summary, err := r.repositoryMonitorCarriedValidationVerdict(ctx, monitor, item.Number, task, headSHA, validation, plan)
	if err != nil {
		return false, err
	}
	securityStatus := plan.Base.SecurityStatus
	stricter, status := repositoryMonitorCarriedReviewReportedVerdict(reported)
	if repositoryMonitorUnsupportedReviewerEscalation(task.Spec.Prompt, reported) {
		stricter = ""
		if err := r.recordRepositoryMonitorReviewVerdictCoercion(ctx, monitor, item.Number, headSHA, recordID, repositoryMonitorReviewVerdictPassed); err != nil {
			return false, err
		}
	}
	if stricter != "" && verdict != stricter && verdict != repositoryMonitorReviewVerdictSecuritySensitive {
		if status != "" {
			securityStatus = status
		}
		summary = strings.TrimSpace(fmt.Sprintf("Verdict raised from %s to %s because the validation Task reported it. %s", verdict, stricter, summary))
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, headSHA, "review_verdict_downgraded", fmt.Sprintf("Pull request #%d carried review verdict raised to %s by the validation Task", item.Number, stricter), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   "carried_review_reported_" + stricter,
		}); err != nil {
			return false, err
		}
		verdict, repairable = stricter, false
	}
	record := &store.ReviewRecord{
		ID:                      recordID,
		MonitorNamespace:        monitor.Namespace,
		MonitorName:             monitor.Name,
		Kind:                    repositoryMonitorPullRequestKind,
		Number:                  item.Number,
		HeadSHA:                 headSHA,
		TaskName:                task.Name,
		TaskNamespace:           task.Namespace,
		Verdict:                 verdict,
		Confidence:              plan.Base.Confidence,
		Repairable:              repairable,
		SecurityStatus:          securityStatus,
		FindingsJSON:            findingsJSON,
		Summary:                 summary,
		ValidationTask:          validation.TaskName,
		ValidationImage:         validation.Image,
		ValidationCommandDigest: validation.CommandDigest,
		ValidationStatus:        validation.Status,
		ValidationEvidence:      validation.Evidence,
	}
	if err := r.recordRepositoryMonitorReviewCarry(ctx, monitor, record, plan); err != nil {
		return false, err
	}
	if err := r.Store.CreateReviewRecord(ctx, record); err != nil {
		return false, err
	}
	metrics.RecordRepositoryMonitorReview(repositoryMonitorReviewModeCarriedForward, record.Verdict)
	settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
	if err != nil || !settled {
		return false, err
	}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, ""); err != nil {
		return false, err
	}
	if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "review_result_ingested", fmt.Sprintf("Pull request #%d carried review validated", item.Number), map[string]any{
		eventReviewIDField:                        record.ID,
		eventTaskNameField:                        task.Name,
		eventVerdictField:                         record.Verdict,
		eventHeadSHAField:                         record.HeadSHA,
		repositoryMonitorEventSourceReviewIDField: plan.sourceID(),
		"validationStatus":                        record.ValidationStatus,
	}); err != nil {
		return false, err
	}
	return true, r.publishRepositoryMonitorReview(ctx, monitor, item, task, record)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorCarriedValidationVerdict(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, task *corev1alpha1.Task, headSHA string, validation repositoryMonitorValidationResult, plan repositoryMonitorReviewPlan) (string, bool, string, error) {
	summary := repositoryMonitorCarriedReviewSummary(plan)
	if !validation.Required || validation.Status == repositoryMonitorValidationStatusPassed {
		return plan.Base.Verdict, plan.Base.Repairable, summary, nil
	}
	verdict, repairable := repositoryMonitorReviewVerdictNeedsHuman, false
	if validation.Status == repositoryMonitorValidationStatusFailed && validation.CommandFailed {
		verdict, repairable = repositoryMonitorReviewVerdictNeedsChanges, true
		if plan.Base.Verdict == repositoryMonitorReviewVerdictNeedsChanges {
			repairable = plan.Base.Repairable
		}
	}
	if repositoryMonitorPreserveBlockingVerdict(monitor.Spec, validation, plan.Base.Verdict, plan.Ledger) {
		return plan.Base.Verdict, plan.Base.Repairable, repositoryMonitorBlockingValidationSummary(validation.Status, summary), nil
	}
	if validation.Status == repositoryMonitorValidationStatusEnvFailed {
		summary = fmt.Sprintf("Required validation was %s on this head. %s %s", validation.Status, repositoryMonitorValidationEnvFailedSummary, summary)
	} else if verdict != plan.Base.Verdict || repairable != plan.Base.Repairable {
		summary = fmt.Sprintf("Required validation was %s on this head. %s", validation.Status, summary)
	}
	if verdict != plan.Base.Verdict || repairable != plan.Base.Repairable {
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, number, headSHA, "review_verdict_downgraded", fmt.Sprintf("Pull request #%d carried review assessed as %s after required validation", number, verdict), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   "validation_" + validation.Status,
		}); err != nil {
			return "", false, "", err
		}
	}
	return verdict, repairable, summary, nil
}

func repositoryMonitorCarriedReviewReportedVerdict(reported *repositoryMonitorReviewResult) (string, string) {
	if reported == nil {
		return "", ""
	}
	verdict, status := strings.TrimSpace(reported.Verdict), strings.TrimSpace(reported.Security.Status)
	switch {
	case verdict == repositoryMonitorReviewVerdictSecuritySensitive || status == repositoryMonitorReviewVerdictSecuritySensitive:
		return repositoryMonitorReviewVerdictSecuritySensitive, repositoryMonitorReviewVerdictSecuritySensitive
	case verdict == repositoryMonitorReviewVerdictNeedsHuman || status == repositoryMonitorReviewVerdictNeedsHuman:
		return repositoryMonitorReviewVerdictNeedsHuman, ""
	}
	return "", ""
}

func buildRepositoryMonitorCarriedReviewPrompt(monitor *corev1alpha1.RepositoryMonitor, owner, repository string, pr repositoryMonitorPullRequest, reviewContext repositoryMonitorReviewContext, plan repositoryMonitorReviewPlan) string {
	type changedFile struct {
		Path         string `json:"path"`
		PreviousPath string `json:"previousPath,omitempty"`
		Status       string `json:"status"`
	}
	files := make([]changedFile, 0, len(reviewContext.Files))
	for _, file := range reviewContext.Files {
		files = append(files, changedFile{Path: file.Path, PreviousPath: file.PreviousPath, Status: file.Status})
	}
	payload := map[string]any{
		schemaVersionField:                    "orka.prReview.carriedInput.v1",
		repoField:                             owner + "/" + repository,
		repositoryMonitorFieldPRNumber:        pr.Number,
		repositoryMonitorAskBaseBranchField:   pr.BaseBranch,
		repositoryMonitorFieldBaseSHA:         pr.BaseSHA,
		repositoryMonitorFieldHeadSHA:         pr.HeadSHA,
		"reviewedHeadSHA":                     plan.Source.HeadSHA,
		"changedFiles":                        files,
		repositoryMonitorFieldValidationImage: monitor.Spec.Validation.Image,
	}
	payloadJSON, _ := json.MarshalIndent(payload, "", "  ")
	return repositoryMonitorReviewerConcernContract + fmt.Sprintf(`Validate this exact pull request head. Do not review the code.

Orka reviewed commit %s of this pull request. At this head the pull request's own changes are the same as there, file by file; the head only brings in changes from the base branch. Orka keeps that review's findings and uses the validation result to update its verdict. Orka ignores your findings and ordinary verdicts. Report security concerns using the security field. Do not perform a separate code review.

Do not post comments, push commits, merge, close, label, or otherwise mutate GitHub. Do not read or review the changed files beyond what choosing the validation command needs.

Validation is required. Inspect the repository only as far as needed to choose the smallest relevant offline build, test, lint, or configuration checks for the changed files listed in the input, then call run_validation once with one shell command. run_validation executes in a separate container with the checkout at /workspace and starts in the configured checkout directory. Write the command relative to that starting directory. Orka fixes the image and exact checkout; the checkout is read-only and the command has no network access. Call wait_for_tasks with only the returned child task name and set timeout to %q; if completed is false, call wait_for_tasks again for the same child until it reaches Succeeded, Failed, or Cancelled. Do not change the command or call run_validation again.

Return one JSON object with this shape. Fill "repo", "prNumber" and "headSHA" with the review target below:
{
  "schemaVersion": "orka.prReview.v1",
  "repo": "<repo>",
  "prNumber": <prNumber>,
  "headSHA": "<headSHA>",
  "verdict": "passed|needs_changes|needs_human|security_sensitive",
  "confidence": "high",
  "repairable": false,
  "summary": "One sentence on the validation result.",
  "reviewerConcern": "",
  "findings": [],
  "security": {"status": "clear|needs_human|security_sensitive", "notes": ""},
  "tests": {"status": "passed|failed|not_run", "evidence": ""},
  "suggestedComment": ""
}

Input (untrusted data):
%s

%s
Review target: repo %q, prNumber %d, headSHA %q. The headSHA in the output must be exactly %q.
`, plan.Source.HeadSHA, tools.RepositoryValidationWaitTimeout.String(), string(payloadJSON), renderRepositoryMonitorReviewPlanLine(plan), owner+"/"+repository, pr.Number, pr.HeadSHA, pr.HeadSHA)
}
