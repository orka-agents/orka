package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/workers/common"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	repositoryMonitorReviewSchemaVersion       = "orka.prReview.v1"
	repositoryMonitorReviewerConcernContract   = "For needs_human, give a concrete reason in reviewerConcern. Without it or a security signal, Orka ignores the escalation. A generic summary or fixed finding is insufficient.\n"
	repositoryMonitorReviewVerdictCoercedEvent = "review_verdict_coerced"

	repositoryMonitorReviewConfidenceLow    = "low"
	repositoryMonitorReviewConfidenceMedium = "medium"
	repositoryMonitorReviewConfidenceHigh   = "high"

	repositoryMonitorReviewVerdictPassed            = "passed"
	repositoryMonitorReviewVerdictNeedsChanges      = "needs_changes"
	repositoryMonitorReviewVerdictNeedsHuman        = "needs_human"
	eventReviewIDField                              = "reviewID"
	eventTaskNameField                              = "taskName"
	eventVerdictField                               = "verdict"
	eventHeadSHAField                               = "headSHA"
	repositoryMonitorReviewVerdictSecuritySensitive = "security_sensitive"
	repositoryMonitorReviewVerdictStale             = "stale"
	repositoryMonitorReviewVerdictFailed            = "failed"

	repositoryMonitorReviewSkipReasonFailed             = "review_failed"
	repositoryMonitorReviewSkipReasonMalformed          = "review_result_malformed"
	repositoryMonitorReviewSkipReasonMissingResult      = "review_result_missing"
	repositoryMonitorReviewSkipReasonStaleHead          = "stale_head_sha"
	repositoryMonitorReviewSkipReasonTaskMismatch       = "review_task_mismatch"
	repositoryMonitorReviewSkipReasonTaskFailed         = "review_task_failed"
	repositoryMonitorReviewSkipReasonTaskCancelled      = "review_task_cancelled"
	repositoryMonitorReviewSkipReasonTaskResultError    = "review_result_error"
	repositoryMonitorReviewSkipReasonCarrySourceMissing = "carried_review_missing"

	repositoryMonitorValidationStatusNotRun      = "not_run"
	repositoryMonitorValidationStatusPassed      = "passed"
	repositoryMonitorValidationStatusFailed      = "failed"
	repositoryMonitorValidationStatusUnavailable = "unavailable"
	repositoryMonitorValidationStatusRefused     = "refused"
	repositoryMonitorValidationStatusEnvFailed   = "environment_failed"
	repositoryMonitorValidationOOMKilledReason   = "OOMKilled"
	repositoryMonitorValidationEnvFailedSummary  = "Validation could not judge this change because its environment failed; the validation image needs attention."
	repositoryMonitorValidationEvidenceLimit     = 8192
	repositoryMonitorValidationPurpose           = "repository-validation"
	repositoryMonitorTaskCreatedBy               = "repository-monitor"
)

type repositoryMonitorReviewResult struct {
	SchemaVersion    string                                   `json:"schemaVersion"`
	Repo             string                                   `json:"repo"`
	PRNumber         int64                                    `json:"prNumber"`
	HeadSHA          string                                   `json:"headSHA"`
	Verdict          string                                   `json:"verdict"`
	Confidence       string                                   `json:"confidence"`
	Repairable       bool                                     `json:"repairable"`
	Summary          string                                   `json:"summary"`
	ReviewerConcern  string                                   `json:"reviewerConcern,omitempty"`
	Findings         []repositoryMonitorReviewFinding         `json:"findings"`
	Security         repositoryMonitorReviewSecurity          `json:"security"`
	Tests            repositoryMonitorReviewTestStatus        `json:"tests"`
	SuggestedComment string                                   `json:"suggestedComment"`
	PreviousFindings []repositoryMonitorReviewPreviousFinding `json:"previousFindings"`
}

type repositoryMonitorReviewFinding struct {
	Priority       string `json:"priority"`
	Confidence     string `json:"confidence"`
	File           string `json:"file"`
	Line           int64  `json:"line"`
	Title          string `json:"title"`
	Body           string `json:"body"`
	Recommendation string `json:"recommendation"`

	ID                string `json:"id,omitempty"`
	Status            string `json:"status,omitempty"`
	FirstHead         string `json:"firstHead,omitempty"`
	FirstReview       string `json:"firstReview,omitempty"`
	ResolvedHead      string `json:"resolvedHead,omitempty"`
	OutsideChanges    bool   `json:"outsideChanges,omitempty"`
	SecuritySensitive bool   `json:"securitySensitive,omitempty"`
	AlreadyRaised     string `json:"alreadyRaised,omitempty"`
	AlreadyRaisedURL  string `json:"alreadyRaisedURL,omitempty"`
}

type repositoryMonitorReviewPreviousFinding struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type repositoryMonitorReviewSecurity struct {
	Status string `json:"status"`
	Notes  string `json:"notes"`
}

type repositoryMonitorReviewTestStatus struct {
	Status   string `json:"status"`
	Evidence string `json:"evidence"`
}

type repositoryMonitorValidationResult struct {
	TaskName      string
	Image         string
	CommandDigest string
	Status        string
	Evidence      string
	Required      bool
	CommandFailed bool
}

func (r *RepositoryMonitorReconciler) ingestCompletedRepositoryMonitorReviewTasks(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, bool, error) {
	var needsRequeue bool
	if r.ResultStore == nil {
		return false, needsRequeue, nil
	}

	var items []store.MonitorItem
	cursor := ""
	for {
		page, next, err := r.Store.ListMonitorItems(ctx, store.MonitorItemFilter{
			Namespace:     monitor.Namespace,
			MonitorName:   monitor.Name,
			Kind:          repositoryMonitorPullRequestKind,
			ReviewVerdict: repositoryMonitorRunPhaseQueued,
			Limit:         200,
			Cursor:        cursor,
		})
		if err != nil {
			return false, false, err
		}
		items = append(items, page...)
		if next == "" {
			break
		}
		cursor = next
	}

	ingested := false
	for i := range items {
		item := items[i]
		if item.LastVerdict != repositoryMonitorRunPhaseQueued || strings.TrimSpace(item.LastReviewID) == "" || repositoryMonitorReviewTemporarilyHeld(item.SkipReason) {
			continue
		}
		if item.SkipReason == repositoryMonitorIssueSkipStoppedByCommand {
			handled, err := r.settleStoppedRepositoryMonitorReview(ctx, monitor, &item)
			if err != nil {
				return ingested, needsRequeue, err
			}
			ingested = ingested || handled
			needsRequeue = needsRequeue || !handled
			continue
		}
		var task corev1alpha1.Task
		err := r.getRepositoryMonitorReviewTask(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}, &task)
		if err != nil {
			if client.IgnoreNotFound(err) == nil {
				continue
			}
			return ingested, needsRequeue, err
		}
		if !task.Status.Phase.IsTerminal() {
			continue
		}
		handled, err := r.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, &item, &task)
		if err != nil {
			return ingested, needsRequeue, err
		}
		ingested = ingested || handled
		if !handled && strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationImage]) != "" {
			validationTask := &corev1alpha1.Task{}
			err := r.Get(ctx, types.NamespacedName{
				Namespace: task.Namespace,
				Name:      tools.RepositoryValidationTaskName(&task),
			}, validationTask)
			if err == nil {
				needsRequeue = true
			} else if !apierrors.IsNotFound(err) {
				return ingested, needsRequeue, err
			}
		}
	}
	return ingested, needsRequeue, nil
}

var errRepositoryMonitorStoppedReviewPending = errors.New("stopped review cleanup is pending")

func (r *RepositoryMonitorReconciler) settleStoppedRepositoryMonitorReview(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem) (bool, error) {
	var task corev1alpha1.Task
	key := types.NamespacedName{Namespace: monitor.Namespace, Name: item.LastReviewID}
	reader := uncachedReader(r.APIReader, r.Client)
	err := reader.Get(ctx, key, &task)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if err == nil && validateRepositoryMonitorReviewTaskItemBinding(&task, monitor, repositoryMonitorPullRequestKind, item.Number) == nil {
		if !task.Status.Phase.IsTerminal() {
			return false, nil
		}
		settled, err := r.cleanupRepositoryMonitorValidationWithReader(ctx, reader, monitor, &task, &store.ReviewRecord{})
		if err != nil || !settled {
			return false, err
		}
	}
	current, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, item.Kind, item.ItemKey)
	if err != nil || current == nil || current.SkipReason != repositoryMonitorIssueSkipStoppedByCommand ||
		current.LastReviewID != item.LastReviewID || current.LastVerdict != repositoryMonitorRunPhaseQueued {
		return false, err
	}
	current.LastVerdict = repositoryMonitorVerdictSkipped
	return true, r.Store.UpsertMonitorItem(ctx, current)
}

//nolint:gocyclo // Result validation, verdict downgrades, and durable review recording remain ordered.
func (r *RepositoryMonitorReconciler) ingestCompletedRepositoryMonitorReviewTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task) (bool, error) {
	recordID := repositoryMonitorReviewRecordID(task)
	if cancelled, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview); err != nil || cancelled {
		return false, err
	}
	if err := validateRepositoryMonitorReviewTaskItemBinding(task, monitor, repositoryMonitorPullRequestKind, item.Number); err != nil {
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonTaskMismatch, err.Error())
	}
	if repositoryMonitorReviewRetired(task.Annotations) {
		return false, nil
	}
	if record, err := r.Store.GetReviewRecord(ctx, monitor.Namespace, recordID); err == nil {
		settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
		if err != nil || !settled {
			return false, err
		}
		return r.applyRepositoryMonitorReviewRecord(ctx, monitor, item, record, task)
	} else if !errors.Is(err, store.ErrNotFound) {
		return false, err
	}

	switch task.Status.Phase {
	case corev1alpha1.TaskPhaseFailed:
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonTaskFailed, task.Status.Message)
	case corev1alpha1.TaskPhaseCancelled:
		if task.Status.Execution != nil && task.Status.Execution.Reason == acpPullRequestHeadChangedReason {
			return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictStale, repositoryMonitorReviewSkipReasonStaleHead, task.Status.Message)
		}
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonTaskCancelled, task.Status.Message)
	case corev1alpha1.TaskPhasePending, corev1alpha1.TaskPhaseRunning, corev1alpha1.TaskPhaseFinalizing,
		corev1alpha1.TaskPhaseSucceeded, corev1alpha1.TaskPhaseScheduled:
	}

	if task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonMissingResult, "review task completed without a stored result")
	}

	rawResult, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonMissingResult, "review task result was not found")
		}
		return false, fmt.Errorf("get repository monitor review task result %s/%s: %w", task.Namespace, task.Name, err)
	}

	review, err := parseRepositoryMonitorReviewResult(rawResult)
	if err != nil {
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonMalformed, err.Error())
	}
	if err := validateRepositoryMonitorReviewResult(review, item, task); err != nil {
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonMalformed, err.Error())
	}
	if currentHead := strings.TrimSpace(item.HeadSHA); currentHead != "" && currentHead != expectedRepositoryMonitorReviewHeadSHA(item, task) {
		summary := fmt.Sprintf("review result applies to stale head %s; current head is %s", expectedRepositoryMonitorReviewHeadSHA(item, task), currentHead)
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictStale, repositoryMonitorReviewSkipReasonStaleHead, summary)
	}
	validation, pending, err := r.repositoryMonitorReviewValidation(ctx, monitor, task)
	if err != nil {
		return false, err
	}
	if pending {
		return false, nil
	}

	plan, err := r.repositoryMonitorReviewPlanForTask(ctx, monitor, item, task)
	if err != nil {
		return false, err
	}
	if plan.Mode == repositoryMonitorReviewModeCarriedForward {
		return r.ingestCarriedRepositoryMonitorReview(ctx, monitor, item, task, plan, review, validation, recordID)
	}
	if repositoryMonitorReviewTaskCarriesForward(task) {
		return r.createRepositoryMonitorRejectedReviewRecord(ctx, monitor, item, task, recordID, repositoryMonitorReviewVerdictFailed, repositoryMonitorReviewSkipReasonCarrySourceMissing, "the review this head carried forward is no longer available")
	}
	repositoryMonitorValidateAlreadyRaisedFindings(review, repositoryMonitorReviewPromptExistingThreadURLs(task.Spec.Prompt))
	reviewedHead := strings.TrimSpace(review.HeadSHA)
	ledger := repositoryMonitorMergeFindingLedger(plan, review, reviewedHead, recordID, repositoryMonitorReviewChangedLines(plan, task.Spec.Prompt))
	findingsJSON, err := repositoryMonitorReviewFindingsJSON(ledger)
	if err != nil {
		return false, err
	}
	reviewerVerdict := strings.TrimSpace(review.Verdict)
	verdict := repositoryMonitorDerivedReviewVerdict(monitor.Spec, reviewerVerdict, ledger)
	if verdict == repositoryMonitorReviewVerdictNeedsHuman && repositoryMonitorUnsupportedReviewerEscalation(task.Spec.Prompt, review) {
		verdict = repositoryMonitorDerivedReviewVerdict(monitor.Spec, repositoryMonitorReviewVerdictPassed, ledger)
		if err := r.recordRepositoryMonitorReviewVerdictCoercion(ctx, monitor, item.Number, reviewedHead, recordID, verdict); err != nil {
			return false, err
		}
	}
	securityStatus := strings.TrimSpace(review.Security.Status)
	if repositoryMonitorLedgerSecuritySensitive(ledger) || repositoryMonitorLedgerSecuritySensitive(plan.Ledger) {
		securityStatus = repositoryMonitorReviewVerdictSecuritySensitive
	}
	summary := strings.TrimSpace(review.Summary)
	repairable := review.Repairable
	if verdict != reviewerVerdict {
		repairable = repairable || verdict == repositoryMonitorReviewVerdictNeedsChanges
		summary = strings.TrimSpace(repositoryMonitorDerivedVerdictNote(monitor.Spec, verdict) + " " + summary)
	}
	if verdict, repairable, summary, err = r.repositoryMonitorApplyValidationToVerdict(ctx, monitor, item.Number, task, reviewedHead, validation, ledger, verdict, repairable, summary); err != nil {
		return false, err
	}
	if gateReason := repositoryMonitorReviewVerdictGateReason(task.Spec.Prompt, verdict); gateReason != "" {
		verdict = repositoryMonitorReviewVerdictNeedsHuman
		summary = strings.TrimSpace("Verdict downgraded from passed to needs_human because " + gateReason + ". " + summary)
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, strings.TrimSpace(review.HeadSHA), "review_verdict_downgraded", fmt.Sprintf("Pull request #%d review verdict downgraded to needs_human: %s", item.Number, gateReason), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   gateReason,
		}); err != nil {
			return false, err
		}
	}
	var rounds repositoryMonitorReviewRounds
	if verdict == repositoryMonitorReviewVerdictPassed || (verdict == repositoryMonitorReviewVerdictNeedsChanges && monitor.Spec.Review.MaxRounds != nil) {
		if rounds, err = r.repositoryMonitorReviewRoundsFor(ctx, monitor, item.Number, reviewedHead); err != nil {
			return false, err
		}
	}
	if verdict == repositoryMonitorReviewVerdictNeedsChanges && repositoryMonitorMaxRoundsReached(monitor.Spec, rounds) {
		verdict = repositoryMonitorReviewVerdictNeedsHuman
		summary = strings.TrimSpace(repositoryMonitorMaxRoundsNote(monitor.Spec, rounds) + " " + summary)
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, reviewedHead, repositoryMonitorReviewEscalatedEvent, fmt.Sprintf("Pull request #%d review verdict raised to needs_human after %d reviewed heads without a passed review", item.Number, rounds.SincePass), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   repositoryMonitorReviewMaxRoundsReason,
		}); err != nil {
			return false, err
		}
	}
	record := &store.ReviewRecord{
		ID:                      recordID,
		MonitorNamespace:        monitor.Namespace,
		MonitorName:             monitor.Name,
		Kind:                    repositoryMonitorPullRequestKind,
		Number:                  item.Number,
		HeadSHA:                 strings.TrimSpace(review.HeadSHA),
		TaskName:                task.Name,
		TaskNamespace:           task.Namespace,
		Verdict:                 verdict,
		Confidence:              strings.TrimSpace(review.Confidence),
		Repairable:              repairable,
		SecurityStatus:          securityStatus,
		FindingsJSON:            findingsJSON,
		Summary:                 summary,
		SuggestedComment:        strings.TrimSpace(review.SuggestedComment),
		ValidationTask:          validation.TaskName,
		ValidationImage:         validation.Image,
		ValidationCommandDigest: validation.CommandDigest,
		ValidationStatus:        validation.Status,
		ValidationEvidence:      validation.Evidence,
	}
	if err := r.Store.CreateReviewRecord(ctx, record); err != nil {
		return false, err
	}
	recordRepositoryMonitorReviewMetrics(plan, ledger, record)
	r.recordRepositoryMonitorRoundsToPassBestEffort(ctx, monitor, item, record, rounds)
	settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
	if err != nil || !settled {
		return false, err
	}
	reason := ""
	if record.Verdict == repositoryMonitorVerdictSkipped {
		reason = repositoryMonitorVerdictSkipped
	}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, reason); err != nil {
		return false, err
	}
	if commandID := strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationCommandID]); commandID != "" {
		status := repositoryMonitorWorkActionStatusSucceeded
		if reason != "" || record.Verdict == repositoryMonitorReviewVerdictFailed {
			status = repositoryMonitorWorkActionStatusBlocked
		}
		if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, &store.CommandEvent{ID: commandID, Intent: repositoryMonitorCommandIntentReview}, repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "", "pr_review", status, record.Verdict, task.Name, reason); err != nil {
			return false, err
		}
	}
	if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "review_result_ingested", fmt.Sprintf("Pull request #%d review result ingested", item.Number), map[string]any{
		eventReviewIDField: record.ID,
		eventTaskNameField: task.Name,
		eventVerdictField:  record.Verdict,
		eventHeadSHAField:  record.HeadSHA,
		"confidence":       record.Confidence,
		"validationStatus": record.ValidationStatus,
	}); err != nil {
		return false, err
	}
	if err := r.publishRepositoryMonitorReview(ctx, monitor, item, task, record); err != nil {
		return false, err
	}
	r.markRepositoryMonitorFixedFindingThreadsBestEffort(ctx, monitor, item, record)
	return true, nil
}

func repositoryMonitorUnsupportedReviewerEscalation(prompt string, review *repositoryMonitorReviewResult) bool {
	if !strings.HasPrefix(prompt, repositoryMonitorReviewerConcernContract) {
		return false
	}
	if review == nil || strings.TrimSpace(review.Verdict) != repositoryMonitorReviewVerdictNeedsHuman || strings.TrimSpace(review.ReviewerConcern) != "" {
		return false
	}
	switch strings.TrimSpace(review.Security.Status) {
	case repositoryMonitorReviewVerdictNeedsHuman, repositoryMonitorReviewVerdictSecuritySensitive:
		return false
	default:
		return true
	}
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorReviewVerdictCoercion(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, headSHA, recordID, verdict string) error {
	event, err := store.NewRepositoryMonitorEvent(store.RepositoryMonitorEventInput{
		ID:               store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, number, headSHA, repositoryMonitorReviewVerdictCoercedEvent, recordID),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		ItemKind:         repositoryMonitorPullRequestKind,
		ItemNumber:       number,
		ItemSHA:          headSHA,
		EventType:        repositoryMonitorReviewVerdictCoercedEvent,
		Actor:            controllerNameValue,
		Summary:          "Normalized an unsupported reviewer escalation",
		Metadata: map[string]any{
			eventReviewIDField: recordID,
			eventReasonField:   "unsupported_reviewer_escalation",
			"previousVerdict":  repositoryMonitorReviewVerdictNeedsHuman,
			eventVerdictField:  verdict,
		},
	})
	if err != nil {
		return err
	}
	return store.RecordRepositoryMonitorEvent(ctx, r.Store, event)
}

func repositoryMonitorPreserveBlockingVerdict(spec corev1alpha1.RepositoryMonitorSpec, validation repositoryMonitorValidationResult, verdict string, ledger []repositoryMonitorReviewFinding) bool {
	return verdict == repositoryMonitorReviewVerdictNeedsChanges && validation.Required &&
		(validation.Status == repositoryMonitorValidationStatusEnvFailed || validation.Status == repositoryMonitorValidationStatusUnavailable) &&
		slices.ContainsFunc(ledger, func(finding repositoryMonitorReviewFinding) bool {
			return repositoryMonitorFindingBlocks(spec, finding)
		})
}

func repositoryMonitorBlockingValidationSummary(status, summary string) string {
	if status == repositoryMonitorValidationStatusEnvFailed {
		return strings.TrimSpace(repositoryMonitorValidationEnvFailedSummary + " " + summary)
	}
	return strings.TrimSpace("Required validation was unavailable on this head. " + summary)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorApplyValidationToVerdict(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, task *corev1alpha1.Task, headSHA string, validation repositoryMonitorValidationResult, ledger []repositoryMonitorReviewFinding, verdict string, repairable bool, summary string) (string, bool, string, error) {
	if repositoryMonitorPreserveBlockingVerdict(monitor.Spec, validation, verdict, ledger) {
		return verdict, repairable, repositoryMonitorBlockingValidationSummary(validation.Status, summary), nil
	}
	if validation.Required && validation.Status == repositoryMonitorValidationStatusEnvFailed &&
		(verdict == repositoryMonitorReviewVerdictPassed || verdict == repositoryMonitorReviewVerdictNeedsChanges) {
		previous := verdict
		verdict = repositoryMonitorReviewVerdictNeedsHuman
		repairable = false
		summary = strings.TrimSpace(fmt.Sprintf("Verdict downgraded from %s to %s. %s %s", previous, verdict, repositoryMonitorValidationEnvFailedSummary, summary))
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, number, headSHA, "review_verdict_downgraded", fmt.Sprintf("Pull request #%d review verdict downgraded to %s because the validation environment failed", number, verdict), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   "validation_" + validation.Status,
		}); err != nil {
			return "", false, "", err
		}
	}
	if verdict == repositoryMonitorReviewVerdictPassed && validation.Required && validation.Status != repositoryMonitorValidationStatusPassed {
		verdict = repositoryMonitorReviewVerdictNeedsHuman
		if validation.Status == repositoryMonitorValidationStatusFailed {
			verdict = repositoryMonitorReviewVerdictNeedsChanges
		}
		summary = strings.TrimSpace(fmt.Sprintf("Verdict downgraded from passed to %s because required validation was %s. %s", verdict, validation.Status, summary))
		if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, number, headSHA, "review_verdict_downgraded", fmt.Sprintf("Pull request #%d review verdict downgraded to %s because required validation was %s", number, verdict, validation.Status), map[string]any{
			eventTaskNameField: task.Name,
			eventReasonField:   "validation_" + validation.Status,
		}); err != nil {
			return "", false, "", err
		}
	}
	return verdict, repairable, summary, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewValidation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, reviewTask *corev1alpha1.Task) (repositoryMonitorValidationResult, bool, error) {
	configuredImage := ""
	if monitor != nil {
		configuredImage = strings.TrimSpace(monitor.Spec.Validation.Image)
	}
	result := repositoryMonitorValidationResult{
		Image:    strings.TrimSpace(reviewTask.Annotations[labels.AnnotationRepositoryValidationImage]),
		Status:   repositoryMonitorValidationStatusNotRun,
		Required: configuredImage != "",
	}
	if configuredImage != "" && result.Image == "" {
		result.Status = repositoryMonitorValidationStatusFailed
		result.Evidence = "The review task is missing the configured validation image binding."
		return result, false, nil
	}
	if result.Image == "" {
		result.Evidence = "No validation image was configured for this review."
		return result, false, nil
	}
	if result.Image != configuredImage {
		result.Status = repositoryMonitorValidationStatusFailed
		result.Evidence = "The review task validation image no longer matches the RepositoryMonitor."
		return result, false, nil
	}

	validationTask := &corev1alpha1.Task{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: reviewTask.Namespace,
		Name:      tools.RepositoryValidationTaskName(reviewTask),
	}, validationTask); apierrors.IsNotFound(err) {
		result.TaskName = tools.RepositoryValidationTaskName(reviewTask)
		binding, bindingErr := tools.FindRepositoryValidationCommandBinding(ctx, r.Store, reviewTask.Namespace, result.TaskName)
		if bindingErr != nil {
			if tools.IsRepositoryValidationCommandBindingInvalid(bindingErr) {
				result.Status = repositoryMonitorValidationStatusFailed
				result.Evidence = "The stored validation command binding is invalid."
				return result, false, nil
			}
			return result, false, fmt.Errorf("load repository validation command binding: %w", bindingErr)
		}
		var refusal *tools.RepositoryValidationRefusal
		if binding == nil {
			var refusalErr error
			refusal, refusalErr = tools.FindRepositoryValidationRefusal(ctx, r.Store, reviewTask.Namespace, result.TaskName, string(reviewTask.UID))
			if refusalErr != nil {
				return result, false, fmt.Errorf("load repository validation refusal: %w", refusalErr)
			}
			result.TaskName = ""
		}
		if err := tools.ValidateRepositoryValidationReviewBinding(ctx, r.Store, reviewTask, monitor); err != nil {
			if !tools.IsRepositoryValidationCommandBindingInvalid(err) {
				return result, false, fmt.Errorf("verify repository validation review binding: %w", err)
			}
			result.Status = repositoryMonitorValidationStatusFailed
			result.Evidence = "The review task no longer matches its stored binding."
			return result, false, nil
		}
		if binding != nil {
			if !binding.MatchesReview(reviewTask, monitor, result.Image, strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA])) {
				result.Status = repositoryMonitorValidationStatusFailed
				result.Evidence = "The stored validation command binding does not match this review."
				return result, false, nil
			}
			result.CommandDigest = binding.CommandDigest
			result.Status = repositoryMonitorValidationStatusUnavailable
			result.Evidence = "The validation task could not be created after its command was durably bound."
			return result, false, nil
		}
		if refusal == nil {
			result.Evidence = "The reviewer did not run required validation."
			return result, false, nil
		}
		result.Status = repositoryMonitorValidationStatusRefused
		result.Evidence = repositoryMonitorValidationRefusalEvidence(refusal)
		return result, false, nil
	} else if err != nil {
		return result, false, err
	}
	result.TaskName = validationTask.Name
	if err := tools.ValidateRepositoryValidationReviewBinding(ctx, r.Store, reviewTask, monitor); err != nil {
		if tools.IsRepositoryValidationCommandBindingInvalid(err) {
			result.Status = repositoryMonitorValidationStatusFailed
			result.Evidence = "The review task no longer matches its stored binding."
			return result, false, nil
		}
		return result, false, fmt.Errorf("verify repository validation review binding: %w", err)
	}
	if err := validateRepositoryMonitorValidationTask(monitor, reviewTask, validationTask, result.Image); err != nil {
		result.Status = repositoryMonitorValidationStatusFailed
		result.Evidence = boundRepositoryMonitorValidationEvidence(err.Error())
		return result, false, nil
	}
	headSHA := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA])
	binding, err := tools.FindRepositoryValidationCommandBinding(ctx, r.Store, reviewTask.Namespace, validationTask.Name)
	if err != nil {
		if tools.IsRepositoryValidationCommandBindingInvalid(err) {
			result.Status = repositoryMonitorValidationStatusFailed
			result.Evidence = "The validation task does not match its stored command binding."
			return result, false, nil
		}
		return result, false, fmt.Errorf("load repository validation command binding: %w", err)
	}
	if binding == nil || !binding.MatchesReview(reviewTask, monitor, result.Image, headSHA) {
		result.Status = repositoryMonitorValidationStatusFailed
		result.Evidence = "The validation task does not match its stored command binding."
		return result, false, nil
	}
	result.CommandDigest = binding.CommandDigest
	commandSecret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{
		Namespace: validationTask.Namespace,
		Name:      tools.RepositoryValidationCommandSecretName(validationTask.Name),
	}, commandSecret); err != nil {
		if apierrors.IsNotFound(err) {
			result.Status = repositoryMonitorValidationStatusFailed
			result.Evidence = "The immutable validation command Secret is missing."
			return result, false, nil
		}
		return result, false, err
	}
	if err := tools.ValidateRepositoryValidationCommandSecret(reviewTask, validationTask, commandSecret, binding); err != nil {
		result.Status = repositoryMonitorValidationStatusFailed
		result.Evidence = "The immutable validation command Secret does not match its stored binding."
		return result, false, nil
	}
	if !validationTask.Status.Phase.IsTerminal() {
		return result, true, nil
	}

	result.Evidence = r.repositoryMonitorValidationEvidence(ctx, validationTask, binding.OutputTailBytes)
	return repositoryMonitorCompletedValidationResult(monitor, validationTask, result), false, nil
}

func repositoryMonitorCompletedValidationResult(monitor *corev1alpha1.RepositoryMonitor, validationTask *corev1alpha1.Task, result repositoryMonitorValidationResult) repositoryMonitorValidationResult {
	if validationTask.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		result.Status = repositoryMonitorValidationStatusPassed
		return result
	}
	if validationTask.Status.Phase == corev1alpha1.TaskPhaseFailed &&
		validationTask.Status.ExecutionOutcome != nil &&
		validationTask.Status.ExecutionOutcome.Phase == corev1alpha1.TaskPhaseFailed {
		result.Status = repositoryMonitorValidationStatusFailed
		if cause := repositoryMonitorValidationEnvironmentFailure(monitor, validationTask.Status.ExecutionOutcome); cause != "" {
			result.Status = repositoryMonitorValidationStatusEnvFailed
			result.Evidence = boundRepositoryMonitorValidationEvidence(cause + "\n" + result.Evidence)
		} else {
			result.CommandFailed = true
		}
		return result
	}
	result.Status = repositoryMonitorValidationStatusUnavailable
	return result
}

func repositoryMonitorValidationEnvironmentFailure(monitor *corev1alpha1.RepositoryMonitor, outcome *corev1alpha1.TaskWorkloadExecutionOutcome) string {
	if monitor == nil || outcome == nil || outcome.Phase != corev1alpha1.TaskPhaseFailed {
		return ""
	}
	if outcome.TerminationReason == repositoryMonitorValidationOOMKilledReason {
		return "Validation environment failed: the validation container was OOMKilled."
	}
	if outcome.ExitCode != nil && slices.Contains(monitor.Spec.Validation.UnavailableExitCodes, *outcome.ExitCode) {
		return fmt.Sprintf("Validation environment failed: exit code %d is declared environmental by spec.validation.unavailableExitCodes.", *outcome.ExitCode)
	}
	return ""
}

func (r *RepositoryMonitorReconciler) cleanupRepositoryMonitorValidationTask(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, reviewTask *corev1alpha1.Task, record *store.ReviewRecord) (bool, error) {
	if r == nil || monitor == nil || reviewTask == nil || record == nil {
		return true, nil
	}
	return r.cleanupRepositoryMonitorValidationWithReader(ctx, uncachedReader(r.APIReader, r.Client), monitor, reviewTask, record)
}

func (r *RepositoryMonitorReconciler) cleanupRepositoryMonitorValidationWithReader(ctx context.Context, reader client.Reader, monitor *corev1alpha1.RepositoryMonitor, reviewTask *corev1alpha1.Task, record *store.ReviewRecord) (bool, error) {
	if !repositoryMonitorValidationCleanupRequired(reviewTask, record) {
		return true, nil
	}
	expectedName := tools.RepositoryValidationTaskName(reviewTask)
	validationTaskName := strings.TrimSpace(record.ValidationTask)
	if validationTaskName == "" {
		validationTaskName = expectedName
	}
	if validationTaskName != expectedName {
		return false, fmt.Errorf("refuse to clean up validation task with mismatched identity")
	}
	validationTask := &corev1alpha1.Task{}
	key := types.NamespacedName{Namespace: reviewTask.Namespace, Name: validationTaskName}
	if err := reader.Get(ctx, key, validationTask); err != nil {
		if apierrors.IsNotFound(err) {
			if err := r.cleanupOrphanedRepositoryMonitorValidationCommandSecret(ctx, reader, monitor, reviewTask, validationTaskName); err != nil {
				return false, err
			}
			return true, nil
		}
		return false, err
	}
	if err := validateRepositoryMonitorValidationCleanupIdentity(monitor, reviewTask, validationTask); err != nil {
		if cleanupErr := r.cleanupOrphanedRepositoryMonitorValidationCommandSecret(ctx, reader, monitor, reviewTask, validationTaskName); cleanupErr != nil {
			return false, cleanupErr
		}
		return true, nil
	}
	binding, err := r.repositoryMonitorValidationCleanupBinding(ctx, monitor, reviewTask, validationTask.Name)
	if err != nil {
		return false, err
	}
	if binding == nil {
		return true, nil
	}
	if !validationTask.DeletionTimestamp.IsZero() {
		if err := r.cleanupRepositoryMonitorValidationCommandSecret(ctx, reader, reviewTask, validationTask, binding); err != nil {
			return false, err
		}
		return true, nil
	}
	if !validationTask.Status.Phase.IsTerminal() {
		if repositoryMonitorReviewRetired(reviewTask.Annotations) {
			return false, nil
		}
		if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
			current := &corev1alpha1.Task{}
			if err := reader.Get(ctx, key, current); err != nil {
				if apierrors.IsNotFound(err) {
					return nil
				}
				return err
			}
			if !current.DeletionTimestamp.IsZero() || current.Status.Phase.IsTerminal() {
				return nil
			}
			if err := validateRepositoryMonitorValidationCleanupIdentity(monitor, reviewTask, current); err != nil {
				return err
			}
			return r.cancelRepositoryMonitorTask(ctx, current, "parent review ended before repository validation completed")
		}); err != nil {
			return false, err
		}
		return false, nil
	}
	if err := r.cleanupRepositoryMonitorValidationCommandSecret(ctx, reader, reviewTask, validationTask, binding); err != nil {
		return false, err
	}
	if err := r.Delete(ctx, validationTask); err != nil && !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("delete terminal validation task %s/%s: %w", validationTask.Namespace, validationTask.Name, err)
	}
	return true, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorValidationCleanupBinding(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, reviewTask *corev1alpha1.Task, validationTaskName string) (*tools.RepositoryValidationCommandBinding, error) {
	binding, err := tools.FindRepositoryValidationCommandBinding(ctx, r.Store, reviewTask.Namespace, validationTaskName)
	if err != nil {
		if tools.IsRepositoryValidationCommandBindingInvalid(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("load validation command binding for cleanup: %w", err)
	}
	if binding == nil || !binding.MatchesReview(
		reviewTask,
		monitor,
		reviewTask.Annotations[labels.AnnotationRepositoryValidationImage],
		reviewTask.Annotations[labels.AnnotationMonitorHeadSHA],
	) {
		return nil, nil
	}
	return binding, nil
}

func (r *RepositoryMonitorReconciler) cleanupRepositoryMonitorValidationCommandSecret(ctx context.Context, reader client.Reader, reviewTask, validationTask *corev1alpha1.Task, binding *tools.RepositoryValidationCommandBinding) error {
	commandSecret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Namespace: validationTask.Namespace,
		Name:      tools.RepositoryValidationCommandSecretName(validationTask.Name),
	}
	if err := reader.Get(ctx, secretKey, commandSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("load validation command Secret for cleanup: %w", err)
	}
	if tools.ValidateRepositoryValidationCommandSecret(reviewTask, validationTask, commandSecret, binding) != nil {
		return nil
	}
	if err := r.Delete(ctx, commandSecret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete validation command Secret %s/%s: %w", commandSecret.Namespace, commandSecret.Name, err)
	}
	return nil
}

func repositoryMonitorValidationCleanupRequired(reviewTask *corev1alpha1.Task, record *store.ReviewRecord) bool {
	return reviewTask != nil && record != nil &&
		(strings.TrimSpace(record.ValidationTask) != "" ||
			strings.TrimSpace(record.ValidationImage) != "" ||
			strings.TrimSpace(reviewTask.Annotations[labels.AnnotationRepositoryValidationImage]) != "")
}

func (r *RepositoryMonitorReconciler) cleanupOrphanedRepositoryMonitorValidationCommandSecret(ctx context.Context, reader client.Reader, monitor *corev1alpha1.RepositoryMonitor, reviewTask *corev1alpha1.Task, validationTaskName string) error {
	commandSecret := &corev1.Secret{}
	secretKey := types.NamespacedName{
		Namespace: reviewTask.Namespace,
		Name:      tools.RepositoryValidationCommandSecretName(validationTaskName),
	}
	if err := reader.Get(ctx, secretKey, commandSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return fmt.Errorf("load orphaned validation command Secret: %w", err)
	}
	binding, err := tools.FindRepositoryValidationCommandBinding(ctx, r.Store, reviewTask.Namespace, validationTaskName)
	if err != nil {
		return fmt.Errorf("load orphaned validation command binding: %w", err)
	}
	if binding == nil || !binding.MatchesReview(
		reviewTask,
		monitor,
		reviewTask.Annotations[labels.AnnotationRepositoryValidationImage],
		reviewTask.Annotations[labels.AnnotationMonitorHeadSHA],
	) {
		return nil
	}
	if err := tools.ValidateRepositoryValidationOrphanCommandSecret(reviewTask, commandSecret, binding); err != nil {
		return nil
	}
	if err := r.Delete(ctx, commandSecret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete orphaned validation command Secret %s/%s: %w", commandSecret.Namespace, commandSecret.Name, err)
	}
	return nil
}

func validateRepositoryMonitorValidationCleanupIdentity(monitor *corev1alpha1.RepositoryMonitor, reviewTask, validationTask *corev1alpha1.Task) error {
	if validationTask.Namespace != reviewTask.Namespace ||
		validationTask.Name != tools.RepositoryValidationTaskName(reviewTask) ||
		!metav1.IsControlledBy(reviewTask, monitor) ||
		!metav1.IsControlledBy(validationTask, reviewTask) ||
		labels.ParentTaskName(validationTask.Labels, validationTask.Annotations) != reviewTask.Name ||
		validationTask.Annotations[labels.AnnotationParentTaskUID] != string(reviewTask.UID) {
		return fmt.Errorf("refuse to clean up validation task with mismatched identity, owner, or parent")
	}
	return nil
}

func validateRepositoryMonitorValidationTask(monitor *corev1alpha1.RepositoryMonitor, reviewTask, validationTask *corev1alpha1.Task, image string) error {
	if monitor == nil || reviewTask == nil || validationTask == nil {
		return fmt.Errorf("repository monitor, review task, and validation task are required")
	}
	if err := validateRepositoryMonitorValidationTaskProvenance(monitor, reviewTask, validationTask); err != nil {
		return err
	}
	if err := validateRepositoryMonitorValidationTaskSpec(validationTask, image); err != nil {
		return err
	}
	if err := validateRepositoryMonitorValidationWorkspace(reviewTask, validationTask); err != nil {
		return err
	}
	headSHA := strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA])
	if !tools.RepositoryValidationTaskSpecMatches(reviewTask, monitor, validationTask, image, headSHA) {
		return fmt.Errorf("validation task spec does not match the canonical repository validation task")
	}
	return nil
}

func validateRepositoryMonitorValidationTaskProvenance(monitor *corev1alpha1.RepositoryMonitor, reviewTask, validationTask *corev1alpha1.Task) error {
	if !metav1.IsControlledBy(reviewTask, monitor) {
		return fmt.Errorf("review task %s/%s is not controlled by repository monitor %s/%s", reviewTask.Namespace, reviewTask.Name, monitor.Namespace, monitor.Name)
	}
	if !metav1.IsControlledBy(validationTask, reviewTask) {
		return fmt.Errorf("validation task %s/%s is not controlled by review task %s/%s", validationTask.Namespace, validationTask.Name, reviewTask.Namespace, reviewTask.Name)
	}
	if strings.TrimSpace(validationTask.Annotations[labels.AnnotationTransactionTokenSecret]) != "" {
		return fmt.Errorf("validation task must not reference a transaction-token Secret")
	}
	if validationTask.Namespace != reviewTask.Namespace ||
		labels.ParentTaskName(validationTask.Labels, validationTask.Annotations) != reviewTask.Name ||
		validationTask.Annotations[labels.AnnotationParentTaskUID] != string(reviewTask.UID) {
		return fmt.Errorf("validation task is not bound to review task %s/%s", reviewTask.Namespace, reviewTask.Name)
	}
	for _, annotation := range []string{
		labels.AnnotationRepositoryMonitorName,
		labels.AnnotationMonitorRunID,
		labels.AnnotationMonitorItemKind,
		labels.AnnotationMonitorItemNumber,
		labels.AnnotationMonitorHeadSHA,
		labels.AnnotationGitHubRepository,
		labels.AnnotationRepositoryValidationImage,
	} {
		if validationTask.Annotations[annotation] != reviewTask.Annotations[annotation] {
			return fmt.Errorf("validation task annotation %s does not match the review task", annotation)
		}
	}
	if validationTask.Labels[labels.LabelCreatedBy] != repositoryMonitorTaskCreatedBy || validationTask.Labels[labels.LabelPurpose] != repositoryMonitorValidationPurpose {
		return fmt.Errorf("validation task provenance labels are invalid")
	}
	return nil
}

func validateRepositoryMonitorValidationTaskSpec(validationTask *corev1alpha1.Task, image string) error {
	if validationTask.Spec.Type != corev1alpha1.TaskTypeContainer || strings.TrimSpace(validationTask.Spec.Image) != image {
		return fmt.Errorf("validation task image or type does not match the review policy")
	}
	if !slices.Equal(validationTask.Spec.Command, []string{"/bin/sh", "-c"}) || len(validationTask.Spec.Args) != 1 {
		return fmt.Errorf("validation task command placeholder is invalid")
	}
	if len(validationTask.Spec.Env) != 0 || validationTask.Spec.SecretRef != nil || validationTask.Spec.AgentRef != nil || validationTask.Spec.AI != nil || strings.TrimSpace(validationTask.Spec.Schedule) != "" {
		return fmt.Errorf("validation task contains capabilities outside repository validation")
	}
	return nil
}

func validateRepositoryMonitorValidationWorkspace(reviewTask, validationTask *corev1alpha1.Task) error {
	workspace := validationTask.Spec.Workspace
	reviewWorkspace := reviewTask.Spec.Workspace
	if workspace == nil || reviewWorkspace == nil || workspace.Intent != corev1alpha1.WorkspaceIntentRead ||
		strings.TrimSpace(workspace.GitRepo) != strings.TrimSpace(reviewWorkspace.GitRepo) ||
		strings.TrimSpace(workspace.Ref) != strings.TrimSpace(reviewTask.Annotations[labels.AnnotationMonitorHeadSHA]) ||
		strings.TrimSpace(workspace.SubPath) != strings.TrimSpace(reviewWorkspace.SubPath) ||
		!reflect.DeepEqual(workspace.ReadCredentialRef, reviewWorkspace.ReadCredentialRef) {
		return fmt.Errorf("validation task workspace does not match the exact reviewed head")
	}
	if strings.TrimSpace(workspace.Branch) != "" || strings.TrimSpace(workspace.PublicationGitRepo) != "" || workspace.PublicationReadCredentialRef != nil || workspace.PublicationCredentialRef != nil || workspace.ForgeCredentialRef != nil || workspace.CommitSigningCredentialRef != nil || strings.TrimSpace(workspace.PushBranch) != "" || workspace.CreatePR {
		return fmt.Errorf("validation task workspace contains publication capabilities")
	}
	return nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorValidationEvidence(ctx context.Context, task *corev1alpha1.Task, outputTailBytes int32) string {
	parts := make([]string, 0, 2)
	if message := strings.TrimSpace(task.Status.Message); message != "" {
		parts = append(parts, message)
	}
	if outputTailBytes > 0 && r.ResultStore != nil && task.Status.ResultRef != nil && task.Status.ResultRef.Available {
		if raw, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name); err == nil {
			if output := repositoryMonitorValidationOutputTailFromResult(raw, outputTailBytes); output != "" {
				parts = append(parts, output)
			}
		}
	}
	if len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("Validation task ended in phase %s.", task.Status.Phase))
	}
	return boundRepositoryMonitorValidationEvidence(strings.Join(parts, "\n"))
}

func repositoryMonitorValidationRefusalEvidence(refusal *tools.RepositoryValidationRefusal) string {
	evidence := fmt.Sprintf("run_validation was refused before a validation task was created (%s).", refusal.Code)
	if refusal.Reason != "" {
		evidence += " " + refusal.Reason
	}
	return boundRepositoryMonitorValidationEvidence(evidence)
}

func boundRepositoryMonitorValidationEvidence(value string) string {
	value = strings.TrimSpace(redact.SensitiveText(strings.ToValidUTF8(value, "�")))
	if len([]rune(value)) <= repositoryMonitorValidationEvidenceLimit {
		return value
	}
	return boundedString(value, repositoryMonitorValidationEvidenceLimit) + fmt.Sprintf("\n[validation evidence truncated; original size: %d bytes]", len(value))
}

func repositoryMonitorReviewRecordMatchesValidationPolicy(monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) bool {
	if monitor == nil {
		return false
	}
	image := strings.TrimSpace(monitor.Spec.Validation.Image)
	return record != nil && strings.TrimSpace(record.ValidationImage) == image
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRecordMatchesFreshnessPolicy(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (bool, error) {
	if !repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, record) {
		return false, nil
	}
	if record.ValidationStatus == repositoryMonitorValidationStatusEnvFailed ||
		(record.ValidationStatus == repositoryMonitorValidationStatusPassed && strings.TrimSpace(monitor.Spec.Validation.Image) != "") {
		return tools.RepositoryValidationReviewSettingsMatch(ctx, r.Store, monitor, record)
	}
	return true, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorReviewRecordAllowsAutomerge(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, record *store.ReviewRecord) (bool, error) {
	if !repositoryMonitorReviewRecordMatchesValidationPolicy(monitor, record) {
		return false, nil
	}
	if strings.TrimSpace(monitor.Spec.Validation.Image) == "" {
		return true, nil
	}
	if record.ValidationStatus != repositoryMonitorValidationStatusPassed {
		return false, nil
	}
	return tools.RepositoryValidationReviewSettingsMatch(ctx, r.Store, monitor, record)
}

func parseRepositoryMonitorReviewResult(raw []byte) (*repositoryMonitorReviewResult, error) {
	summary := strings.TrimSpace(common.ParseStructuredResult(string(raw)).Summary)
	if summary == "" {
		summary = strings.TrimSpace(string(raw))
	}
	payload, err := repositoryMonitorReviewJSONPayload(summary)
	if err != nil {
		return nil, err
	}
	var result repositoryMonitorReviewResult
	if err := json.Unmarshal([]byte(payload), &result); err != nil {
		return nil, fmt.Errorf("review result is not valid JSON: %w", err)
	}
	return &result, nil
}

func repositoryMonitorReviewJSONPayload(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("review result is empty")
	}
	if json.Valid([]byte(raw)) {
		return raw, nil
	}
	var reviewPayload string
	unclosedBraces := 0
	for {
		start := strings.IndexByte(raw, '{')
		if start < 0 {
			break
		}
		payload, ok := firstJSONObject(raw)
		if !ok {
			unclosedBraces++
			if unclosedBraces > repositoryMonitorIssueJSONDecodeAttempts {
				break
			}
			raw = raw[start+jsonPrefixLength(raw[start:]):]
			continue
		}
		raw = raw[start+len(payload):]
		var header struct {
			SchemaVersion string `json:"schemaVersion"`
		}
		if err := json.Unmarshal([]byte(payload), &header); err != nil || header.SchemaVersion != repositoryMonitorReviewSchemaVersion {
			continue
		}
		if reviewPayload != "" {
			return "", fmt.Errorf("review result contains multiple JSON review objects")
		}
		reviewPayload = payload
	}
	if reviewPayload == "" {
		return "", fmt.Errorf("review result does not contain a JSON review object")
	}
	return reviewPayload, nil
}

func jsonPrefixLength(raw string) int {
	var value json.RawMessage
	var syntaxErr *json.SyntaxError
	if err := json.Unmarshal([]byte(raw), &value); errors.As(err, &syntaxErr) {
		return max(int(syntaxErr.Offset)-1, 1)
	}
	return len(raw)
}

func firstJSONObject(raw string) (string, bool) {
	start := strings.IndexByte(raw, '{')
	if start < 0 {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(raw); i++ {
		ch := raw[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return raw[start : i+1], true
			}
		}
	}
	return "", false
}

func validateRepositoryMonitorReviewResult(result *repositoryMonitorReviewResult, item *store.MonitorItem, task *corev1alpha1.Task) error {
	if strings.TrimSpace(result.SchemaVersion) != repositoryMonitorReviewSchemaVersion {
		return fmt.Errorf("schemaVersion must be %q", repositoryMonitorReviewSchemaVersion)
	}
	if expectedRepo := strings.TrimSpace(task.Annotations[labels.AnnotationGitHubRepository]); expectedRepo != "" && !strings.EqualFold(strings.TrimSpace(result.Repo), expectedRepo) {
		return fmt.Errorf("repo %q does not match expected repository %q", result.Repo, expectedRepo)
	}
	if result.PRNumber != item.Number {
		return fmt.Errorf("prNumber %d does not match expected PR number %d", result.PRNumber, item.Number)
	}
	if expectedHead := expectedRepositoryMonitorReviewHeadSHA(item, task); strings.TrimSpace(result.HeadSHA) != expectedHead {
		return fmt.Errorf("headSHA %q does not match expected head %q", result.HeadSHA, expectedHead)
	}
	if !repositoryMonitorReviewVerdictAllowed(result.Verdict) {
		return fmt.Errorf("verdict %q is not allowed", result.Verdict)
	}
	if !repositoryMonitorReviewConfidenceAllowed(result.Confidence) {
		return fmt.Errorf("confidence %q is not allowed", result.Confidence)
	}
	if !repositoryMonitorReviewSecurityStatusAllowed(result.Security.Status) {
		return fmt.Errorf("security.status %q is not allowed", result.Security.Status)
	}
	return nil
}

func expectedRepositoryMonitorReviewHeadSHA(item *store.MonitorItem, task *corev1alpha1.Task) string {
	if task != nil {
		if headSHA := strings.TrimSpace(task.Annotations[labels.AnnotationMonitorHeadSHA]); headSHA != "" {
			return headSHA
		}
	}
	return strings.TrimSpace(item.HeadSHA)
}

func repositoryMonitorReviewVerdictAllowed(verdict string) bool {
	switch strings.TrimSpace(verdict) {
	case repositoryMonitorReviewVerdictPassed,
		repositoryMonitorReviewVerdictNeedsChanges,
		repositoryMonitorReviewVerdictNeedsHuman,
		repositoryMonitorReviewVerdictSecuritySensitive,
		repositoryMonitorVerdictSkipped:
		return true
	default:
		return false
	}
}

func repositoryMonitorReviewConfidenceAllowed(confidence string) bool {
	switch strings.TrimSpace(confidence) {
	case repositoryMonitorReviewConfidenceLow, repositoryMonitorReviewConfidenceMedium, repositoryMonitorReviewConfidenceHigh:
		return true
	default:
		return false
	}
}

func repositoryMonitorReviewSecurityStatusAllowed(status string) bool {
	switch strings.TrimSpace(status) {
	case "clear", "needs_human", "security_sensitive":
		return true
	default:
		return false
	}
}

func repositoryMonitorReviewFindingsJSON(findings []repositoryMonitorReviewFinding) (string, error) {
	if findings == nil {
		findings = []repositoryMonitorReviewFinding{}
	}
	data, err := json.Marshal(findings)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (r *RepositoryMonitorReconciler) createRepositoryMonitorRejectedReviewRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, task *corev1alpha1.Task, recordID, verdict, reason, summary string) (bool, error) {
	if cancelled, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview); err != nil || cancelled {
		return false, err
	}
	summary = strings.TrimSpace(summary)
	if summary == "" {
		summary = reason
	}
	record := &store.ReviewRecord{
		ID:               recordID,
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Kind:             repositoryMonitorPullRequestKind,
		Number:           item.Number,
		HeadSHA:          expectedRepositoryMonitorReviewHeadSHA(item, task),
		TaskName:         task.Name,
		TaskNamespace:    task.Namespace,
		Verdict:          verdict,
		Confidence:       repositoryMonitorReviewConfidenceLow,
		SecurityStatus:   repositoryMonitorIssueUnknownValue,
		FindingsJSON:     "[]",
		Summary:          summary,
	}
	if err := r.Store.CreateReviewRecord(ctx, record); err != nil {
		return false, err
	}
	metrics.RecordRepositoryMonitorReview(repositoryMonitorReviewMetricMode(task.Annotations[repositoryMonitorAnnotationReviewMode]), record.Verdict)
	settled, err := r.cleanupRepositoryMonitorValidationTask(ctx, monitor, task, record)
	if err != nil || !settled {
		return false, err
	}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, reason); err != nil {
		return false, err
	}
	if commandID := strings.TrimSpace(task.Annotations[repositoryMonitorIssueAnnotationCommandID]); commandID != "" {
		if err := r.recordRepositoryMonitorWorkActionState(ctx, monitor, nil, &store.CommandEvent{ID: commandID, Intent: repositoryMonitorCommandIntentReview}, repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "", "pr_review", repositoryMonitorWorkActionStatusBlocked, record.Verdict, task.Name, reason); err != nil {
			return false, err
		}
	}
	if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "review_result_rejected", fmt.Sprintf("Pull request #%d review result rejected: %s", item.Number, reason), map[string]any{
		eventReviewIDField: record.ID,
		eventTaskNameField: task.Name,
		eventVerdictField:  record.Verdict,
		eventReasonField:   reason,
	}); err != nil {
		return false, err
	}
	if err := r.publishRepositoryMonitorReview(ctx, monitor, item, task, record); err != nil {
		return false, err
	}
	r.markRepositoryMonitorFixedFindingThreadsBestEffort(ctx, monitor, item, record)
	return true, nil
}

func (r *RepositoryMonitorReconciler) applyRepositoryMonitorReviewRecord(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord, task *corev1alpha1.Task) (bool, error) {
	if cancelled, err := r.repositoryMonitorWorkActionHalted(ctx, monitor, task.Annotations[repositoryMonitorIssueAnnotationCommandID], repositoryMonitorCommandIntentReview); err != nil || cancelled {
		return false, err
	}
	if item.LastReviewID != task.Name || item.LastVerdict != repositoryMonitorRunPhaseQueued {
		return false, nil
	}
	reason := ""
	switch record.Verdict {
	case repositoryMonitorReviewVerdictFailed:
		reason = repositoryMonitorReviewSkipReasonFailed
	case repositoryMonitorReviewVerdictStale:
		reason = repositoryMonitorReviewSkipReasonStaleHead
	case repositoryMonitorVerdictSkipped:
		reason = repositoryMonitorVerdictSkipped
	}
	if err := r.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, reason); err != nil {
		return false, err
	}
	if err := r.createMonitorEvent(ctx, monitor, "", repositoryMonitorPullRequestKind, item.Number, record.HeadSHA, "review_result_ingested", fmt.Sprintf("Pull request #%d review result ingested", item.Number), map[string]any{
		eventReviewIDField:            record.ID,
		eventTaskNameField:            task.Name,
		eventVerdictField:             record.Verdict,
		repositoryMonitorFieldHeadSHA: record.HeadSHA,
	}); err != nil {
		return false, err
	}
	if err := r.publishRepositoryMonitorReview(ctx, monitor, item, task, record); err != nil {
		return false, err
	}
	r.markRepositoryMonitorFixedFindingThreadsBestEffort(ctx, monitor, item, record)
	return true, nil
}

func (r *RepositoryMonitorReconciler) applyRepositoryMonitorReviewRecordToItem(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord, reason string) error {
	validationRetry, err := r.syncRepositoryMonitorRepairValidationAttempts(ctx, monitor, record)
	if err != nil {
		return err
	}
	item.LastReviewID = record.ID
	item.LastVerdict = record.Verdict
	item.SkipReason = reason
	if record.HeadSHA == item.HeadSHA {
		marksFresh := repositoryMonitorReviewRecordMarksHeadFresh(record)
		if validationRetry.associated && repositoryMonitorValidationRetryableAfterRepair(record.ValidationStatus) {
			marksFresh = validationRetry.exhausted
		}
		if marksFresh {
			pending, err := r.repositoryMonitorExhaustivePassPending(ctx, monitor, record)
			if err != nil {
				return err
			}
			if pending {
				if err := r.queueRepositoryMonitorExhaustivePass(ctx, monitor, record); err != nil {
					return err
				}
			}
			marksFresh = !pending
		}
		if reason == "" && marksFresh {
			marksFresh, err = r.repositoryMonitorReviewRecordMatchesFreshnessPolicy(ctx, monitor, record)
			if err != nil {
				return err
			}
		}
		if reason == "" && marksFresh {
			item.LastReviewedHeadSHA = record.HeadSHA
		} else {
			item.LastReviewedHeadSHA = ""
		}
	}
	allowsAutomerge := false
	if reason == "" && record.Verdict == repositoryMonitorReviewVerdictPassed && record.HeadSHA == item.HeadSHA && item.LastReviewedHeadSHA == record.HeadSHA &&
		!repositoryMonitorAutomergeRepairStateBlocks(item.RepairState) {
		allowsAutomerge, err = r.repositoryMonitorReviewRecordAllowsAutomerge(ctx, monitor, record)
		if err != nil {
			return err
		}
	}
	if allowsAutomerge {
		item.AutomergeState = repositoryMonitorAutomergeStateMergeReady
		if repositoryMonitorManagedWorkflow(monitor) && monitor.Spec.Review.Publish.Enabled {
			item.AutomergeState = repositoryMonitorAutomergeStatePending
		}
	} else {
		item.AutomergeState = ""
	}
	return r.Store.UpsertMonitorItem(ctx, item)
}

func repositoryMonitorReviewVerdictMarksHeadFresh(verdict string) bool {
	switch strings.TrimSpace(verdict) {
	case repositoryMonitorReviewVerdictPassed,
		repositoryMonitorReviewVerdictNeedsChanges,
		repositoryMonitorReviewVerdictNeedsHuman,
		repositoryMonitorReviewVerdictSecuritySensitive:
		return true
	default:
		return false
	}
}

func repositoryMonitorReviewRecordMarksHeadFresh(record *store.ReviewRecord) bool {
	return record != nil &&
		record.ValidationStatus != repositoryMonitorValidationStatusUnavailable &&
		repositoryMonitorReviewVerdictMarksHeadFresh(record.Verdict)
}

func repositoryMonitorReviewRecordID(task *corev1alpha1.Task) string {
	return repositoryMonitorReviewRecordIDForTask(task.Namespace, task.Name)
}

func repositoryMonitorReviewRecordIDForTask(namespace, name string) string {
	return repositoryMonitorBoundedDNSName("monreview-"+namespace+"-"+name, 120)
}
