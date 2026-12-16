/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	cron "github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentruntimepolicy"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositorySecurityTaskCreator = "repository-security"
)

const (
	repositoryScanPhasePending   = "Pending"
	repositoryScanPhaseScanning  = "Scanning"
	repositoryScanPhaseReady     = "Ready"
	repositoryScanPhaseError     = "Error"
	repositoryScanPhaseSuspended = "Suspended"

	repositoryScanReasonInvalidRepository = "InvalidRepository"
	repositoryScanReasonAgentNotFound     = "AgentNotFound"
	repositoryScanReasonAgentFound        = "AgentFound"
	repositoryScanAgentRecheckInterval    = 30 * time.Second

	scanRunPhasePending   = "pending"
	scanRunPhaseRunning   = "running"
	scanRunPhaseSucceeded = "succeeded"
	scanRunPhaseFailed    = "failed"
	scanRunAdmissionGrace = time.Minute

	scanModeIncremental = "incremental"
	scanModeManual      = "manual"
	confidenceHigh      = "high"

	reviewSliceStatusPending   = "pending"
	reviewSliceStatusReviewed  = "reviewed"
	reviewSliceStatusFailed    = "failed"
	reviewSliceStatusSkipped   = "skipped"
	reviewSliceStatusCompleted = "completed"

	findingStateOpen                 = "open"
	findingStatePatchPending         = "patch_pending"
	findingStatePatchReady           = "patch_ready"
	findingStatePROpen               = "pr_open"
	findingStateFixed                = "fixed"
	findingStateResolved             = "resolved"
	patchProposalStatusPROpened      = "pr_opened"
	findingValidationStatusPending   = "pending"
	findingValidationStatusValidated = "validated"
	findingValidationStatusFailed    = "failed"
	findingValidationStatusSkipped   = "skipped"
	findingValidationStatusError     = "error"
	validationModeOff                = "off"
	validationModeFull               = "full"
	validationThresholdLow           = "low"
	findingCategoryCWEPrefix         = "cwe"
	findingCategoryFromTerm          = "from"

	scanSummaryRunning            = "scan is running"
	scanSummaryThreatModelPending = "Threat model generated; deterministic mapper pending"

	repositoryScanConditionMessageLimit  = 32 * 1024
	repositoryScanConditionMessageSuffix = "\n...[truncated]"

	securityReviewInitialAttempt = 0
	securityReviewRetryAttempt   = 1
	securityReviewRetryPrompt    = "\n\nThis is the only automatic result retry. " +
		"The prior review task failed or returned an invalid terminal result. " +
		"Re-run the review from the trusted context above and return exactly one JSON object matching the required envelope. " +
		"Do not include prose, Markdown fences, or tool transcripts."

	securityValidationInitialAttempt = 0
	securityValidationRetryAttempt   = 1
	securityValidationRetryPrompt    = "\n\nThis is the only automatic validation retry. " +
		"The prior validation task failed or returned an invalid terminal result. " +
		"Re-run the validation against the pinned commit and return exactly one JSON object matching the required envelope. " +
		"Do not include prose, Markdown fences, or tool transcripts."
)

var errScannerPolicyDigestChanged = errors.New("scanner policy digest changed during scan run")

// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get

type RepositoryScanReconciler struct {
	client.Client
	Scheme                        *runtime.Scheme
	SecurityStore                 store.SecurityStore
	VerificationProfileCatalog    *security.VerificationProfileCatalog
	ArtifactStore                 store.ArtifactStore
	ResultStore                   store.ResultStore
	PublicationStore              store.PublicationStore
	ACPDispatchMaxConcurrentTasks int
	createdReviewTasks            *createdTasks
	reportedValidationRejections  *reportedValidationRejectionLog
	APIReader                     client.Reader
	HTTPClient                    *http.Client
	GitHubAPIBaseURL              string
}

type reportedValidationRejectionLog struct {
	mu     sync.Mutex
	byScan map[types.NamespacedName]map[types.UID]struct{}
}

func (l *reportedValidationRejectionLog) markReported(scanKey types.NamespacedName, uid types.UID) bool {
	if uid == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.byScan == nil {
		l.byScan = make(map[types.NamespacedName]map[types.UID]struct{})
	}
	seen := l.byScan[scanKey]
	if seen == nil {
		seen = make(map[types.UID]struct{})
		l.byScan[scanKey] = seen
	}
	if _, exists := seen[uid]; exists {
		return false
	}
	seen[uid] = struct{}{}
	return true
}

func (l *reportedValidationRejectionLog) retainScanTasks(scanKey types.NamespacedName, live map[types.UID]struct{}) {
	l.mu.Lock()
	defer l.mu.Unlock()
	seen := l.byScan[scanKey]
	if len(seen) == 0 {
		return
	}
	for uid := range seen {
		if _, ok := live[uid]; !ok {
			delete(seen, uid)
		}
	}
	if len(seen) == 0 {
		delete(l.byScan, scanKey)
	}
}

func (r *RepositoryScanReconciler) validationRejectionLog() *reportedValidationRejectionLog {
	if r.reportedValidationRejections == nil {
		r.reportedValidationRejections = &reportedValidationRejectionLog{}
	}
	return r.reportedValidationRejections
}

func (r *RepositoryScanReconciler) shouldLogRejectedValidation(scan *corev1alpha1.RepositoryScan, uid types.UID) bool {
	return r.validationRejectionLog().markReported(client.ObjectKeyFromObject(scan), uid)
}

func validationStatusChanged(previousStatus, previousJSON string, finding *store.Finding) bool {
	if finding == nil {
		return false
	}
	return strings.TrimSpace(previousStatus) != strings.TrimSpace(finding.ValidationStatus) ||
		strings.TrimSpace(previousJSON) != strings.TrimSpace(finding.ValidationJSON)
}

func (r *RepositoryScanReconciler) agentRuntimePolicyReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func repositoryScanConditionMessage(message, fallback string) string {
	message = strings.TrimSpace(message)
	if message == "" {
		return fallback
	}
	if len(message) <= repositoryScanConditionMessageLimit {
		return message
	}

	maxPrefixBytes := repositoryScanConditionMessageLimit - len(repositoryScanConditionMessageSuffix)
	if maxPrefixBytes <= 0 {
		return repositoryScanConditionMessageSuffix
	}

	message = message[:maxPrefixBytes]
	for len(message) > 0 && !utf8.ValidString(message) {
		message = message[:len(message)-1]
	}
	message = strings.TrimRight(message, " \t\r\n")
	return message + repositoryScanConditionMessageSuffix
}

func titleCaseMode(mode string) string {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "Scan"
	}
	return strings.ToUpper(mode[:1]) + mode[1:]
}

// +kubebuilder:rbac:groups=core.orka.ai,resources=repositoryscans,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.orka.ai,resources=repositoryscans/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.orka.ai,resources=repositoryscans/finalizers,verbs=update
// +kubebuilder:rbac:groups=core.orka.ai,resources=tasks,verbs=get;list;watch;create;update;patch;delete

//nolint:gocyclo // Scan reconciliation walks each phase transition in order.
func (r *RepositoryScanReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("repositoryscan")

	scan := &corev1alpha1.RepositoryScan{}
	if err := r.Get(ctx, req.NamespacedName, scan); err != nil {
		if apierrors.IsNotFound(err) {
			r.validationRejectionLog().retainScanTasks(req.NamespacedName, nil)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if done, err := r.reconcileScanRunIdentity(ctx, scan); err != nil || done {
		if err == nil && scan.DeletionTimestamp.IsZero() {
			if ingestErr := r.ingestFindingActionTasks(ctx, scan); ingestErr != nil {
				logger.Error(ingestErr, "failed to ingest finding action tasks while retiring scan run")
				return ctrl.Result{}, ingestErr
			}
		}
		return ctrl.Result{RequeueAfter: time.Second}, err
	}

	if scan.Status.Phase == "" {
		if err := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
			s.Status.Phase = repositoryScanPhasePending
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "Pending", "Waiting for the first scan run"))
		}); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}

	if err := r.ingestOwnedTasks(ctx, scan); err != nil {
		logger.Error(err, "failed to ingest security tasks")
		return ctrl.Result{}, err
	}
	reader := uncachedReader(r.APIReader, r.Client)
	current := &corev1alpha1.RepositoryScan{}
	if err := reader.Get(ctx, req.NamespacedName, current); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if current.UID != scan.UID || current.Generation != scan.Generation || !current.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	scan = current

	if security.IsSuspended(scan) {
		if err := r.topUpReviewTasks(ctx, scan); err != nil {
			return ctrl.Result{}, err
		}
		progressed, err := r.progressLatestScanRun(ctx, scan)
		if err != nil {
			return ctrl.Result{}, err
		}
		if scan.Status.Phase != repositoryScanPhaseSuspended {
			if err := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
				s.Status.Phase = repositoryScanPhaseSuspended
				meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "Suspended", "Scheduled scans are suspended"))
			}); err != nil {
				return ctrl.Result{}, err
			}
		}
		if progressed {
			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}
		return ctrl.Result{}, nil
	}

	if err := security.ValidateRepositoryScanSource(scan.Spec); err != nil {
		ready := meta.FindStatusCondition(scan.Status.Conditions, readyConditionType)
		if scan.Status.Phase != repositoryScanPhaseError || ready == nil || ready.Reason != repositoryScanReasonInvalidRepository ||
			ready.ObservedGeneration != scan.Generation {
			if updateErr := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
				s.Status.Phase = repositoryScanPhaseError
				meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, repositoryScanReasonInvalidRepository, repositoryScanConditionMessage(err.Error(), "invalid repository")))
			}); updateErr != nil {
				return ctrl.Result{}, updateErr
			}
		}
		return ctrl.Result{}, nil
	}

	var sched cron.Schedule
	var scheduleErr error
	if scan.Spec.Schedule != "" {
		sched, scheduleErr = ParseRepositoryScanSchedule(scan.Spec.Schedule)
	}

	active, err := r.hasActiveScanPipelineTask(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}
	if active {
		if err := r.topUpReviewTasks(ctx, scan); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	missingAgent, err := r.reconcileAnalysisAgentPresence(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}

	if scan.Status.LastScanID == "" && scheduleErr == nil {
		if missingAgent != "" {
			return r.reportMissingAnalysisAgent(ctx, scan, missingAgent)
		}
		if err := r.createScanRun(ctx, scan, "initial", "", ""); err != nil {
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	progressed, err := r.progressLatestScanRun(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}
	if progressed {
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	if scheduleErr != nil {
		if updateErr := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
			s.Status.Phase = repositoryScanPhaseError
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "InvalidSchedule", repositoryScanConditionMessage(scheduleErr.Error(), "invalid scan schedule")))
		}); updateErr != nil {
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, nil
	}
	if sched == nil {
		return ctrl.Result{}, nil
	}

	base, err := r.scheduleCursor(ctx, scan)
	if err != nil {
		return ctrl.Result{}, err
	}
	nextRun := sched.Next(base)
	if time.Now().Before(nextRun) {
		return ctrl.Result{RequeueAfter: time.Until(nextRun)}, nil
	}

	if missingAgent != "" {
		return r.reportMissingAnalysisAgent(ctx, scan, missingAgent)
	}
	if err := r.createScanRun(ctx, scan, scanModeIncremental, scan.Status.LastProcessedCommit, ""); err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
}

func ParseRepositoryScanSchedule(schedule string) (cron.Schedule, error) {
	return parseRepositorySchedule(schedule)
}

func parseRepositorySchedule(schedule string) (cron.Schedule, error) {
	parsed, err := cron.ParseStandard(schedule)
	if err != nil {
		return nil, err
	}
	if every, ok := parsed.(cron.ConstantDelaySchedule); ok && every.Delay < time.Minute {
		return nil, errors.New("@every interval must be at least 1 minute")
	}
	return parsed, nil
}

func taskSecurityStage(task *corev1alpha1.Task) string {
	if task == nil {
		return ""
	}
	if stage := strings.TrimSpace(task.Labels[labels.LabelSecurityStage]); stage != "" {
		return stage
	}
	if task.Labels[labels.LabelSecurityFindingID] != "" {
		switch strings.TrimSpace(task.Labels[labels.LabelSecurityMode]) {
		case security.StagePatch:
			return security.StagePatch
		case security.StagePatchVerify:
			return security.StagePatchVerify
		case security.StageValidation:
			return security.StageValidation
		}
	}
	return ""
}

func isScanPipelineStage(stage string) bool {
	switch stage {
	case security.StageThreatModel, security.StageMapper, security.StageReview:
		return true
	default:
		return false
	}
}

func isActiveTaskPhase(phase corev1alpha1.TaskPhase) bool {
	switch phase {
	case corev1alpha1.TaskPhasePending, corev1alpha1.TaskPhaseRunning, corev1alpha1.TaskPhaseFinalizing, corev1alpha1.TaskPhaseScheduled:
		return true
	default:
		return false
	}
}

func isFailedScanTaskPhase(phase corev1alpha1.TaskPhase) bool {
	return phase == corev1alpha1.TaskPhaseFailed || phase == corev1alpha1.TaskPhaseCancelled
}

func scanTaskRunID(task *corev1alpha1.Task) string {
	if task == nil {
		return ""
	}
	if scanID := strings.TrimSpace(task.Labels[labels.LabelSecurityScanID]); scanID != "" {
		return scanID
	}
	return security.ScanRunID(task.Name)
}

func latestOwnedScanPipelineRunID(tasks []corev1alpha1.Task) string {
	var latest *corev1alpha1.Task
	for i := range tasks {
		task := &tasks[i]
		if !isScanPipelineStage(taskSecurityStage(task)) {
			continue
		}
		if latest == nil {
			latest = task
			continue
		}
		if task.CreationTimestamp.After(latest.CreationTimestamp.Time) {
			latest = task
			continue
		}
		if task.CreationTimestamp.Equal(&latest.CreationTimestamp) && task.Name > latest.Name {
			latest = task
		}
	}
	return scanTaskRunID(latest)
}

func (r *RepositoryScanReconciler) scheduleCursor(ctx context.Context, scan *corev1alpha1.RepositoryScan) (time.Time, error) {
	base := scan.CreationTimestamp.Time
	for _, at := range []*metav1.Time{scan.Status.LastSuccessfulScanAt, scan.Status.LastScanAt} {
		if at != nil && at.After(base) {
			base = at.Time
		}
	}
	if r.SecurityStore == nil {
		return base, nil
	}
	runs, _, err := r.SecurityStore.ListScanRuns(ctx, scan.Namespace, scan.Name, 1, "")
	if err != nil {
		return time.Time{}, err
	}
	if len(runs) > 0 && runs[0].StartedAt.After(base) {
		base = runs[0].StartedAt
	}
	return base, nil
}

func (r *RepositoryScanReconciler) hasActiveScanPipelineTask(ctx context.Context, scan *corev1alpha1.RepositoryScan) (bool, error) {
	if r.Client == nil {
		return false, nil
	}
	tasks, err := r.listCurrentScanTasks(ctx, scan, "")
	if err != nil {
		return false, err
	}

	for _, task := range tasks.Items {
		if !isScanPipelineStage(taskSecurityStage(&task)) {
			continue
		}
		if task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase) {
			return true, nil
		}
	}
	return false, nil
}

//nolint:unparam // headCommit is usually mapper-resolved but kept for explicit scan ranges.
func (r *RepositoryScanReconciler) createScanRun(ctx context.Context, scan *corev1alpha1.RepositoryScan, mode, baseCommit, headCommit string) error {
	if err := security.EnsureRepositoryScanRunFinalizer(ctx, r.Client, r.APIReader, scan); err != nil {
		return err
	}
	if r.SecurityStore != nil {
		if _, err := security.RetireStaleScanRuns(ctx, r.SecurityStore, r.Client, r.APIReader, scan); err != nil {
			return err
		}
	}
	var threatModel string
	if r.SecurityStore != nil {
		model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
		if err == nil {
			threatModel = model.Content
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}

	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		if terminalScannerPolicyLoadError(err) {
			if statusErr := r.updateRepositoryScanPolicyError(ctx, scan, err); statusErr != nil {
				return errors.Join(err, statusErr)
			}
		}
		return err
	}
	scanID := security.NewScanRunID()
	taskName := security.ScanStageTaskNameForRun(scan.Name, mode, security.StageThreatModel, "", scanID)
	idempotencyKey := security.ScanRunIdempotencyKey(scan.Namespace, scan.Name, mode, baseCommit, headCommit, scan.Spec.SubPath, policy.Digest)
	if duplicate, err := r.hasActiveScanRun(ctx, scan); err != nil {
		return err
	} else if duplicate {
		return nil
	}
	timeout := metav1.Duration{Duration: 2 * time.Hour}
	priority := int32(700)
	resultBinding := security.AgentResultBinding{
		RepositoryScan: scan.Name,
		ScanID:         scanID,
		PolicyDigest:   policy.Digest,
	}

	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:        booleanTrueValue,
				labels.LabelCreatedBy:      repositorySecurityTaskCreator,
				labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID: scanID,
				labels.LabelSecurityMode:   mode,
				labels.LabelSecurityStage:  security.StageThreatModel,
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &scan.Spec.AnalysisAgentRef,
			Prompt:    security.BuildThreatModelResultPrompt(scan, mode, baseCommit, headCommit, threatModel, resultBinding, policy.PromptPolicy()),
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, headCommit),
		},
	}
	if err := controllerutil.SetControllerReference(scan, task, r.Scheme); err != nil {
		return err
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, r.agentRuntimePolicyReader(), task); err != nil {
		return fmt.Errorf("resolve threat-model Task AgentRuntime policy: %w", err)
	}
	run := &store.ScanRun{
		ID:                       scanID,
		Namespace:                scan.Namespace,
		RepositoryScan:           scan.Name,
		RepositoryScanUID:        string(scan.UID),
		RepositoryScanGeneration: scan.Generation,
		TaskName:                 taskName,
		Mode:                     mode,
		Phase:                    scanRunPhasePending,
		BaseCommit:               baseCommit,
		HeadCommit:               headCommit,
		ScannerPolicyVersion:     security.ScannerPolicyVersion,
		PolicyDigest:             policy.Digest,
		IdempotencyKey:           idempotencyKey,
		StartedAt:                time.Now().UTC(),
	}
	if err := r.ensureScanRunRecord(ctx, run); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		return err
	}
	if err := security.CreateInitialScanTask(ctx, r.SecurityStore, r.Client, r.APIReader, scan, run, task); err != nil {
		return err
	}

	err = r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
		s.Status.Phase = repositoryScanPhaseScanning
		s.Status.LastScanID = scanID
		s.Status.LastScanTaskName = taskName
		meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "Scanning", fmt.Sprintf("%s scan is running", titleCaseMode(mode))))
	})
	if errors.Is(err, store.ErrConflict) || apierrors.IsConflict(err) {
		if rollbackErr := security.RollbackScanRunAdmission(ctx, r.SecurityStore, r.Client, r.APIReader, scan, run); rollbackErr != nil {
			return errors.Join(err, rollbackErr)
		}
	}
	return err
}

func (r *RepositoryScanReconciler) hasActiveScanRun(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
) (bool, error) {
	if r.SecurityStore == nil {
		return false, nil
	}
	runs, err := r.SecurityStore.ListActiveScanRuns(ctx, scan.Namespace, scan.Name)
	if err != nil {
		return false, err
	}
	for i := range runs {
		run := &runs[i]
		if !activeScanRunPhase(run.Phase) {
			continue
		}
		hasActiveTask, err := r.scanRunHasActivePipelineTask(ctx, scan, run.ID)
		if err != nil {
			return false, err
		}
		if hasActiveTask {
			return true, nil
		}
		if run.Phase == scanRunPhasePending && time.Since(run.StartedAt) < scanRunAdmissionGrace {
			return true, nil
		}
		now := time.Now().UTC()
		run.Phase = scanRunPhaseFailed
		run.CompletedAt = &now
		run.ErrorMessage = "scan run has no active pipeline task for its idempotency key"
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return false, err
		}
		metrics.RecordSecurityScanRun(run.Mode, run.Phase)
	}
	return false, nil
}

func (r *RepositoryScanReconciler) scanRunHasActivePipelineTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, runID string) (bool, error) {
	if r.Client == nil || strings.TrimSpace(runID) == "" {
		return false, nil
	}
	tasks, err := r.listCurrentScanTasks(ctx, scan, runID)
	if err != nil {
		return false, err
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if !isScanPipelineStage(taskSecurityStage(task)) {
			continue
		}
		if task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase) {
			return true, nil
		}
	}
	return false, nil
}

func (r *RepositoryScanReconciler) ensureScanRunRecord(ctx context.Context, run *store.ScanRun) error {
	if r.SecurityStore == nil || run == nil {
		return nil
	}

	_, err := r.SecurityStore.GetScanRun(ctx, run.Namespace, run.ID)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, store.ErrNotFound):
		return err
	}

	if err := r.SecurityStore.CreateScanRun(ctx, run); err != nil {
		_, getErr := r.SecurityStore.GetScanRun(ctx, run.Namespace, run.ID)
		switch {
		case getErr == nil:
			return nil
		case errors.Is(getErr, store.ErrNotFound):
			return err
		default:
			return getErr
		}
	}

	return nil
}

func activeScanRunPhase(phase string) bool {
	return phase == scanRunPhasePending || phase == scanRunPhaseRunning
}

func ensureScanRunPolicyDigest(run *store.ScanRun, policy security.ScannerPolicy) error {
	if run == nil {
		return nil
	}
	if run.PolicyDigest == "" {
		run.PolicyDigest = policy.Digest
		return nil
	}
	if policy.Digest != "" && run.PolicyDigest != policy.Digest {
		return fmt.Errorf("%w: recorded %s current %s", errScannerPolicyDigestChanged, run.PolicyDigest, policy.Digest)
	}
	return nil
}

func (r *RepositoryScanReconciler) recordTerminalScanRunError(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, failure error) error {
	if err := r.markScanRunTerminalError(ctx, scan, run, failure); err != nil {
		return errors.Join(failure, err)
	}
	return failure
}

func (r *RepositoryScanReconciler) updateRepositoryScanPolicyError(ctx context.Context, scan *corev1alpha1.RepositoryScan, failure error) error {
	if scan == nil || failure == nil {
		return nil
	}
	message := failure.Error()
	return r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
		s.Status.Phase = repositoryScanPhaseError
		meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "ScanFailed", repositoryScanConditionMessage(message, "scanner policy could not be loaded")))
	})
}

func (r *RepositoryScanReconciler) markScanRunTerminalError(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, failure error) error {
	if r.SecurityStore == nil || run == nil || failure == nil {
		return nil
	}
	if !terminalScanRunPhase(run.Phase) {
		previousPhase := run.Phase
		now := time.Now().UTC()
		message := failure.Error()
		run.Phase = scanRunPhaseFailed
		run.CompletedAt = &now
		run.ErrorMessage = message
		run.Summary = message
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return err
		}
		if !terminalScanRunPhase(previousPhase) {
			metrics.RecordSecurityScanRun(run.Mode, run.Phase)
		}
	} else {
		now := time.Now().UTC()
		message := failure.Error()
		run.Phase = scanRunPhaseFailed
		run.CompletedAt = &now
		run.ErrorMessage = message
		run.Summary = message
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return err
		}
	}
	if scan == nil {
		return nil
	}
	if err := r.refreshScanRunStatus(ctx, scan, run, run.ID, true); err != nil {
		return err
	}
	return nil
}

func (r *RepositoryScanReconciler) createMapperTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) error {
	if !security.ScanRunMatchesRepositoryScan(run, scan) {
		return store.ErrConflict
	}
	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		if run != nil && activeScanRunPhase(run.Phase) && terminalScannerPolicyLoadError(err) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	if err := ensureScanRunPolicyDigest(run, policy); err != nil {
		if errors.Is(err, errScannerPolicyDigestChanged) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		return err
	}
	crossComponentEnv, err := r.mapperCrossComponentEnv(ctx, scan, run)
	if err != nil {
		return err
	}
	timeout := metav1.Duration{Duration: 30 * time.Minute}
	priority := int32(690)
	taskName := security.ScanStageTaskNameForRun(scan.Name, run.Mode, security.StageMapper, "", run.ID)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:        booleanTrueValue,
				labels.LabelCreatedBy:      repositorySecurityTaskCreator,
				labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID: run.ID,
				labels.LabelSecurityMode:   run.Mode,
				labels.LabelSecurityStage:  security.StageMapper,
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:     corev1alpha1.TaskTypeContainer,
			Command:  []string{"--security-mapper"},
			Timeout:  &timeout,
			Priority: &priority,
			Env: append([]corev1.EnvVar{
				{Name: security.EnvRepositoryScanName, Value: scan.Name},
				{Name: security.EnvStage, Value: security.StageMapper},
				{Name: security.EnvScanID, Value: run.ID},
				{Name: security.EnvScannerPolicyVersion, Value: security.ScannerPolicyVersion},
				{Name: security.EnvPolicyDigest, Value: policy.Digest},
				{Name: security.EnvPolicyProvenance, Value: security.PolicyProvenanceEnv(policy)},
				{Name: security.EnvScanBaseCommit, Value: run.BaseCommit},
				{Name: security.EnvScanHeadCommit, Value: run.HeadCommit},
			}, crossComponentEnv...),
			Workspace: repositoryScanTaskWorkspaceAtCommit(targetScan, "", run.HeadCommit),
		},
	}
	if err := controllerutil.SetControllerReference(scan, task, r.Scheme); err != nil {
		return err
	}
	return r.createOrValidateScanStageTask(ctx, scan, run, task)
}

func (r *RepositoryScanReconciler) mapperCrossComponentEnv(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) ([]corev1.EnvVar, error) {
	if run.BaseCommit != "" {
		return nil, nil
	}
	env := []corev1.EnvVar{{Name: security.EnvBaselineAudit, Value: booleanTrueValue}}
	if r.SecurityStore == nil {
		return env, nil
	}
	var threatModelInvestigations []security.SecurityInvestigation
	model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	switch {
	case err == nil:
		threatModelInvestigations = security.ThreatModelInvestigations(model.Content)
	case errors.Is(err, store.ErrNotFound):
	default:
		return nil, err
	}
	variantInvestigations, err := r.collectVariantInvestigationsForRun(ctx, scan, run)
	if err != nil {
		return nil, err
	}
	investigations := combineMapperInvestigations(threatModelInvestigations, variantInvestigations)
	if len(investigations) > 0 {
		data, err := json.Marshal(investigations)
		if err != nil {
			return nil, err
		}
		env = append(env, corev1.EnvVar{Name: security.EnvInvestigations, Value: strings.ReplaceAll(string(data), "$", "$$")})
	}
	return env, nil
}

func (r *RepositoryScanReconciler) collectVariantInvestigationsForRun(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
) ([]security.SecurityInvestigation, error) {
	if r.SecurityStore == nil || scan == nil || run == nil {
		return nil, nil
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		targetScan = scan
	}
	target := trustedFindingsRepository(targetScan, run)
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	targetKeysByRun := make(map[string]findingRunTargetKey)
	var variantInvestigations []security.SecurityInvestigation
	cursor := ""
	const maxVariantCandidates = 8
	for len(variantInvestigations) < maxVariantCandidates {
		page, next, listErr := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
			Namespace:        scan.Namespace,
			RepositoryScan:   scan.Name,
			ValidationStatus: findingValidationStatusValidated,
			Limit:            50,
			Cursor:           cursor,
		})
		if listErr != nil {
			return nil, listErr
		}
		for i := range page {
			candidate := page[i]
			if findingUserFinalState(candidate.State) {
				continue
			}
			matched, matchErr := r.findingTargetKeyMatches(ctx, targetScan, target, targetKey, &candidate, targetKeysByRun)
			if matchErr != nil {
				return nil, matchErr
			}
			if !matched {
				continue
			}
			if inv, ok := security.BuildVariantInvestigation(&candidate); ok {
				variantInvestigations = append(variantInvestigations, inv)
				if len(variantInvestigations) >= maxVariantCandidates {
					break
				}
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	return variantInvestigations, nil
}

func combineMapperInvestigations(threatModel, variants []security.SecurityInvestigation) []security.SecurityInvestigation {
	const (
		maxTotalInvestigations = 8
		reservedVariantSlots   = 3
	)
	tmClean := security.SanitizeInvestigations(threatModel)
	varClean := security.SanitizeInvestigations(variants)
	if len(varClean) == 0 {
		return tmClean
	}
	if len(tmClean) == 0 {
		return varClean
	}
	variantTake := min(len(varClean), reservedVariantSlots)
	tmTake := min(len(tmClean), maxTotalInvestigations-variantTake)
	remaining := maxTotalInvestigations - tmTake - variantTake
	if remaining > 0 && len(varClean) > variantTake {
		variantTake += min(remaining, len(varClean)-variantTake)
	}
	combined := make([]security.SecurityInvestigation, 0, tmTake+variantTake)
	combined = append(combined, tmClean[:tmTake]...)
	combined = append(combined, varClean[:variantTake]...)
	return security.SanitizeInvestigations(combined)
}

type latestScanPipelineState struct {
	hasSucceededThreatModel bool
	hasMapperTasks          bool
	hasSucceededMapper      bool
	hasReviewTasks          bool
	hasActiveTask           bool
}

func latestScanPipelineStateForRun(tasks []corev1alpha1.Task, scanID string) latestScanPipelineState {
	state := latestScanPipelineState{}
	for i := range tasks {
		task := &tasks[i]
		if scanTaskRunID(task) != scanID {
			continue
		}
		switch taskSecurityStage(task) {
		case security.StageThreatModel:
			state.hasSucceededThreatModel = task.Status.Phase == corev1alpha1.TaskPhaseSucceeded || state.hasSucceededThreatModel
		case security.StageMapper:
			state.hasMapperTasks = true
			state.hasSucceededMapper = task.Status.Phase == corev1alpha1.TaskPhaseSucceeded || state.hasSucceededMapper
		case security.StageReview:
			state.hasReviewTasks = true
		}
		if isActiveTaskPhase(task.Status.Phase) {
			state.hasActiveTask = true
		}
	}
	return state
}

func (r *RepositoryScanReconciler) pendingReviewSlices(ctx context.Context, scan *corev1alpha1.RepositoryScan, runID string) ([]store.ReviewSlice, error) {
	const pageSize = 1000
	var all []store.ReviewSlice
	cursor := ""
	for {
		reviewSlices, nextCursor, err := r.SecurityStore.ListReviewSlices(ctx, store.ReviewSliceFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			Status:         reviewSliceStatusPending,
			LastScanRunID:  runID,
			Limit:          pageSize,
			Cursor:         cursor,
		})
		if err != nil {
			return nil, err
		}
		all = append(all, reviewSlices...)
		if nextCursor == "" {
			return all, nil
		}
		cursor = nextCursor
	}
}

func reviewSliceMatchesChangedFiles(slice store.ReviewSlice, changedFiles map[string]struct{}) bool {
	for _, file := range slice.OwnedFiles {
		if _, ok := changedFiles[normalizeRepoPath(file.Path)]; ok {
			return true
		}
	}
	if slice.Confidence != confidenceHigh {
		return false
	}
	for _, file := range slice.ContextFiles {
		if _, ok := changedFiles[normalizeRepoPath(file.Path)]; ok {
			return true
		}
	}
	for _, test := range slice.Tests {
		if _, ok := changedFiles[normalizeRepoPath(test.Path)]; ok {
			return true
		}
	}
	return false
}

func normalizeRepoPath(value string) string {
	return strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
}

func attachChangedMetadataToReviewSlice(slice *store.ReviewSlice, changedFiles []string, changedLineRanges []security.ChangedLineRange) {
	if slice == nil {
		return
	}
	slicePaths := reviewSlicePathSet(*slice)
	slice.ChangedFiles = reviewSliceChangedFiles(changedFiles, slicePaths)
	slice.ChangedLineRanges = reviewSliceChangedLineRanges(changedLineRanges, slicePaths)
}

func reviewSlicePathSet(slice store.ReviewSlice) map[string]struct{} {
	paths := map[string]struct{}{}
	for _, file := range slice.Entrypoints {
		if normalized := normalizeRepoPath(file.Path); security.SafeRepoPath(normalized) {
			paths[normalized] = struct{}{}
		}
	}
	for _, file := range slice.OwnedFiles {
		if normalized := normalizeRepoPath(file.Path); security.SafeRepoPath(normalized) {
			paths[normalized] = struct{}{}
		}
	}
	for _, file := range slice.ContextFiles {
		if normalized := normalizeRepoPath(file.Path); security.SafeRepoPath(normalized) {
			paths[normalized] = struct{}{}
		}
	}
	for _, test := range slice.Tests {
		if normalized := normalizeRepoPath(test.Path); security.SafeRepoPath(normalized) {
			paths[normalized] = struct{}{}
		}
	}
	return paths
}

func reviewSliceChangedFiles(changedFiles []string, slicePaths map[string]struct{}) []string {
	seen := map[string]struct{}{}
	out := make([]string, 0, len(changedFiles))
	for _, file := range changedFiles {
		file = normalizeRepoPath(file)
		if !security.SafeRepoPath(file) {
			continue
		}
		if _, ok := slicePaths[file]; !ok {
			continue
		}
		if _, ok := seen[file]; ok {
			continue
		}
		seen[file] = struct{}{}
		out = append(out, file)
	}
	sort.Strings(out)
	return out
}

func reviewSliceChangedLineRanges(changedLineRanges []security.ChangedLineRange, slicePaths map[string]struct{}) []security.ChangedLineRange {
	out := make([]security.ChangedLineRange, 0, len(changedLineRanges))
	for _, lineRange := range changedLineRanges {
		lineRange.Path = normalizeRepoPath(lineRange.Path)
		if !security.SafeRepoPath(lineRange.Path) || lineRange.StartLine <= 0 || lineRange.EndLine < lineRange.StartLine {
			continue
		}
		if _, ok := slicePaths[lineRange.Path]; !ok {
			continue
		}
		out = append(out, lineRange)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		if out[i].StartLine != out[j].StartLine {
			return out[i].StartLine < out[j].StartLine
		}
		return out[i].EndLine < out[j].EndLine
	})
	return out
}

func changedFileSet(files []string) map[string]struct{} {
	out := make(map[string]struct{}, len(files))
	for _, file := range files {
		file = normalizeRepoPath(file)
		if file == "" {
			continue
		}
		out[file] = struct{}{}
	}
	return out
}

func trustedFindingsRepository(scan *corev1alpha1.RepositoryScan, run *store.ScanRun) security.FindingsV2Repository {
	repo := security.FindingsV2Repository{
		RepoURL: strings.TrimSpace(scan.Spec.RepoURL),
		Branch:  trustedFindingsBranch(scan),
		SubPath: strings.Trim(strings.TrimSpace(scan.Spec.SubPath), "/"),
	}
	if run != nil {
		repo.BaseSHA = run.BaseCommit
		repo.HeadSHA = run.HeadCommit
	}
	return repo
}

func repositoryScanWithFrozenWorkspaceTarget(scan *corev1alpha1.RepositoryScan, workspace *corev1alpha1.WorkspaceConfig) (*corev1alpha1.RepositoryScan, error) {
	if scan == nil || workspace == nil {
		return nil, fmt.Errorf("scan run workspace target is missing")
	}
	if security.CanonicalRepositoryCloneURL(workspace.GitRepo) != security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL) {
		return nil, fmt.Errorf("scan run workspace repository does not match the repository scan")
	}
	branch := strings.TrimSpace(workspace.Branch)
	ref := strings.TrimSpace(workspace.Ref)
	if branch == "" && ref == "" {
		return nil, fmt.Errorf("scan run workspace branch or ref is missing")
	}
	frozen := scan.DeepCopy()
	frozen.Spec.Branch = branch
	declaredRef := security.EffectiveRef(scan)
	if ref != "" && store.ValidateGitObjectID("pinned scan commit", ref) == nil {
		if declaredRef != "" && !strings.EqualFold(declaredRef, ref) {
			frozen.Spec.Ref = declaredRef
		} else if declaredRef == "" && branch != "" {
			frozen.Spec.Ref = ""
		} else {
			frozen.Spec.Ref = ref
		}
	} else {
		frozen.Spec.Ref = ref
	}
	frozen.Spec.SubPath = strings.Trim(strings.TrimSpace(workspace.SubPath), "/")
	return frozen, nil
}

func (r *RepositoryScanReconciler) repositoryScanWithFrozenRunTarget(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) (*corev1alpha1.RepositoryScan, error) {
	if r.Client == nil || scan == nil || run == nil || strings.TrimSpace(run.TaskName) == "" {
		return nil, fmt.Errorf("scan run target task is missing")
	}
	task := &corev1alpha1.Task{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: run.TaskName}, task); err != nil {
		return nil, err
	}
	if scanTaskRunID(task) != run.ID || task.Labels[labels.LabelSecurityTarget] != labels.SelectorValue(scan.Name) || !isScanPipelineStage(taskSecurityStage(task)) {
		return nil, fmt.Errorf("scan run target task identity does not match the scan run")
	}
	return repositoryScanWithFrozenWorkspaceTarget(scan, task.Spec.Workspace)
}

func (r *RepositoryScanReconciler) trustedFindingsRepositoryForRunTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, task *corev1alpha1.Task) (security.FindingsV2Repository, string) {
	if task == nil || task.Spec.Workspace == nil {
		return security.FindingsV2Repository{}, "scan run workspace target is missing"
	}
	if run != nil {
		if expectedCommit := strings.TrimSpace(run.HeadCommit); expectedCommit != "" &&
			store.ValidateGitObjectID("scan head commit", expectedCommit) == nil {
			if actualRef := strings.TrimSpace(task.Spec.Workspace.Ref); actualRef != expectedCommit {
				return security.FindingsV2Repository{}, "review task workspace commit does not match scan run head commit"
			}
		}
	}
	if targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run); err == nil {
		return trustedFindingsRepository(targetScan, run), ""
	}
	taskScan, err := repositoryScanWithFrozenWorkspaceTarget(scan, task.Spec.Workspace)
	if err != nil {
		return security.FindingsV2Repository{}, err.Error()
	}
	if pinnedRef := strings.TrimSpace(task.Spec.Workspace.Ref); pinnedRef != "" &&
		run != nil && strings.TrimSpace(run.HeadCommit) != "" &&
		pinnedRef == strings.TrimSpace(run.HeadCommit) &&
		strings.TrimSpace(task.Spec.Workspace.Branch) != "" &&
		store.ValidateGitObjectID("pinned scan commit", pinnedRef) == nil {
		taskScan.Spec.Ref = ""
	}
	return trustedFindingsRepository(taskScan, run), ""
}

func frozenScanTargetFromTasks(scan *corev1alpha1.RepositoryScan, run *store.ScanRun, tasks []corev1alpha1.Task) (security.FindingsV2Repository, bool) {
	if scan == nil || run == nil || strings.TrimSpace(run.TaskName) == "" {
		return security.FindingsV2Repository{}, false
	}
	for i := range tasks {
		task := &tasks[i]
		if task.Name != run.TaskName || scanTaskRunID(task) != run.ID || task.Labels[labels.LabelSecurityTarget] != labels.SelectorValue(scan.Name) || !isScanPipelineStage(taskSecurityStage(task)) {
			continue
		}
		frozen, err := repositoryScanWithFrozenWorkspaceTarget(scan, task.Spec.Workspace)
		if err != nil {
			return security.FindingsV2Repository{}, false
		}
		return trustedFindingsRepository(frozen, run), true
	}
	return security.FindingsV2Repository{}, false
}

func trustedFindingsBranch(scan *corev1alpha1.RepositoryScan) string {
	return security.LogicalTargetBranch(scan)
}

func reviewSliceAgentRef(scan *corev1alpha1.RepositoryScan, reviewSlice store.ReviewSlice) corev1alpha1.AgentReference {
	reviewAgentRef := scan.Spec.AnalysisAgentRef
	if scan.Spec.ScoutAgentRef != nil && strings.TrimSpace(scan.Spec.ScoutAgentRef.Name) != "" &&
		reviewSlice.Kind != security.SliceKindInvestigation && reviewSlice.Kind != security.SliceKindBaseline {
		reviewAgentRef = *scan.Spec.ScoutAgentRef
	}
	return reviewAgentRef
}

func (r *RepositoryScanReconciler) createReviewTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, threatModel string, reviewSlices []store.ReviewSlice) error {
	if !security.ScanRunMatchesRepositoryScan(run, scan) {
		return store.ErrConflict
	}
	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		if run != nil && activeScanRunPhase(run.Phase) && terminalScannerPolicyLoadError(err) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	if err := ensureScanRunPolicyDigest(run, policy); err != nil {
		if errors.Is(err, errScannerPolicyDigestChanged) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		return err
	}
	var existingTasks []corev1alpha1.Task
	var budgetSnapshot *reviewTaskBudgetSnapshot
	var singlePool types.NamespacedName
	usePerAgentBudget := targetScan.Spec.ScoutAgentRef != nil && strings.TrimSpace(targetScan.Spec.ScoutAgentRef.Name) != ""
	if r.Client != nil {
		existing, err := r.listCurrentScanTasksFrom(ctx, uncachedReader(r.APIReader, r.Client), scan, "")
		if err != nil {
			return err
		}
		existingTasks = existing.Items
		if usePerAgentBudget {
			budgetSnapshot, err = r.newReviewTaskBudgetSnapshot(ctx, existingTasks, run.ID)
			if err != nil {
				return err
			}
		} else {
			available, err := r.reviewTaskBudget(ctx, existingTasks, run.ID)
			if err != nil {
				return err
			}
			reviewSlices = reviewSlices[:min(len(reviewSlices), available)]
			singlePool, _ = r.reviewRuntimePool(ctx, existingTasks, run.ID)
		}
	}
	for _, reviewSlice := range reviewSlices {
		agentRef := reviewSliceAgentRef(targetScan, reviewSlice)
		pool := singlePool
		if budgetSnapshot != nil {
			available, agentPool := budgetSnapshot.budgetForAgent(ctx, r, scan.Namespace, agentRef)
			if available <= 0 {
				continue
			}
			pool = agentPool
		}
		task, err := r.buildReviewTask(ctx, targetScan, run, threatModel, reviewSlice, policy, securityReviewInitialAttempt)
		if err != nil {
			return err
		}
		if err := r.createOrValidateScanStageTask(ctx, scan, run, task); err != nil {
			return err
		}
		r.reviewTaskLedger().recordForAgent(client.ObjectKeyFromObject(task), pool, reviewAgentScopeKey{
			taskNamespace: task.Namespace,
			agent:         agentRefKey(scan.Namespace, agentRef),
		}, time.Now())
		if budgetSnapshot != nil {
			budgetSnapshot.recordCreated(client.ObjectKeyFromObject(task), scan.Namespace, agentRef, pool)
		}
	}
	return nil
}

func (r *RepositoryScanReconciler) buildReviewTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	threatModel string,
	reviewSlice store.ReviewSlice,
	policy security.ScannerPolicy,
	attempt int,
) (*corev1alpha1.Task, error) {
	if attempt != securityReviewInitialAttempt && attempt != securityReviewRetryAttempt {
		return nil, fmt.Errorf("unsupported security review attempt %d", attempt)
	}
	manifest, digest, err := security.ParseTrustedReviewContextManifest([]byte(reviewSlice.ReviewContextJSON))
	if err != nil {
		return nil, fmt.Errorf("review slice %s trusted context: %w", reviewSlice.ID, err)
	}
	if digest != reviewSlice.ReviewContextHash {
		return nil, fmt.Errorf("review slice %s trusted context digest changed", reviewSlice.ID)
	}

	taskName := security.ScanStageTaskNameForRun(scan.Name, run.Mode, security.StageReview, reviewSlice.ID, run.ID)
	if attempt > securityReviewInitialAttempt {
		taskName = security.ScanStageRetryTaskName(scan.Name, run.ID, security.StageReview, reviewSlice.ID, attempt)
	}
	resultBinding := security.AgentResultBinding{
		RepositoryScan: scan.Name,
		ScanID:         run.ID,
		PolicyDigest:   policy.Digest,
		ContextDigest:  digest,
	}
	metrics.RecordSecurityReviewContextBytes(manifest.PromptBytes)
	promptPolicy := policy.PromptPolicy()
	promptPolicy.DismissedFeedback = manifest.DismissedFeedback
	target := trustedFindingsRepository(scan, run)
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	filteredNotes := security.FilterOperationalNotesByTarget(security.ThreatModelOperationalNotes(threatModel), targetKey)
	promptPolicy.OperationalNotes = security.FormatOperationalNotesForPrompt(filteredNotes)
	scopedThreatModel := security.RenderThreatModelOperationalNotes(threatModel, filteredNotes)
	prompt := security.BuildReviewResultPrompt(
		scan, run.Mode, run.BaseCommit, run.HeadCommit, scopedThreatModel, reviewSlice,
		resultBinding, *manifest, trustedFindingsRepository(scan, run), promptPolicy,
	)
	if attempt == securityReviewRetryAttempt {
		prompt += securityReviewRetryPrompt
	}
	timeout := metav1.Duration{Duration: 2 * time.Hour}
	priority := int32(700)
	reviewAgentRef := reviewSliceAgentRef(scan, reviewSlice)
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:      taskName,
			Namespace: scan.Namespace,
			Labels: map[string]string{
				labels.LabelManaged:         booleanTrueValue,
				labels.LabelCreatedBy:       repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:  labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:  run.ID,
				labels.LabelSecurityMode:    run.Mode,
				labels.LabelSecurityStage:   security.StageReview,
				labels.LabelSecuritySliceID: reviewSlice.ID,
			},
			Annotations: map[string]string{
				labels.AnnotationSecurityReviewAttempt: strconv.Itoa(attempt),
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &reviewAgentRef,
			Prompt:    prompt,
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, run.HeadCommit),
		},
	}
	if err := controllerutil.SetControllerReference(scan, task, r.Scheme); err != nil {
		return nil, err
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, r.agentRuntimePolicyReader(), task); err != nil {
		return nil, fmt.Errorf("resolve review Task AgentRuntime policy: %w", err)
	}
	return task, nil
}

func (r *RepositoryScanReconciler) progressLatestScanRun(ctx context.Context, scan *corev1alpha1.RepositoryScan) (bool, error) {
	if r.Client == nil || r.SecurityStore == nil {
		return false, nil
	}

	tasks, err := r.listCurrentScanTasks(ctx, scan, "")
	if err != nil {
		return false, err
	}

	scanID := latestOwnedScanPipelineRunID(tasks.Items)
	if scanID == "" {
		scanID = strings.TrimSpace(scan.Status.LastScanID)
	}
	if scanID == "" {
		return false, nil
	}

	state := latestScanPipelineStateForRun(tasks.Items, scanID)
	if state.hasActiveTask {
		return false, nil
	}

	if !state.hasSucceededThreatModel {
		return false, nil
	}
	if err := r.ingestTerminalStageTasks(ctx, scan, tasks.Items, scanID); err != nil {
		return false, err
	}

	run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, scanID)
	if err != nil {
		return false, err
	}
	if !security.ScanRunMatchesRepositoryScan(run, scan) {
		return false, nil
	}
	if run.Phase == scanRunPhaseSucceeded || run.Phase == scanRunPhaseFailed {
		return false, nil
	}

	if state.hasReviewTasks {
		return r.retryMissingReviewSliceTasks(ctx, scan, run, tasks.Items)
	}

	if !state.hasMapperTasks {
		if err := r.createMapperTask(ctx, scan, run); err != nil {
			return false, err
		}
		run.Phase = scanRunPhaseRunning
		run.Summary = "Threat model generated; deterministic mapper started"
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return false, err
		}
		return true, nil
	}
	if !state.hasSucceededMapper {
		return false, nil
	}

	return r.progressScanRunAfterMapper(ctx, scan, run)
}

func (r *RepositoryScanReconciler) ingestTerminalStageTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan, tasks []corev1alpha1.Task, scanID string) error {
	stageTasks := make([]*corev1alpha1.Task, 0, 2)
	for i := range tasks {
		task := &tasks[i]
		if scanTaskRunID(task) != scanID || !task.Status.Phase.IsTerminal() {
			continue
		}
		switch taskSecurityStage(task) {
		case security.StageThreatModel, security.StageMapper:
			stageTasks = append(stageTasks, task)
		}
	}
	slices.SortFunc(stageTasks, func(a, b *corev1alpha1.Task) int {
		return compareScanTasksForIngestion(*a, *b)
	})
	for _, task := range stageTasks {
		if err := r.ingestScanTask(ctx, scan, task); err != nil {
			return err
		}
	}
	return nil
}

func (r *RepositoryScanReconciler) retryMissingReviewSliceTasks(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	tasks []corev1alpha1.Task,
) (bool, error) {
	missing, err := r.startMissingReviewSliceTasks(ctx, scan, run, tasks)
	if err != nil || missing == 0 {
		return false, err
	}
	run.Summary = fmt.Sprintf("Threat model generated; retrying %d pending review slices", missing)
	run.Phase = scanRunPhaseRunning
	run.CompletedAt = nil
	run.ErrorMessage = ""
	if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
		return false, err
	}
	return true, nil
}

func (r *RepositoryScanReconciler) startMissingReviewSliceTasks(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	tasks []corev1alpha1.Task,
) (int, error) {
	reviewSlices, err := r.pendingReviewSlices(ctx, scan, run.ID)
	if err != nil {
		return 0, err
	}
	missing := make([]store.ReviewSlice, 0, len(reviewSlices))
	for _, reviewSlice := range reviewSlices {
		if reviewSliceTaskExists(tasks, run.ID, reviewSlice.ID) {
			continue
		}
		missing = append(missing, reviewSlice)
	}
	if len(missing) == 0 {
		return 0, nil
	}
	var threatModel string
	if r.SecurityStore != nil {
		model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
		if err == nil {
			threatModel = model.Content
		} else if !errors.Is(err, store.ErrNotFound) {
			return 0, err
		}
	}
	if err := r.createReviewTasks(ctx, scan, run, threatModel, missing); err != nil {
		return 0, err
	}
	return len(missing), nil
}

func (r *RepositoryScanReconciler) topUpReviewTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan) error {
	if r.Client == nil || r.SecurityStore == nil {
		return nil
	}
	tasks, err := r.listCurrentScanTasks(ctx, scan, "")
	if err != nil {
		return err
	}
	scanID := latestOwnedScanPipelineRunID(tasks.Items)
	if scanID == "" || !latestScanPipelineStateForRun(tasks.Items, scanID).hasReviewTasks {
		return nil
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		stage := taskSecurityStage(task)
		if scanTaskRunID(task) == scanID && isScanPipelineStage(stage) && stage != security.StageReview &&
			(task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase)) {
			return nil
		}
	}
	if scan.Spec.ScoutAgentRef == nil || strings.TrimSpace(scan.Spec.ScoutAgentRef.Name) == "" {
		if outstandingReviewTasks(tasks.Items, scanID) >= r.reviewTaskWindow(ctx, tasks.Items, scanID) {
			return nil
		}
	}
	run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, scanID)
	if err != nil {
		return err
	}
	if !security.ScanRunMatchesRepositoryScan(run, scan) || !activeScanRunPhase(run.Phase) {
		return nil
	}
	_, err = r.startMissingReviewSliceTasks(ctx, scan, run, tasks.Items)
	return err
}

const maxOutstandingReviewTasks = 16

func (r *RepositoryScanReconciler) reviewTaskWindow(ctx context.Context, tasks []corev1alpha1.Task, runID string) int {
	dispatch := r.ACPDispatchMaxConcurrentTasks
	if dispatch <= 0 {
		dispatch = DefaultACPDispatchWorkers
	}
	prompts := 1
	if _, live := r.reviewRuntimePool(ctx, tasks, runID); live > 0 {
		prompts = live
	}
	return maxOutstandingReviewTasks / DefaultACPDispatchWorkers * min(dispatch, prompts)
}

type reviewPoolCandidate struct {
	key           types.NamespacedName
	prompts       int
	poolCreatedAt metav1.Time
	taskCreatedAt metav1.Time
}

func newerReviewPoolCandidate(a, b reviewPoolCandidate) reviewPoolCandidate {
	if b.prompts <= 0 {
		return a
	}
	if a.prompts <= 0 {
		return b
	}
	if b.poolCreatedAt.After(a.poolCreatedAt.Time) {
		return b
	}
	if b.poolCreatedAt.Equal(&a.poolCreatedAt) && b.taskCreatedAt.After(a.taskCreatedAt.Time) {
		return b
	}
	return a
}

type reviewPoolLookupResult struct {
	prompts   int
	createdAt metav1.Time
	valid     bool
	err       bool
}

func (r *RepositoryScanReconciler) lookupReviewRuntimePool(
	ctx context.Context,
	cache map[types.NamespacedName]reviewPoolLookupResult,
	key types.NamespacedName,
) reviewPoolLookupResult {
	if cached, ok := cache[key]; ok {
		return cached
	}
	pool := &corev1alpha1.RuntimePool{}
	if err := r.Get(ctx, key, pool); err != nil {
		res := reviewPoolLookupResult{err: !apierrors.IsNotFound(err)}
		cache[key] = res
		return res
	}
	if !pool.DeletionTimestamp.IsZero() {
		cache[key] = reviewPoolLookupResult{}
		return reviewPoolLookupResult{}
	}
	if pool.Status.Lifecycle != "" && pool.Status.Lifecycle != corev1alpha1.RuntimePoolLifecycleServing {
		cache[key] = reviewPoolLookupResult{}
		return reviewPoolLookupResult{}
	}
	if pool.Status.AdmissionState != "" &&
		pool.Status.AdmissionState != corev1alpha1.RuntimePoolAdmissionAccepting &&
		pool.Status.AdmissionState != corev1alpha1.RuntimePoolAdmissionClosed {
		cache[key] = reviewPoolLookupResult{}
		return reviewPoolLookupResult{}
	}
	prompts := int(pool.Status.Capacity.MaxRunningPrompts)
	if prompts <= 0 && pool.Spec.Capacity != nil {
		prompts = int(pool.Spec.Capacity.MaxRunningPrompts)
	}
	if prompts <= 0 {
		cache[key] = reviewPoolLookupResult{}
		return reviewPoolLookupResult{}
	}
	res := reviewPoolLookupResult{prompts: prompts, createdAt: pool.CreationTimestamp, valid: true}
	cache[key] = res
	return res
}

func (r *RepositoryScanReconciler) reviewRuntimePoolForAgent(
	ctx context.Context,
	tasks []corev1alpha1.Task,
	allReviewTasks []corev1alpha1.Task,
	runID string,
	defaultNamespace string,
	agentRef corev1alpha1.AgentReference,
) (types.NamespacedName, int, bool) {
	if r.Client == nil {
		return types.NamespacedName{}, 0, false
	}
	poolCache := make(map[types.NamespacedName]reviewPoolLookupResult)
	activeRun, errRun := r.reviewRuntimePoolFromTasks(ctx, poolCache, tasks, runID, defaultNamespace, agentRef, true, true)
	activeAll, errAll := r.reviewRuntimePoolFromTasks(ctx, poolCache, allReviewTasks, "", defaultNamespace, agentRef, false, true)
	if errRun || errAll {
		return types.NamespacedName{}, 0, true
	}
	if bestActive := newerReviewPoolCandidate(activeRun, activeAll); bestActive.prompts > 0 {
		return bestActive.key, bestActive.prompts, false
	}
	doneRun, errDoneRun := r.reviewRuntimePoolFromTasks(ctx, poolCache, tasks, runID, defaultNamespace, agentRef, true, false)
	doneAll, errDoneAll := r.reviewRuntimePoolFromTasks(ctx, poolCache, allReviewTasks, "", defaultNamespace, agentRef, false, false)
	if errDoneRun || errDoneAll {
		return types.NamespacedName{}, 0, true
	}
	bestDone := newerReviewPoolCandidate(doneRun, doneAll)
	return bestDone.key, bestDone.prompts, false
}

func (r *RepositoryScanReconciler) reviewRuntimePoolFromTasks(
	ctx context.Context,
	poolCache map[types.NamespacedName]reviewPoolLookupResult,
	tasks []corev1alpha1.Task,
	runID string,
	defaultNamespace string,
	agentRef corev1alpha1.AgentReference,
	matchRunID bool,
	activeOnly bool,
) (reviewPoolCandidate, bool) {
	var best reviewPoolCandidate
	for i := range tasks {
		task := &tasks[i]
		stage := taskSecurityStage(task)
		if matchRunID && scanTaskRunID(task) != runID {
			continue
		}
		if (stage != security.StageReview && stage != security.StageThreatModel) || task.Status.Execution == nil {
			continue
		}
		if task.Namespace != defaultNamespace {
			continue
		}
		if task.Spec.AgentRef == nil || agentRefKey(task.Namespace, *task.Spec.AgentRef) != agentRefKey(defaultNamespace, agentRef) {
			continue
		}
		isActive := task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase)
		if activeOnly && !isActive {
			continue
		}
		name := strings.TrimSpace(task.Status.Execution.RuntimePoolName)
		if name == "" {
			continue
		}
		key := types.NamespacedName{Namespace: task.Namespace, Name: name}
		looked := r.lookupReviewRuntimePool(ctx, poolCache, key)
		if looked.err {
			return reviewPoolCandidate{}, true
		}
		if !looked.valid {
			continue
		}
		best = newerReviewPoolCandidate(best, reviewPoolCandidate{
			key:           key,
			prompts:       looked.prompts,
			poolCreatedAt: looked.createdAt,
			taskCreatedAt: task.CreationTimestamp,
		})
	}
	return best, false
}

func (r *RepositoryScanReconciler) reviewTaskWindowForPool(live int) int {
	dispatch := r.ACPDispatchMaxConcurrentTasks
	if dispatch <= 0 {
		dispatch = DefaultACPDispatchWorkers
	}
	prompts := 1
	if live > 0 {
		prompts = live
	}
	return maxOutstandingReviewTasks / DefaultACPDispatchWorkers * min(dispatch, prompts)
}

type reviewPoolBudgetInfo struct {
	pool      types.NamespacedName
	prompts   int
	lookupErr bool
}

type reviewAgentScopeKey struct {
	taskNamespace string
	agent         types.NamespacedName
}

type reviewTaskBudgetSnapshot struct {
	runID                    string
	runTasks                 []corev1alpha1.Task
	allReviewTasks           []corev1alpha1.Task
	dispatch                 int
	perPlace                 int
	sharedActive             int
	settled                  map[types.NamespacedName]bool
	activeOnPool             map[types.NamespacedName]int
	pendingOnPool            map[types.NamespacedName]int
	unassignedActiveByAgent  map[reviewAgentScopeKey]int
	pendingNamedByAgent      map[reviewAgentScopeKey]int
	pendingOnPoolByAgent     map[reviewAgentScopeKey]map[types.NamespacedName]int
	unassignedCreatedByAgent map[reviewAgentScopeKey]int
	agentPools               map[types.NamespacedName]reviewPoolBudgetInfo
	agentOutstandingInRun    map[types.NamespacedName]int
	poolCreated              map[types.NamespacedName]int
	sharedCreated            int
	now                      time.Time
}

func agentRefKey(defaultNamespace string, ref corev1alpha1.AgentReference) types.NamespacedName {
	ns := strings.TrimSpace(ref.Namespace)
	if ns == "" {
		ns = defaultNamespace
	}
	return types.NamespacedName{Namespace: ns, Name: strings.TrimSpace(ref.Name)}
}

func (r *RepositoryScanReconciler) newReviewTaskBudgetSnapshot(
	ctx context.Context,
	runTasks []corev1alpha1.Task,
	runID string,
) (*reviewTaskBudgetSnapshot, error) {
	var all corev1alpha1.TaskList
	if err := r.List(ctx, &all, client.MatchingLabels{labels.LabelSecurityStage: security.StageReview}); err != nil {
		return nil, err
	}
	now := time.Now()
	settled := make(map[types.NamespacedName]bool, len(all.Items))
	activeOnPool := make(map[types.NamespacedName]int)
	unassignedActiveByAgent := make(map[reviewAgentScopeKey]int)
	shared := 0
	for i := range all.Items {
		task := &all.Items[i]
		poolName := ""
		if task.Status.Execution != nil {
			poolName = strings.TrimSpace(task.Status.Execution.RuntimePoolName)
		}
		named := poolName != ""
		active := task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase)
		taskKey := client.ObjectKeyFromObject(task)
		settled[taskKey] = named || !active
		if !active {
			continue
		}
		shared++
		if named {
			activeOnPool[types.NamespacedName{Namespace: task.Namespace, Name: poolName}]++
		} else if task.Spec.AgentRef != nil && !r.reviewTaskLedger().hasPoolReservation(taskKey, now) {
			scope := reviewAgentScopeKey{
				taskNamespace: task.Namespace,
				agent:         agentRefKey(task.Namespace, *task.Spec.AgentRef),
			}
			unassignedActiveByAgent[scope]++
		}
	}
	pending := r.reviewTaskLedger().snapshotPending(settled, now)
	shared += pending.unlisted
	for scope, count := range pending.unassignedByAgent {
		unassignedActiveByAgent[scope] += count
	}
	dispatch := r.ACPDispatchMaxConcurrentTasks
	if dispatch <= 0 {
		dispatch = DefaultACPDispatchWorkers
	}
	agentOutstanding := make(map[types.NamespacedName]int)
	for i := range runTasks {
		task := &runTasks[i]
		if scanTaskRunID(task) != runID || taskSecurityStage(task) != security.StageReview {
			continue
		}
		if task.Status.Phase != "" && !isActiveTaskPhase(task.Status.Phase) {
			continue
		}
		if task.Spec.AgentRef != nil {
			agentOutstanding[agentRefKey(task.Namespace, *task.Spec.AgentRef)]++
		}
	}
	return &reviewTaskBudgetSnapshot{
		runID:                   runID,
		runTasks:                runTasks,
		allReviewTasks:          all.Items,
		dispatch:                dispatch,
		perPlace:                maxOutstandingReviewTasks / DefaultACPDispatchWorkers,
		sharedActive:            shared,
		settled:                 settled,
		activeOnPool:            activeOnPool,
		pendingOnPool:           pending.byPool,
		unassignedActiveByAgent: unassignedActiveByAgent,
		pendingNamedByAgent:     pending.namedByAgent,
		pendingOnPoolByAgent:    pending.byAgentPool,
		agentPools:              make(map[types.NamespacedName]reviewPoolBudgetInfo),
		agentOutstandingInRun:   agentOutstanding,
		poolCreated:             make(map[types.NamespacedName]int),
		now:                     now,
	}, nil
}

func (s *reviewTaskBudgetSnapshot) budgetForAgent(
	ctx context.Context,
	r *RepositoryScanReconciler,
	defaultNamespace string,
	agentRef corev1alpha1.AgentReference,
) (int, types.NamespacedName) {
	key := agentRefKey(defaultNamespace, agentRef)
	info, ok := s.agentPools[key]
	if !ok {
		pool, prompts, lookupErr := r.reviewRuntimePoolForAgent(ctx, s.runTasks, s.allReviewTasks, s.runID, defaultNamespace, agentRef)
		info = reviewPoolBudgetInfo{pool: pool, prompts: prompts, lookupErr: lookupErr}
		s.agentPools[key] = info
	}
	if info.lookupErr {
		return 0, types.NamespacedName{}
	}
	window := r.reviewTaskWindowForPool(info.prompts)
	available := max(window-s.agentOutstandingInRun[key], 0)
	available = min(available, max(s.perPlace*s.dispatch-(s.sharedActive+s.sharedCreated), 0))
	scope := reviewAgentScopeKey{taskNamespace: defaultNamespace, agent: key}
	if info.prompts > 0 {
		otherPoolNamed := max(s.pendingNamedByAgent[scope]-s.pendingOnPoolByAgent[scope][info.pool], 0)
		onPool := s.activeOnPool[info.pool] + s.pendingOnPool[info.pool] + s.unassignedActiveByAgent[scope] + otherPoolNamed + s.poolCreated[info.pool]
		available = min(available, max(s.perPlace*info.prompts-onPool, 0))
	} else {
		unassigned := s.unassignedActiveByAgent[scope] + s.pendingNamedByAgent[scope] + s.unassignedCreatedByAgent[scope]
		available = min(available, max(window-unassigned, 0))
	}
	return available, info.pool
}

func (s *reviewTaskBudgetSnapshot) recordCreated(_ types.NamespacedName, defaultNamespace string, agentRef corev1alpha1.AgentReference, pool types.NamespacedName) {
	key := agentRefKey(defaultNamespace, agentRef)
	s.agentOutstandingInRun[key]++
	s.sharedCreated++
	if pool.Name != "" {
		s.poolCreated[pool]++
	} else {
		scope := reviewAgentScopeKey{taskNamespace: defaultNamespace, agent: key}
		if s.unassignedCreatedByAgent == nil {
			s.unassignedCreatedByAgent = make(map[reviewAgentScopeKey]int)
		}
		s.unassignedCreatedByAgent[scope]++
	}
}

func (r *RepositoryScanReconciler) reviewRuntimePool(ctx context.Context, tasks []corev1alpha1.Task, runID string) (types.NamespacedName, int) {
	if r.Client == nil {
		return types.NamespacedName{}, 0
	}
	for i := range tasks {
		task := &tasks[i]
		stage := taskSecurityStage(task)
		if scanTaskRunID(task) != runID || (stage != security.StageReview && stage != security.StageThreatModel) || task.Status.Execution == nil {
			continue
		}
		name := strings.TrimSpace(task.Status.Execution.RuntimePoolName)
		if name == "" {
			continue
		}
		key := types.NamespacedName{Namespace: task.Namespace, Name: name}
		pool := &corev1alpha1.RuntimePool{}
		if err := r.Get(ctx, key, pool); err != nil {
			if apierrors.IsNotFound(err) {
				continue
			}
			return types.NamespacedName{}, 0
		}
		if pool.Status.Capacity.MaxRunningPrompts > 0 {
			return key, int(pool.Status.Capacity.MaxRunningPrompts)
		}
		if pool.Spec.Capacity != nil && pool.Spec.Capacity.MaxRunningPrompts > 0 {
			return key, int(pool.Spec.Capacity.MaxRunningPrompts)
		}
		return types.NamespacedName{}, 0
	}
	return types.NamespacedName{}, 0
}

func (r *RepositoryScanReconciler) reviewTaskBudget(ctx context.Context, runTasks []corev1alpha1.Task, runID string) (int, error) {
	available := max(r.reviewTaskWindow(ctx, runTasks, runID)-outstandingReviewTasks(runTasks, runID), 0)
	var all corev1alpha1.TaskList
	if err := r.List(ctx, &all, client.MatchingLabels{labels.LabelSecurityStage: security.StageReview}); err != nil {
		return 0, err
	}
	pool, poolPrompts := r.reviewRuntimePool(ctx, runTasks, runID)
	shared, onPool := 0, 0
	settled := make(map[types.NamespacedName]bool, len(all.Items))
	for i := range all.Items {
		task := &all.Items[i]
		named := task.Status.Execution != nil && strings.TrimSpace(task.Status.Execution.RuntimePoolName) != ""
		active := task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase)
		settled[client.ObjectKeyFromObject(task)] = named || !active
		if !active {
			continue
		}
		shared++
		if poolPrompts > 0 && named && task.Namespace == pool.Namespace &&
			strings.TrimSpace(task.Status.Execution.RuntimePoolName) == pool.Name {
			onPool++
		}
	}
	unlisted, unqueuedOnPool := r.reviewTaskLedger().pending(settled, pool, time.Now())
	shared += unlisted
	if poolPrompts > 0 {
		onPool += unqueuedOnPool
	}
	dispatch := r.ACPDispatchMaxConcurrentTasks
	if dispatch <= 0 {
		dispatch = DefaultACPDispatchWorkers
	}
	perPlace := maxOutstandingReviewTasks / DefaultACPDispatchWorkers
	available = min(available, max(perPlace*dispatch-shared, 0))
	if poolPrompts > 0 {
		available = min(available, max(perPlace*poolPrompts-onPool, 0))
	}
	return available, nil
}

func (r *RepositoryScanReconciler) reviewTaskLedger() *createdTasks {
	if r.createdReviewTasks == nil {
		r.createdReviewTasks = &createdTasks{}
	}
	return r.createdReviewTasks
}

const createdTaskCacheGrace = time.Minute

type createdTasks struct {
	mu      sync.Mutex
	created map[types.NamespacedName]createdTask
}

type createdTask struct {
	at    time.Time
	pool  types.NamespacedName
	scope reviewAgentScopeKey
}

func (c *createdTasks) record(key, pool types.NamespacedName, now time.Time) {
	c.recordForAgent(key, pool, reviewAgentScopeKey{}, now)
}

func (c *createdTasks) recordForAgent(key, pool types.NamespacedName, scope reviewAgentScopeKey, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.created == nil {
		c.created = map[types.NamespacedName]createdTask{}
	}
	c.created[key] = createdTask{at: now, pool: pool, scope: scope}
}

type createdPendingSnapshot struct {
	unlisted          int
	byPool            map[types.NamespacedName]int
	unassignedByAgent map[reviewAgentScopeKey]int
	namedByAgent      map[reviewAgentScopeKey]int
	byAgentPool       map[reviewAgentScopeKey]map[types.NamespacedName]int
}

func (c *createdTasks) pending(settled map[types.NamespacedName]bool, pool types.NamespacedName, now time.Time) (int, int) {
	snap := c.snapshotPending(settled, now)
	if pool.Name == "" {
		return snap.unlisted, 0
	}
	return snap.unlisted, snap.byPool[pool]
}

func (c *createdTasks) hasPoolReservation(key types.NamespacedName, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	task, ok := c.created[key]
	if !ok || now.Sub(task.at) > createdTaskCacheGrace {
		return false
	}
	return task.pool.Name != ""
}

func (c *createdTasks) snapshotPending(settled map[types.NamespacedName]bool, now time.Time) createdPendingSnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := createdPendingSnapshot{
		byPool:            make(map[types.NamespacedName]int),
		unassignedByAgent: make(map[reviewAgentScopeKey]int),
		namedByAgent:      make(map[reviewAgentScopeKey]int),
		byAgentPool:       make(map[reviewAgentScopeKey]map[types.NamespacedName]int),
	}
	for key, task := range c.created {
		done, listed := settled[key]
		if done || now.Sub(task.at) > createdTaskCacheGrace {
			delete(c.created, key)
			continue
		}
		hasScope := task.scope.taskNamespace != "" && task.scope.agent.Name != ""
		if !listed {
			snap.unlisted++
			if hasScope && task.pool.Name == "" {
				snap.unassignedByAgent[task.scope]++
			}
		}
		if task.pool.Name != "" {
			snap.byPool[task.pool]++
			if hasScope {
				snap.namedByAgent[task.scope]++
				if snap.byAgentPool[task.scope] == nil {
					snap.byAgentPool[task.scope] = make(map[types.NamespacedName]int)
				}
				snap.byAgentPool[task.scope][task.pool]++
			}
		}
	}
	return snap
}

func outstandingReviewTasks(tasks []corev1alpha1.Task, runID string) int {
	count := 0
	for i := range tasks {
		task := &tasks[i]
		if scanTaskRunID(task) == runID && taskSecurityStage(task) == security.StageReview &&
			(task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase)) {
			count++
		}
	}
	return count
}

func reviewSliceTaskExists(tasks []corev1alpha1.Task, runID, sliceID string) bool {
	for i := range tasks {
		task := &tasks[i]
		if scanTaskRunID(task) != runID || taskSecurityStage(task) != security.StageReview {
			continue
		}
		if strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID]) == sliceID {
			return true
		}
	}
	return false
}

func securityReviewAttempt(task *corev1alpha1.Task) (int, bool) {
	if task == nil {
		return 0, false
	}
	value := strings.TrimSpace(task.Annotations[labels.AnnotationSecurityReviewAttempt])
	switch value {
	case "":
		return securityReviewInitialAttempt, true
	case strconv.Itoa(securityReviewInitialAttempt):
		return securityReviewInitialAttempt, true
	case strconv.Itoa(securityReviewRetryAttempt):
		return securityReviewRetryAttempt, true
	default:
		return 0, false
	}
}

func terminalScannerPolicyLoadError(err error) bool {
	if err == nil {
		return false
	}
	var statusErr apierrors.APIStatus
	if errors.As(err, &statusErr) {
		switch statusErr.Status().Reason {
		case metav1.StatusReasonNotFound,
			metav1.StatusReasonInvalid,
			metav1.StatusReasonBadRequest,
			metav1.StatusReasonForbidden:
			return true
		default:
			return false
		}
	}
	message := err.Error()
	return containsAnyPolicyLoadError(message,
		"name is required",
		" is missing in ConfigMap ",
		"must be labeled or annotated",
		"policy exceeds ",
		"policy appears to contain a secret or token",
	)
}

func containsAnyPolicyLoadError(message string, needles ...string) bool {
	for _, needle := range needles {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

func (r *RepositoryScanReconciler) progressScanRunAfterMapper(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) (bool, error) {
	if strings.TrimSpace(run.ErrorMessage) != "" {
		if err := r.refreshScanRunStatus(ctx, scan, run, run.ID, true); err != nil {
			return false, err
		}
		return true, nil
	}

	var threatModel string
	if r.SecurityStore != nil {
		model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
		if err == nil {
			threatModel = model.Content
		} else if !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
	}

	reviewSlices, err := r.pendingReviewSlices(ctx, scan, run.ID)
	if err != nil {
		return false, err
	}
	if len(reviewSlices) > 0 {
		if err := r.createReviewTasks(ctx, scan, run, threatModel, reviewSlices); err != nil {
			return false, err
		}
		run.Summary = fmt.Sprintf("Threat model generated; %d deterministic review slices started", len(reviewSlices))
		run.Phase = scanRunPhaseRunning
		run.CompletedAt = nil
		run.ErrorMessage = ""
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return false, err
		}
		return true, nil
	}

	if run.Mode == scanModeIncremental && run.SliceCount > 0 && run.SkippedSliceCount == run.SliceCount {
		now := time.Now().UTC()
		run.Phase = scanRunPhaseSucceeded
		run.CompletedAt = &now
		run.ErrorMessage = ""
		if needsNoopScanSummary(run.Summary) {
			run.Summary = "Threat model generated; no changed files matched deterministic review slices"
		}
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return false, err
		}
		metrics.RecordSecurityScanRun(run.Mode, run.Phase)
		if err := r.updateNoopScanStatus(ctx, scan, run); err != nil {
			return false, err
		}
		return true, nil
	}

	now := time.Now().UTC()
	run.Phase = scanRunPhaseSucceeded
	run.CompletedAt = &now
	run.ErrorMessage = ""
	if needsNoopScanSummary(run.Summary) {
		run.Summary = "Threat model generated; no reviewable security slices found"
	}
	if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
		return false, err
	}
	metrics.RecordSecurityScanRun(run.Mode, run.Phase)
	if err := r.updateNoopScanStatus(ctx, scan, run); err != nil {
		return false, err
	}

	return true, nil
}

func (r *RepositoryScanReconciler) updateNoopScanStatus(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) error {
	counts, err := r.SecurityStore.GetFindingCounts(ctx, scan.Namespace, scan.Name)
	if err != nil {
		return err
	}

	var threatModelVersion int64
	if model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name); err == nil {
		threatModelVersion = model.Version
	}

	return r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
		s.Status.Phase = repositoryScanPhaseReady
		s.Status.LastScanID = run.ID
		s.Status.LastScanTaskName = run.TaskName
		s.Status.LastObservedHeadSHA = run.HeadCommit
		s.Status.LastProcessedCommit = run.HeadCommit
		s.Status.ThreatModelVersion = threatModelVersion
		s.Status.FindingCounts = corev1alpha1.FindingCountsStatus{
			Total:    counts.Total,
			Critical: counts.Critical,
			High:     counts.High,
			Medium:   counts.Medium,
			Low:      counts.Low,
		}
		if run.CompletedAt != nil {
			completedAt := &metav1.Time{Time: *run.CompletedAt}
			s.Status.LastScanAt = completedAt
			s.Status.LastSuccessfulScanAt = completedAt
		}
		meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionTrue, "ScanSucceeded", repositoryScanConditionMessage(run.Summary, "scan completed successfully")))
	})
}

func needsNoopScanSummary(summary string) bool {
	trimmed := strings.TrimSpace(summary)
	return trimmed == "" || trimmed == scanSummaryThreatModelPending
}

func compareScanTasksForIngestion(a, b corev1alpha1.Task) int {
	if failedA, failedB := failedFirstReviewAttempt(&a), failedFirstReviewAttempt(&b); failedA != failedB {
		if failedA {
			return -1
		}
		return 1
	}
	if cmp := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); cmp != 0 {
		return cmp
	}
	return strings.Compare(a.Name, b.Name)
}

func orderedScanTasksForIngestion(tasks []corev1alpha1.Task) []corev1alpha1.Task {
	slices.SortFunc(tasks, compareScanTasksForIngestion)
	type occurrence struct{ run, finding string }
	latest := make(map[occurrence]*corev1alpha1.Task)
	superseded := make(map[string]bool)
	for i := range tasks {
		task := &tasks[i]
		if taskSecurityStage(task) != security.StageValidation || task.Status.Phase != corev1alpha1.TaskPhaseSucceeded {
			continue
		}
		id := occurrence{task.Labels[labels.LabelSecurityScanID], task.Labels[labels.LabelSecurityFindingID]}
		if id.run == "" || id.finding == "" {
			continue
		}
		if prior := latest[id]; prior != nil {
			priorAttempt, _ := securityValidationAttempt(prior)
			attempt, _ := securityValidationAttempt(task)
			if prior.CreationTimestamp.Equal(&task.CreationTimestamp) && priorAttempt > attempt {
				task, prior = prior, task
			}
			superseded[prior.Name] = true
		}
		latest[id] = task
	}
	if len(superseded) == 0 {
		return tasks
	}
	return slices.DeleteFunc(tasks, func(task corev1alpha1.Task) bool { return superseded[task.Name] })
}

func failedFirstReviewAttempt(task *corev1alpha1.Task) bool {
	attempt, ok := securityReviewAttempt(task)
	return ok && attempt == securityReviewInitialAttempt &&
		task.Status.Phase == corev1alpha1.TaskPhaseFailed && taskSecurityStage(task) == security.StageReview
}

func (r *RepositoryScanReconciler) ingestFindingActionTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan) error {
	if r.SecurityStore == nil {
		return nil
	}

	tasks, err := r.listCurrentScanTasks(ctx, scan, "")
	if err != nil {
		return err
	}

	tasks.Items = orderedScanTasksForIngestion(tasks.Items)

	for i := range tasks.Items {
		task := &tasks.Items[i]
		stage := taskSecurityStage(task)
		if !task.Status.Phase.IsTerminal() || task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
			continue
		}
		if stage == security.StagePatch {
			if err := r.ingestPatchTask(ctx, scan, task); err != nil {
				return err
			}
			continue
		}
		if stage == security.StageValidation {
			if err := r.ingestValidationTask(ctx, scan, task); err != nil {
				return err
			}
		}
	}

	return nil
}

func (r *RepositoryScanReconciler) ingestOwnedTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan) error {
	if r.SecurityStore == nil {
		return nil
	}

	tasks, err := r.listCurrentScanTasks(ctx, scan, "")
	if err != nil {
		return err
	}
	liveValidationTasks := make(map[types.UID]struct{}, len(tasks.Items))
	for i := range tasks.Items {
		if taskSecurityStage(&tasks.Items[i]) == security.StageValidation {
			liveValidationTasks[tasks.Items[i].UID] = struct{}{}
		}
	}
	r.validationRejectionLog().retainScanTasks(client.ObjectKeyFromObject(scan), liveValidationTasks)

	tasks.Items = orderedScanTasksForIngestion(tasks.Items)

	latestScanRunID := latestOwnedScanPipelineRunID(tasks.Items)
	refreshLatestScanRun := false

	for i := range tasks.Items {
		task := &tasks.Items[i]
		stage := taskSecurityStage(task)
		if !task.Status.Phase.IsTerminal() {
			continue
		}
		if task.Status.Phase == corev1alpha1.TaskPhaseCancelled && !isScanPipelineStage(stage) && stage != security.StageValidation {
			continue
		}
		if stage == security.StagePatchVerify || stage == security.StagePoCVerify || stage == security.StageDependencyResolve {
			continue
		}
		if stage == security.StagePatch {
			if err := r.ingestPatchTask(ctx, scan, task); err != nil {
				return err
			}
			continue
		}
		if stage == security.StageValidation {
			if err := r.ingestValidationTask(ctx, scan, task); err != nil {
				return err
			}
			continue
		}

		if !isScanPipelineStage(stage) {
			continue
		}
		if latestScanRunID != "" && scanTaskRunID(task) == latestScanRunID {
			refreshLatestScanRun = true
		}
		if err := r.ingestScanTask(ctx, scan, task); err != nil {
			return err
		}
	}

	if refreshLatestScanRun {
		run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, latestScanRunID)
		if err != nil {
			return err
		}
		return r.refreshScanRunStatus(ctx, scan, run, latestScanRunID, true)
	}

	return nil
}

func taskPhaseToSecurityPhase(phase corev1alpha1.TaskPhase) string {
	if phase == corev1alpha1.TaskPhaseSucceeded {
		return scanRunPhaseSucceeded
	}
	if phase == corev1alpha1.TaskPhaseFailed {
		return scanRunPhaseFailed
	}
	if phase == corev1alpha1.TaskPhaseRunning {
		return scanRunPhaseRunning
	}
	return scanRunPhasePending
}

func (r *RepositoryScanReconciler) persistThreatModelIfChanged(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	scanID string,
	scanStartedAt time.Time,
	content string,
) (bool, error) {
	if r.SecurityStore == nil {
		return false, nil
	}

	content = strings.TrimSpace(content)
	if content == "" {
		return false, nil
	}

	latest, latestErr := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	if latestErr != nil && !errors.Is(latestErr, store.ErrNotFound) {
		return false, latestErr
	}
	if latestErr == nil {
		if strings.TrimSpace(latest.Content) == content {
			return false, nil
		}
		if latest.GeneratedByScan != scanID && !scanStartedAt.IsZero() {
			if latest.Source == "reflected" && strings.TrimSpace(latest.GeneratedByScan) != "" {
				if genRun, runErr := r.SecurityStore.GetScanRun(ctx, scan.Namespace, latest.GeneratedByScan); runErr == nil && genRun != nil && !genRun.StartedAt.IsZero() {
					if scanStartedAt.Before(genRun.StartedAt) {
						return false, nil
					}
				} else if scanStartedAt.Before(latest.UpdatedAt) {
					return false, nil
				}
			} else if scanStartedAt.Before(latest.UpdatedAt) {
				return false, nil
			}
		}
	}

	model := &store.ThreatModel{
		Namespace:       scan.Namespace,
		RepositoryScan:  scan.Name,
		Content:         content,
		Source:          "generated",
		GeneratedByScan: scanID,
	}
	if err := r.SecurityStore.SaveThreatModel(ctx, model); err != nil {
		return false, err
	}

	return true, nil
}

func (r *RepositoryScanReconciler) getArtifactWithRetry(ctx context.Context, namespace, taskName, filename string) ([]byte, error) {
	var lastErr error
	for range 5 {
		data, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: namespace, TaskName: taskName}, Filename: filename})
		if err == nil {
			return data, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	return nil, lastErr
}

func (r *RepositoryScanReconciler) loadReviewSlicesArtifact(ctx context.Context, task *corev1alpha1.Task) (*security.ReviewSlicesArtifact, string, error) {
	if r.ArtifactStore == nil {
		return nil, "", nil
	}

	data, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: security.ArtifactSlices})
	switch {
	case err == nil:
		if len(strings.TrimSpace(string(data))) == 0 {
			return nil, fmt.Sprintf("%s is empty", security.ArtifactSlices), nil
		}
		artifact, err := security.ParseReviewSlicesArtifact(data)
		if err != nil {
			return nil, fmt.Sprintf("%s is invalid: %v", security.ArtifactSlices, err), nil
		}
		return artifact, "", nil
	case errors.Is(err, store.ErrNotFound):
		return nil, fmt.Sprintf("%s is missing", security.ArtifactSlices), nil
	default:
		return nil, "", err
	}
}

func (r *RepositoryScanReconciler) collectDismissedFeedbackForRun(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
) (string, error) {
	if r.SecurityStore == nil || scan == nil || run == nil {
		return "", nil
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		targetScan = scan
	}
	target := trustedFindingsRepository(targetScan, run)
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	targetKeysByRun := make(map[string]findingRunTargetKey)
	var dismissed []store.Finding
	for _, state := range []string{"false_positive", "wont_fix", "dismissed", "suppressed"} {
		cursor := ""
		for len(dismissed) < 12 {
			page, next, listErr := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
				Namespace:      scan.Namespace,
				RepositoryScan: scan.Name,
				State:          state,
				Limit:          50,
				Cursor:         cursor,
			})
			if listErr != nil {
				return "", listErr
			}
			for i := range page {
				candidate := page[i]
				matched, matchErr := r.findingTargetKeyMatches(ctx, targetScan, target, targetKey, &candidate, targetKeysByRun)
				if matchErr != nil {
					return "", matchErr
				}
				if !matched {
					continue
				}
				dismissed = append(dismissed, candidate)
				if len(dismissed) >= 12 {
					break
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if len(dismissed) >= 12 {
			break
		}
	}
	return security.BuildDismissedFindingsFeedback(dismissed), nil
}

func (r *RepositoryScanReconciler) loadMapperReviewContext(
	ctx context.Context,
	task *corev1alpha1.Task,
	sliceID string,
	dismissedFeedback string,
	fullSliceRecovery bool,
) (string, string, string, error) {
	if r.ArtifactStore == nil {
		return "", "", repositoryScanArtifactStoreNotConfigured, nil
	}
	artifactName := security.ReviewContextArtifactName(sliceID)
	data, err := r.getArtifactWithRetry(ctx, task.Namespace, task.Name, artifactName)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		return "", "", fmt.Sprintf("%s is missing from mapper task", artifactName), nil
	default:
		return "", "", "", err
	}
	manifest, _, err := security.ParseTrustedReviewContextManifest(data)
	if err != nil {
		return "", "", fmt.Sprintf("%s is invalid: %v", artifactName, err), nil
	}
	if strings.TrimSpace(manifest.SliceID) != strings.TrimSpace(sliceID) {
		return "", "", fmt.Sprintf("%s sliceId does not match mapper slice", artifactName), nil
	}
	if fullSliceRecovery {
		security.StripReviewContextChangedCodeFocus(manifest)
	}
	manifest.DismissedFeedback = dismissedFeedback
	canonical, err := security.MarshalReviewContext(*manifest)
	if err != nil {
		return "", "", "", err
	}
	bounded, digest, err := security.ParseTrustedReviewContextManifest(canonical)
	if err != nil {
		return "", "", fmt.Sprintf("%s is invalid after feedback: %v", artifactName, err), nil
	}
	canonical, err = json.Marshal(bounded)
	if err != nil {
		return "", "", "", err
	}
	return string(canonical), digest, "", nil
}

func (r *RepositoryScanReconciler) getScanRunForTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task) (*store.ScanRun, error) {
	run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, scanTaskRunID(task))
	if err != nil {
		return nil, err
	}
	if err := r.validateScanRunIngestionIdentity(ctx, scan, run); err != nil {
		return nil, r.cancelScanRunAfterIdentityConflict(ctx, scan, run, err)
	}
	return run, nil
}

func conciseTaskMessage(message, fallback string) string {
	for line := range strings.SplitSeq(message, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		return truncateUTF8(line, 512)
	}
	return fallback
}

func (r *RepositoryScanReconciler) pipelineTaskSummary(ctx context.Context, task *corev1alpha1.Task, fallback string) string {
	if task.Status.Message != "" {
		return conciseTaskMessage(task.Status.Message, fallback)
	}
	if r.ResultStore != nil && task.Status.ResultRef != nil && task.Status.ResultRef.Available {
		if result, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name); err == nil {
			return conciseTaskMessage(string(result), fallback)
		}
	}
	return fallback
}

func (r *RepositoryScanReconciler) pipelineTaskFailureSummary(ctx context.Context, task *corev1alpha1.Task) string {
	stage := "scan"
	switch taskSecurityStage(task) {
	case security.StageThreatModel:
		stage = "threat model"
	case security.StageMapper:
		stage = "mapper"
	case security.StageReview:
		stage = repositoryMonitorCommandIntentReview
	}
	outcome := "failed"
	if task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		outcome = "cancelled"
	}
	return r.pipelineTaskSummary(ctx, task, fmt.Sprintf("%s stage %s", stage, outcome))
}

func (r *RepositoryScanReconciler) loadAgentTaskResult(ctx context.Context, task *corev1alpha1.Task) ([]byte, string, error) {
	if r.ResultStore == nil {
		return nil, "result store is not configured", nil
	}
	if task == nil || task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return nil, "terminal task result is not available", nil
	}
	result, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	switch {
	case err == nil:
		return result, "", nil
	case errors.Is(err, store.ErrNotFound):
		return nil, "terminal task result was not found", nil
	default:
		return nil, "", err
	}
}

func pipelineTaskDisplayName(task *corev1alpha1.Task) string {
	stage := taskSecurityStage(task)
	if stage == security.StageReview {
		if sliceID := strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID]); sliceID != "" {
			return fmt.Sprintf("review:%s", sliceID)
		}
	}
	return stage
}

type scanRunProgress struct {
	hasActive           bool
	hasThreatModelReady bool
	hasMapper           bool
	hasMapperReady      bool
	hasReview           bool
	reviewCount         int
	reviewSucceeded     int
	reviewUnreviewable  int
	failedStages        []string
	failureMessage      string
	latestCompletion    *time.Time
}

func recordScanProgressFailure(progress *scanRunProgress, task *corev1alpha1.Task, message string) {
	progress.failedStages = append(progress.failedStages, pipelineTaskDisplayName(task))
	if progress.failureMessage == "" {
		progress.failureMessage = message
	}
}

func (r *RepositoryScanReconciler) collectScanRunProgress(
	ctx context.Context,
	tasks []corev1alpha1.Task,
) scanRunProgress {
	progress := scanRunProgress{}
	reviewTasks := map[string]*corev1alpha1.Task{}
	for i := range tasks {
		task := &tasks[i]
		stage := taskSecurityStage(task)
		if !isScanPipelineStage(stage) {
			continue
		}
		if stage == security.StageReview {
			key := strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID])
			if key == "" {
				key = task.Name
			}
			key = scanTaskRunID(task) + "\x00" + key
			if current := reviewTasks[key]; current == nil || newerSecurityReviewAttempt(task, current) {
				reviewTasks[key] = task
			}
			continue
		}
		recordScanTaskTiming(&progress, task)
		switch stage {
		case security.StageThreatModel:
			if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
				progress.hasThreatModelReady = true
			}
			if isFailedScanTaskPhase(task.Status.Phase) {
				recordScanProgressFailure(&progress, task, r.pipelineTaskFailureSummary(ctx, task))
			}
		case security.StageMapper:
			progress.hasMapper = true
			if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
				progress.hasMapperReady = true
			}
			if isFailedScanTaskPhase(task.Status.Phase) {
				recordScanProgressFailure(&progress, task, r.pipelineTaskFailureSummary(ctx, task))
			}
		}
	}

	reviewKeys := make([]string, 0, len(reviewTasks))
	for key := range reviewTasks {
		reviewKeys = append(reviewKeys, key)
	}
	sort.Strings(reviewKeys)
	for _, key := range reviewKeys {
		task := reviewTasks[key]
		if task.Status.Phase == corev1alpha1.TaskPhaseFailed {
			retryTask, err := r.uncachedReviewRetry(ctx, task)
			switch {
			case err != nil:
				log.FromContext(ctx).Error(err, "Read review retry Task", "task", task.Name)
				progress.hasActive = true
			case retryTask != nil:
				task = retryTask
			}
		}
		progress.hasReview = true
		progress.reviewCount++
		recordScanTaskTiming(&progress, task)
		if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
			progress.reviewSucceeded++
		}
		if unreviewableAfterRetry(task) {
			progress.reviewUnreviewable++
			continue
		}
		if isFailedScanTaskPhase(task.Status.Phase) {
			recordScanProgressFailure(&progress, task, r.pipelineTaskFailureSummary(ctx, task))
		}
	}
	return progress
}

func unreviewableAfterRetry(task *corev1alpha1.Task) bool {
	attempt, ok := securityReviewAttempt(task)
	return ok && attempt == securityReviewRetryAttempt && task.Status.Phase == corev1alpha1.TaskPhaseFailed &&
		taskSecurityStage(task) == security.StageReview
}

func (r *RepositoryScanReconciler) uncachedReviewRetry(ctx context.Context, task *corev1alpha1.Task) (*corev1alpha1.Task, error) {
	attempt, ok := securityReviewAttempt(task)
	sliceID := strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID])
	owner := metav1.GetControllerOf(task)
	if !ok || attempt != securityReviewInitialAttempt || sliceID == "" || owner == nil || owner.Kind != repositoryScanResourceKind {
		return nil, nil
	}
	name := security.ScanStageRetryTaskName(owner.Name, scanTaskRunID(task), security.StageReview, sliceID, securityReviewRetryAttempt)
	reader := uncachedReader(r.APIReader, r.Client)
	if reader == nil {
		return nil, nil
	}
	retryTask := &corev1alpha1.Task{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: name}, retryTask); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if retryAttempt, ok := securityReviewAttempt(retryTask); !ok || retryAttempt != securityReviewRetryAttempt || scanTaskRunID(retryTask) != scanTaskRunID(task) {
		return nil, nil
	}
	return retryTask, nil
}

func failScanRunWithoutReviews(run *store.ScanRun, progress scanRunProgress) {
	if run.Phase != scanRunPhaseSucceeded || !progress.hasReview || progress.reviewSucceeded > 0 || progress.reviewUnreviewable == 0 {
		return
	}
	run.Phase = scanRunPhaseFailed
	run.ErrorMessage = "no review slice could be reviewed after a retry"
	run.Summary = run.ErrorMessage
	stampFailedScanRunCompletion(run)
}

func recordScanTaskTiming(progress *scanRunProgress, task *corev1alpha1.Task) {
	if progress == nil || task == nil {
		return
	}
	if task.Status.Phase == "" || isActiveTaskPhase(task.Status.Phase) {
		progress.hasActive = true
	}
	if task.Status.CompletionTime != nil {
		completed := task.Status.CompletionTime.Time
		if progress.latestCompletion == nil || completed.After(*progress.latestCompletion) {
			progress.latestCompletion = &completed
		}
	}
}

func newerSecurityReviewAttempt(candidate, current *corev1alpha1.Task) bool {
	candidateAttempt, candidateValid := securityReviewAttempt(candidate)
	currentAttempt, currentValid := securityReviewAttempt(current)
	switch {
	case candidateValid != currentValid:
		return candidateValid
	case candidateAttempt != currentAttempt:
		return candidateAttempt > currentAttempt
	case candidate.CreationTimestamp.Time.Equal(current.CreationTimestamp.Time):
		return candidate.Name > current.Name
	default:
		return candidate.CreationTimestamp.After(current.CreationTimestamp.Time)
	}
}

func applyScanRunProgress(run *store.ScanRun, progress scanRunProgress) {
	if run.ErrorMessage != "" {
		run.Phase = scanRunPhaseFailed
		run.Summary = run.ErrorMessage
		if run.CompletedAt == nil && progress.latestCompletion != nil {
			completed := *progress.latestCompletion
			run.CompletedAt = &completed
		}
		return
	}
	if progress.hasActive {
		run.Phase = scanRunPhaseRunning
		run.CompletedAt = nil
		if run.Summary == "" {
			if progress.hasThreatModelReady {
				run.Summary = scanSummaryThreatModelPending
			} else {
				run.Summary = scanSummaryRunning
			}
		}
		return
	}

	if progress.failureMessage != "" || run.ErrorMessage != "" || len(progress.failedStages) > 0 {
		run.Phase = scanRunPhaseFailed
		if progress.latestCompletion != nil {
			run.CompletedAt = progress.latestCompletion
		}
		if progress.failureMessage != "" {
			run.ErrorMessage = progress.failureMessage
		} else if run.ErrorMessage == "" {
			run.ErrorMessage = fmt.Sprintf(
				"scan failed in stages: %s",
				strings.Join(progress.failedStages, ", "),
			)
		}
		run.Summary = run.ErrorMessage
		return
	}

	if progress.hasThreatModelReady && !progress.hasReview {
		if progress.hasMapper && !progress.hasMapperReady {
			run.Phase = scanRunPhaseRunning
			run.CompletedAt = nil
			run.ErrorMessage = ""
			run.Summary = "Threat model generated; deterministic mapper pending"
			return
		}
		run.Phase = scanRunPhaseRunning
		run.CompletedAt = nil
		run.ErrorMessage = ""
		if !progress.hasMapper {
			run.Summary = scanSummaryThreatModelPending
		}
		return
	}

	if progress.hasThreatModelReady && progress.hasReview {
		summary := fmt.Sprintf(
			"Threat model generated and %d/%d review slices completed successfully",
			progress.reviewSucceeded,
			progress.reviewCount,
		)
		if progress.reviewUnreviewable > 0 {
			summary += fmt.Sprintf("; %d could not be reviewed after a retry", progress.reviewUnreviewable)
		}
		if existingLimitations := extractSummaryLimitationsSuffix(run.Summary); existingLimitations != "" {
			summary += existingLimitations
		}
		if progress.reviewSucceeded+progress.reviewUnreviewable < progress.reviewCount {
			run.Phase = scanRunPhaseRunning
			run.CompletedAt = nil
			run.ErrorMessage = ""
			run.Summary = summary
			return
		}
		if progress.latestCompletion != nil {
			run.CompletedAt = progress.latestCompletion
		}
		run.Phase = scanRunPhaseSucceeded
		run.ErrorMessage = ""
		run.Summary = summary
		return
	}

	run.Phase = scanRunPhaseSucceeded
	run.ErrorMessage = ""
	if progress.latestCompletion != nil {
		run.CompletedAt = progress.latestCompletion
	}
	run.Summary = "Threat model generated successfully"
}

func stampFailedScanRunCompletion(run *store.ScanRun) {
	if run.Phase == scanRunPhaseFailed && run.CompletedAt == nil {
		now := time.Now().UTC()
		run.CompletedAt = &now
	}
}

func (r *RepositoryScanReconciler) refreshScanRunStatus(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	scanID string,
	updateStatus bool,
) error {
	if !security.ScanRunMatchesRepositoryScan(run, scan) {
		return nil
	}
	if terminalScanRunPhase(run.Phase) {
		if updateStatus && r.Client != nil {
			return r.publishScanRunStatus(ctx, scan, run)
		}
		return nil
	}
	if r.Client == nil {
		if run.ErrorMessage != "" {
			run.Phase = scanRunPhaseFailed
			run.Summary = run.ErrorMessage
			stampFailedScanRunCompletion(run)
		} else if run.Phase == "" {
			run.Phase = scanRunPhaseRunning
		}
		if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
			return err
		}
		return nil
	}

	tasks, err := r.listCurrentScanTasks(ctx, scan, scanID)
	if err != nil {
		return err
	}
	slices.SortFunc(tasks.Items, func(a, b corev1alpha1.Task) int {
		if cmp := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.Name, b.Name)
	})

	previousPhase := run.Phase
	progress := r.collectScanRunProgress(ctx, tasks.Items)
	applyScanRunProgress(run, progress)
	stampFailedScanRunCompletion(run)
	if err := r.keepScanRunningForPendingReviewSlices(ctx, scan, run, progress); err != nil {
		return err
	}
	failScanRunWithoutReviews(run, progress)
	if previousPhase != scanRunPhaseSucceeded && run.Phase == scanRunPhaseSucceeded {
		if target, ok := frozenScanTargetFromTasks(scan, run, tasks.Items); ok {
			if err := r.resolveMergedFindingsNotObserved(ctx, scan, run, target); err != nil {
				return err
			}
		}
		if err := r.reflectOperationalNotesIntoThreatModel(ctx, scan, run); err != nil {
			return err
		}
	}

	if err := r.SecurityStore.UpdateScanRun(ctx, run); err != nil {
		return err
	}
	if !terminalScanRunPhase(previousPhase) && terminalScanRunPhase(run.Phase) {
		metrics.RecordSecurityScanRun(run.Mode, run.Phase)
	}
	if !updateStatus {
		return nil
	}

	return r.publishScanRunStatus(ctx, scan, run)
}

func (r *RepositoryScanReconciler) publishScanRunStatus(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) error {
	counts, err := r.SecurityStore.GetFindingCounts(ctx, scan.Namespace, scan.Name)
	if err != nil {
		return err
	}

	var threatModelVersion int64
	if model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name); err == nil {
		threatModelVersion = model.Version
	}

	return r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
		s.Status.LastScanID = run.ID
		s.Status.LastScanTaskName = run.TaskName
		s.Status.LastObservedHeadSHA = run.HeadCommit
		s.Status.ThreatModelVersion = threatModelVersion
		s.Status.FindingCounts = corev1alpha1.FindingCountsStatus{
			Total:    counts.Total,
			Critical: counts.Critical,
			High:     counts.High,
			Medium:   counts.Medium,
			Low:      counts.Low,
		}

		switch run.Phase {
		case scanRunPhaseRunning, scanRunPhasePending:
			s.Status.Phase = repositoryScanPhaseScanning
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "Scanning", repositoryScanConditionMessage(run.Summary, scanSummaryRunning)))
		case scanRunPhaseSucceeded:
			s.Status.Phase = repositoryScanPhaseReady
			s.Status.LastProcessedCommit = run.HeadCommit
			if run.CompletedAt != nil {
				t := &metav1.Time{Time: *run.CompletedAt}
				s.Status.LastScanAt = t
				s.Status.LastSuccessfulScanAt = t
			}
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionTrue, "ScanSucceeded", repositoryScanConditionMessage(run.Summary, "scan completed successfully")))
		default:
			s.Status.Phase = repositoryScanPhaseError
			if run.CompletedAt != nil {
				s.Status.LastScanAt = &metav1.Time{Time: *run.CompletedAt}
			}
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, "ScanFailed", repositoryScanConditionMessage(run.Summary, "scan failed")))
		}
	})
}

func (r *RepositoryScanReconciler) keepScanRunningForPendingReviewSlices(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	progress scanRunProgress,
) error {
	if r.SecurityStore == nil || run == nil || run.Phase != scanRunPhaseSucceeded {
		return nil
	}
	if !progress.hasReview {
		return nil
	}
	reviewSlices, err := r.pendingReviewSlices(ctx, scan, run.ID)
	if err != nil {
		return err
	}
	pending := max(len(reviewSlices), progress.reviewCount-progress.reviewUnreviewable-run.ReviewedSliceCount)
	if pending == 0 {
		return nil
	}
	run.Phase = scanRunPhaseRunning
	run.CompletedAt = nil
	run.ErrorMessage = ""
	run.Summary = fmt.Sprintf("Threat model generated; %d review slices remain pending", pending)
	return nil
}

func (r *RepositoryScanReconciler) shouldAutoValidateFinding(scan *corev1alpha1.RepositoryScan, finding *store.Finding, createdForRun int) bool {
	if finding == nil {
		return false
	}
	minSeverity := security.EffectiveValidationMinSeverity(scan)
	minConfidence := security.EffectiveValidationMinConfidence(scan)
	mode := security.EffectiveValidationMode(scan)
	if mode == validationModeFull {
		if scan.Spec.ValidationMinSeverity == "" {
			minSeverity = validationThresholdLow
		}
		if scan.Spec.ValidationMinConfidence == "" {
			minConfidence = validationThresholdLow
		}
	}
	severityOK := security.SeverityMeetsMinimum(finding.Severity, minSeverity)
	confidenceOK := security.ConfidenceMeetsMinimum(finding.Confidence, minConfidence)
	switch mode {
	case validationModeOff:
		return false
	case "full":
		return severityOK && confidenceOK
	default:
		limit := int(security.EffectiveValidationMaxFindingsPerRun(scan))
		if limit <= 0 || createdForRun >= limit {
			return false
		}
		return severityOK || confidenceOK
	}
}

func (r *RepositoryScanReconciler) validationTaskForFinding(ctx context.Context, scan *corev1alpha1.RepositoryScan, findingID, scanRunID string) (*corev1alpha1.Task, error) {
	if r.Client == nil {
		return nil, nil
	}
	selector := map[string]string{
		labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
		labels.LabelSecurityFindingID: findingID,
		labels.LabelSecurityStage:     security.StageValidation,
	}
	if scanRunID = strings.TrimSpace(scanRunID); scanRunID != "" {
		selector[labels.LabelSecurityScanID] = scanRunID
	}
	var tasks corev1alpha1.TaskList
	if err := r.List(ctx, &tasks,
		client.InNamespace(scan.Namespace),
		client.MatchingLabels(selector),
	); err != nil {
		return nil, err
	}
	var latest *corev1alpha1.Task
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if latest == nil || latest.CreationTimestamp.Before(&task.CreationTimestamp) {
			latest = task
		}
	}
	return latest, nil
}

func (r *RepositoryScanReconciler) ensureValidationTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, finding *store.Finding, existing *corev1alpha1.Task) error {
	attempt := securityValidationInitialAttempt
	if existing != nil {
		if existingAttempt, ok := securityValidationAttempt(existing); ok {
			attempt = existingAttempt
		}
	}
	return r.ensureValidationTaskAttempt(ctx, scan, finding, existing, attempt)
}

func (r *RepositoryScanReconciler) ensureValidationTaskAttempt(ctx context.Context, scan *corev1alpha1.RepositoryScan, finding *store.Finding, existing *corev1alpha1.Task, attempt int) error {
	if r.Client == nil {
		return nil
	}
	var run *store.ScanRun
	if r.SecurityStore != nil && strings.TrimSpace(finding.ScanRunID) != "" {
		var err error
		run, err = r.SecurityStore.GetScanRun(ctx, scan.Namespace, finding.ScanRunID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		if run != nil && activeScanRunPhase(run.Phase) && terminalScannerPolicyLoadError(err) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	if run != nil && activeScanRunPhase(run.Phase) {
		if err := ensureScanRunPolicyDigest(run, policy); err != nil {
			if errors.Is(err, errScannerPolicyDigestChanged) {
				return r.recordTerminalScanRunError(ctx, scan, run, err)
			}
			return err
		}
	}
	task, err := r.buildValidationTask(ctx, scan, run, finding, policy, attempt)
	if err != nil {
		return err
	}
	if existing != nil {
		task.Name = existing.Name
	} else {
		if err := r.Create(ctx, task); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			existing = &corev1alpha1.Task{}
			if err := r.Get(ctx, client.ObjectKeyFromObject(task), existing); err != nil {
				return err
			}
		}
	}
	if existing != nil && !matchingRepositoryScanTask(existing, task) {
		return fmt.Errorf("%w: validation Task does not match the recorded scan finding", store.ErrConflict)
	}

	finding.ValidationStatus = findingValidationStatusPending
	return r.SecurityStore.UpsertFinding(ctx, finding)
}

func (r *RepositoryScanReconciler) buildValidationTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	run *store.ScanRun,
	finding *store.Finding,
	policy security.ScannerPolicy,
	attempt int,
) (*corev1alpha1.Task, error) {
	timeout := metav1.Duration{Duration: 90 * time.Minute}
	priority := int32(725)
	taskName := security.AutoValidationTaskName(scan.Name, finding.ID, finding.ScanRunID)
	if attempt > securityValidationInitialAttempt {
		taskName = security.AutoValidationRetryTaskName(scan.Name, finding.ID, finding.ScanRunID, attempt)
	}
	resultBinding := security.AgentResultBinding{
		RepositoryScan: scan.Name,
		ScanID:         finding.ScanRunID,
		PolicyDigest:   policy.Digest,
	}
	pinnedCommit := strings.TrimSpace(finding.CommitSHA)
	if run != nil && strings.TrimSpace(run.HeadCommit) != "" {
		pinnedCommit = strings.TrimSpace(run.HeadCommit)
	}
	validationAgentRef := scan.Spec.AnalysisAgentRef
	if scan.Spec.ValidationAgentRef != nil && strings.TrimSpace(scan.Spec.ValidationAgentRef.Name) != "" {
		validationAgentRef = *scan.Spec.ValidationAgentRef
	}
	validationExecution := repositoryScanValidationExecution(scan)
	if validationExecution != nil {
		if err := r.validateSandboxWorkspaceValidationAgent(ctx, scan.Namespace, validationAgentRef); err != nil {
			if run != nil && activeScanRunPhase(run.Phase) {
				return nil, r.recordTerminalScanRunError(ctx, scan, run, err)
			}
			return nil, err
		}
	}
	validationPromptPolicy := r.validationPromptPolicyForFinding(ctx, scan, policy.PromptPolicy(), finding)
	prompt := security.BuildValidationResultPrompt(scan, finding, resultBinding, validationPromptPolicy)
	var annotations map[string]string
	if attempt > securityValidationInitialAttempt {
		prompt += securityValidationRetryPrompt
		annotations = map[string]string{
			labels.AnnotationSecurityValidationAttempt: strconv.Itoa(attempt),
		}
	}
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:        taskName,
			Namespace:   scan.Namespace,
			Annotations: annotations,
			Labels: map[string]string{
				labels.LabelManaged:           booleanTrueValue,
				labels.LabelCreatedBy:         repositorySecurityTaskCreator,
				labels.LabelSecurityTarget:    labels.SelectorValue(scan.Name),
				labels.LabelSecurityScanID:    finding.ScanRunID,
				labels.LabelSecurityMode:      security.StageValidation,
				labels.LabelSecurityStage:     security.StageValidation,
				labels.LabelSecurityFindingID: finding.ID,
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type:      corev1alpha1.TaskTypeAgent,
			AgentRef:  &validationAgentRef,
			Prompt:    prompt,
			Timeout:   &timeout,
			Priority:  &priority,
			Workspace: repositoryScanTaskWorkspaceAtCommit(scan, corev1alpha1.WorkspaceIntentRead, pinnedCommit),
			Execution: validationExecution,
		},
	}
	if err := controllerutil.SetControllerReference(scan, task, r.Scheme); err != nil {
		return nil, err
	}
	if err := agentruntimepolicy.ResolveAndMaterializeTaskRuntimeRefAllowedTools(ctx, r.agentRuntimePolicyReader(), task); err != nil {
		return nil, fmt.Errorf("resolve validation Task AgentRuntime policy: %w", err)
	}
	return task, nil
}

func (r *RepositoryScanReconciler) validateSandboxWorkspaceValidationAgent(
	ctx context.Context,
	defaultNamespace string,
	ref corev1alpha1.AgentReference,
) error {
	agentNS := strings.TrimSpace(ref.Namespace)
	if agentNS == "" {
		agentNS = defaultNamespace
	}
	agent := &corev1alpha1.Agent{}
	if err := r.agentRuntimePolicyReader().Get(ctx, types.NamespacedName{Namespace: agentNS, Name: strings.TrimSpace(ref.Name)}, agent); err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if agent.Spec.Runtime != nil && agent.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		return fmt.Errorf("spec.pocExecution.sandboxWorkspaceClassRef cannot be used with external runtimeRef on validation agent %q", agent.Name)
	}
	return nil
}

func (r *RepositoryScanReconciler) ensureActiveScanRunPolicyCurrent(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) error {
	if run == nil || !activeScanRunPhase(run.Phase) {
		return nil
	}
	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		if terminalScannerPolicyLoadError(err) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	if err := ensureScanRunPolicyDigest(run, policy); err != nil {
		if errors.Is(err, errScannerPolicyDigestChanged) {
			return r.recordTerminalScanRunError(ctx, scan, run, err)
		}
		return err
	}
	return nil
}

func mergeEvidenceRefs(existing []store.FindingEvidenceRef, refs ...store.FindingEvidenceRef) []store.FindingEvidenceRef {
	merged := append([]store.FindingEvidenceRef{}, existing...)
	seen := map[string]int{}
	for i, ref := range merged {
		seen[evidenceRefKey(ref)] = i
	}
	for _, ref := range refs {
		key := evidenceRefKey(ref)
		if i, ok := seen[key]; ok {
			if merged[i].Role == "" {
				merged[i].Role = ref.Role
			}
			continue
		}
		seen[key] = len(merged)
		merged = append(merged, ref)
	}
	return merged
}

func evidenceRefKey(ref store.FindingEvidenceRef) string {
	return strings.Join([]string{
		ref.Kind,
		ref.TaskName,
		ref.Name,
		ref.Label,
		ref.Path,
		fmt.Sprint(ref.StartLine),
		fmt.Sprint(ref.EndLine),
		ref.Symbol,
		ref.Quote,
	}, "|")
}

func (r *RepositoryScanReconciler) mergeExistingFinding(ctx context.Context, scan *corev1alpha1.RepositoryScan, finding *store.Finding) error {
	return r.mergeExistingFindingForTarget(ctx, scan, trustedFindingsRepository(scan, nil), finding)
}

func (r *RepositoryScanReconciler) mergeExistingFindingForTarget(ctx context.Context, scan *corev1alpha1.RepositoryScan, target security.FindingsV2Repository, finding *store.Finding) error {
	existing, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, finding.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	exactFindingID := finding.ID
	if errors.Is(err, store.ErrNotFound) {
		existing = nil
	} else if existing.DuplicateOf != "" {
		canonical, canonicalErr := r.SecurityStore.GetFinding(ctx, scan.Namespace, existing.DuplicateOf)
		if canonicalErr != nil {
			return canonicalErr
		}
		mergeFindingEvidenceAndRemediation(canonical, existing)
		existing = canonical
	}

	matchTarget := finding
	excludedIDs := []string(nil)
	if existing != nil {
		matchTargetCopy := *existing
		if strings.TrimSpace(finding.TargetKey) != "" {
			matchTargetCopy.TargetKey = finding.TargetKey
		}
		matchTarget = &matchTargetCopy
		excludedIDs = []string{exactFindingID, existing.ID}
	}
	matches, matchErr := r.semanticFindingMatches(ctx, scan, target, matchTarget, excludedIDs...)
	if matchErr != nil {
		return matchErr
	}
	if existing != nil {
		matches = append(matches, *existing)
	}
	if len(matches) == 0 {
		return nil
	}
	matches = compatibleFindingMatches(matches)
	existing = canonicalFinding(matches)
	for i := range matches {
		mergeFindingEvidenceAndRemediation(existing, &matches[i])
	}
	aliases := make([]string, 0, len(matches)-1)
	for i := range matches {
		candidate := &matches[i]
		if candidate.ID == existing.ID || candidate.DuplicateOf == existing.ID {
			continue
		}
		aliases = append(aliases, candidate.ID)
	}
	if len(aliases) > 0 {
		if err := r.SecurityStore.UpsertFinding(ctx, existing); err != nil {
			return err
		}
		for _, aliasID := range aliases {
			if err := r.SecurityStore.MarkFindingDuplicate(ctx, scan.Namespace, aliasID, existing.ID); err != nil {
				return err
			}
		}
	}

	finding.ID = existing.ID
	finding.Fingerprint = existing.Fingerprint
	finding.CreatedAt = existing.CreatedAt
	reopened := findingRemediationTerminalState(existing.State)
	if reopened {
		finding.State = findingStateOpen
	} else if existing.State != "" && existing.State != findingStateOpen {
		finding.State = existing.State
	}
	if findingUserFinalState(finding.State) {
		finding.DecisionAt = existing.DecisionAt
	} else {
		finding.DecisionAt = time.Time{}
	}
	if !reopened {
		if existing.PatchProposalID != "" {
			finding.PatchProposalID = existing.PatchProposalID
		}
		finding.PRNumber = existing.PRNumber
		finding.PRURL = existing.PRURL
	}
	finding.CreatedAt = existing.CreatedAt
	if len(existing.Evidence) > 0 {
		finding.Evidence = mergeEvidenceRefs(existing.Evidence, finding.Evidence...)
	}
	if !reopened {
		mergeFindingValidationState(finding, existing)
	}
	return nil
}

func (r *RepositoryScanReconciler) semanticFindingMatches(ctx context.Context, scan *corev1alpha1.RepositoryScan, target security.FindingsV2Repository, finding *store.Finding, excludedIDs ...string) ([]store.Finding, error) {
	if finding == nil || strings.TrimSpace(finding.FilePath) == "" || strings.TrimSpace(finding.Category) == "" {
		return nil, nil
	}
	excluded := make(map[string]struct{}, len(excludedIDs))
	for _, id := range excludedIDs {
		if id = strings.TrimSpace(id); id != "" {
			excluded[id] = struct{}{}
		}
	}
	matchesByID := map[string]store.Finding{}
	targetKey := strings.TrimSpace(finding.TargetKey)
	targetKeysByRun := map[string]findingRunTargetKey{}
	cursor := ""
	for {
		candidates, next, err := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
			Namespace:         scan.Namespace,
			RepositoryScan:    scan.Name,
			FilePath:          finding.FilePath,
			IncludeDuplicates: true,
			Limit:             200,
			Cursor:            cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range candidates {
			candidate := candidates[i]
			if _, skip := excluded[candidate.ID]; skip {
				continue
			}
			targetMatches, err := r.findingTargetKeyMatches(ctx, scan, target, targetKey, &candidate, targetKeysByRun)
			if err != nil {
				return nil, err
			}
			if !targetMatches {
				continue
			}
			if findingIdentityMatchScore(finding, &candidate) < 2 {
				continue
			}
			family := []store.Finding{candidate}
			seenAliases := map[string]struct{}{}
			for strings.TrimSpace(candidate.DuplicateOf) != "" {
				if _, seen := seenAliases[candidate.ID]; seen {
					return nil, fmt.Errorf("finding duplicate chain contains a cycle at %s", candidate.ID)
				}
				seenAliases[candidate.ID] = struct{}{}
				canonical, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, candidate.DuplicateOf)
				if err != nil {
					return nil, err
				}
				if canonical.RepositoryScan != scan.Name {
					return nil, fmt.Errorf("finding duplicate %s points outside repository scan %s", candidate.ID, scan.Name)
				}
				canonicalTargetMatches, err := r.findingTargetKeyMatches(ctx, scan, target, targetKey, canonical, targetKeysByRun)
				if err != nil {
					return nil, err
				}
				if !canonicalTargetMatches {
					targetMatches = false
					break
				}
				candidate = *canonical
				family = append(family, candidate)
			}
			if !targetMatches {
				continue
			}
			if findingIdentityMatchScore(finding, &candidate) < 2 {
				continue
			}
			for _, member := range family {
				if _, skip := excluded[member.ID]; skip {
					continue
				}
				matchesByID[member.ID] = member
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	matches := make([]store.Finding, 0, len(matchesByID))
	for _, match := range matchesByID {
		matches = append(matches, match)
	}
	slices.SortFunc(matches, func(a, b store.Finding) int {
		return strings.Compare(a.ID, b.ID)
	})
	return matches, nil
}

type findingRunTargetKey struct {
	key   string
	found bool
}

func (r *RepositoryScanReconciler) findingTargetKeyMatches(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	target security.FindingsV2Repository,
	targetKey string,
	candidate *store.Finding,
	targetKeysByRun map[string]findingRunTargetKey,
) (bool, error) {
	if candidate == nil {
		return false, nil
	}
	targetKey = strings.TrimSpace(targetKey)
	if targetKey == "" {
		return true, nil
	}
	if candidateTargetKey := strings.TrimSpace(candidate.TargetKey); candidateTargetKey != "" {
		return candidateTargetKey == targetKey, nil
	}
	if security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath) != targetKey {
		return false, nil
	}
	candidateTargetKey, found, err := r.findingRunTargetKey(ctx, scan, candidate, targetKeysByRun)
	if err != nil || !found {
		return false, err
	}
	return candidateTargetKey == targetKey, nil
}

func (r *RepositoryScanReconciler) findingRunTargetKey(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	finding *store.Finding,
	targetKeysByRun map[string]findingRunTargetKey,
) (string, bool, error) {
	if r.Client == nil || r.SecurityStore == nil || scan == nil || finding == nil {
		return "", false, nil
	}
	runID := strings.TrimSpace(finding.ScanRunID)
	if runID == "" {
		return "", false, nil
	}
	if cached, ok := targetKeysByRun[runID]; ok {
		return cached.key, cached.found, nil
	}
	cache := func(key string, found bool) (string, bool, error) {
		targetKeysByRun[runID] = findingRunTargetKey{key: key, found: found}
		return key, found, nil
	}
	run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, runID)
	if errors.Is(err, store.ErrNotFound) {
		return cache("", false)
	}
	if err != nil {
		return "", false, err
	}
	if run.RepositoryScan != scan.Name || strings.TrimSpace(run.TaskName) == "" {
		return cache("", false)
	}
	task := &corev1alpha1.Task{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: run.TaskName}, task); err != nil {
		if apierrors.IsNotFound(err) {
			return cache("", false)
		}
		return "", false, err
	}
	if scanTaskRunID(task) != run.ID || task.Labels[labels.LabelSecurityTarget] != labels.SelectorValue(scan.Name) || !isScanPipelineStage(taskSecurityStage(task)) {
		return cache("", false)
	}
	workspace := task.Spec.Workspace
	if workspace == nil || strings.TrimSpace(workspace.GitRepo) == "" {
		return cache("", false)
	}
	branch := strings.TrimSpace(workspace.Branch)
	if ref := strings.TrimSpace(workspace.Ref); ref != "" {
		branch = "ref:" + ref
	}
	if branch == "" {
		return cache("", false)
	}
	return cache(security.FindingV2TargetKey(workspace.GitRepo, branch, workspace.SubPath), true)
}

func canonicalFinding(matches []store.Finding) *store.Finding {
	canonical := &matches[0]
	for i := 1; i < len(matches); i++ {
		candidate := &matches[i]
		if candidate.DuplicateOf != "" {
			continue
		}
		if canonical.DuplicateOf != "" || candidate.CreatedAt.Before(canonical.CreatedAt) || (candidate.CreatedAt.Equal(canonical.CreatedAt) && candidate.ID < canonical.ID) {
			canonical = candidate
		}
	}
	return canonical
}

func compatibleFindingMatches(matches []store.Finding) []store.Finding {
	if len(matches) < 2 {
		return matches
	}
	canonical := canonicalFinding(matches)
	matchesByID := make(map[string]store.Finding, len(matches))
	for i := range matches {
		matchesByID[matches[i].ID] = matches[i]
	}
	compatibleCanonicalIDs := map[string]struct{}{canonical.ID: {}}
	for i := range matches {
		candidate := &matches[i]
		if candidate.DuplicateOf == "" && findingIdentityMatchScore(canonical, candidate) >= 2 {
			compatibleCanonicalIDs[candidate.ID] = struct{}{}
		}
	}
	compatible := make([]store.Finding, 0, len(matches))
	for i := range matches {
		canonicalID := matches[i].ID
		current := matches[i]
		for strings.TrimSpace(current.DuplicateOf) != "" {
			canonicalID = strings.TrimSpace(current.DuplicateOf)
			parent, ok := matchesByID[canonicalID]
			if !ok {
				break
			}
			current = parent
		}
		if _, ok := compatibleCanonicalIDs[canonicalID]; ok {
			compatible = append(compatible, matches[i])
		}
	}
	return compatible
}

func mergeFindingEvidenceAndRemediation(target, candidate *store.Finding) {
	if target == nil || candidate == nil || target.ID == candidate.ID {
		return
	}
	target.Evidence = mergeEvidenceRefs(target.Evidence, candidate.Evidence...)
	if candidate.DuplicateOf != "" {
		return
	}
	targetWorkflowRank := findingWorkflowStateRank(target.State)
	candidateWorkflowRank := findingWorkflowStateRank(candidate.State)
	terminalProjectionOntoActiveFinding := findingRemediationTerminalState(candidate.State) && targetWorkflowRank > 0
	if !terminalProjectionOntoActiveFinding && (target.PatchProposalID == "" || candidateWorkflowRank > targetWorkflowRank) {
		target.PatchProposalID = candidate.PatchProposalID
		target.PRNumber = candidate.PRNumber
		target.PRURL = candidate.PRURL
	}
	if findingUserFinalState(candidate.State) && (!findingUserFinalState(target.State) || candidate.DecisionAt.After(target.DecisionAt)) {
		target.State = candidate.State
		target.DecisionAt = candidate.DecisionAt
	}
	if findingWorkflowStateRank(candidate.State) > findingWorkflowStateRank(target.State) && !findingUserFinalState(target.State) {
		target.State = candidate.State
	}
	mergeFindingValidationState(target, candidate)
}

func findingRemediationTerminalState(state string) bool {
	switch strings.TrimSpace(state) {
	case findingStateFixed, findingStateResolved:
		return true
	default:
		return false
	}
}

func findingUserFinalState(state string) bool {
	switch strings.TrimSpace(state) {
	case "dismissed", "suppressed", "false_positive":
		return true
	default:
		return false
	}
}

func findingWorkflowStateRank(state string) int {
	switch strings.TrimSpace(state) {
	case findingStatePROpen:
		return 4
	case findingStatePatchReady:
		return 3
	case findingStatePatchPending:
		return 2
	case findingStateOpen:
		return 1
	default:
		return 0
	}
}

func findingIdentityMatchScore(left, right *store.Finding) int {
	if left == nil || right == nil || !findingCategoryMatches(left.Category, right.Category) || strings.TrimSpace(left.FilePath) == "" || left.FilePath != right.FilePath {
		return 0
	}
	if findingEvidenceRulesOutIdentity(left, right) {
		return 0
	}
	best := 0
	conflictingSymbols := false
	for _, leftRef := range left.Evidence {
		for _, rightRef := range right.Evidence {
			if leftRef.Path == "" || leftRef.Path != rightRef.Path {
				continue
			}
			leftSymbol, rightSymbol := normalizeFindingIdentityText(leftRef.Symbol), normalizeFindingIdentityText(rightRef.Symbol)
			sameSymbol := leftSymbol != "" && rightSymbol != "" && leftSymbol == rightSymbol
			if leftSymbol != "" && rightSymbol != "" && !sameSymbol {
				conflictingSymbols = true
				continue
			}
			if findingRangesOverlap(leftRef.StartLine, leftRef.EndLine, rightRef.StartLine, rightRef.EndLine) {
				if sameSymbol {
					best = max(best, 4)
				} else {
					best = max(best, 3)
				}
				continue
			}
			if leftRef.StartLine > 0 && rightRef.StartLine > 0 && absInt(leftRef.StartLine-rightRef.StartLine) <= 5 {
				if sameSymbol {
					best = max(best, 3)
				} else {
					best = max(best, 2)
				}
			}
		}
	}
	if best == 0 && !conflictingSymbols && left.Line > 0 && right.Line > 0 && absInt(left.Line-right.Line) <= 5 {
		best = 2
	}
	return best
}

func findingHasEnclosingPrimaryEvidence(finding *store.Finding) bool {
	if finding == nil || finding.Line <= 0 {
		return false
	}
	for i, ref := range finding.Evidence {
		if ref.Path != finding.FilePath || ref.StartLine <= 0 || ref.EndLine < ref.StartLine || finding.Line < ref.StartLine || finding.Line > ref.EndLine {
			continue
		}
		for j, nested := range finding.Evidence {
			if i == j || nested.Path != ref.Path || nested.StartLine <= 0 || nested.EndLine < nested.StartLine {
				continue
			}
			if ref.StartLine <= nested.StartLine && ref.EndLine >= nested.EndLine && (ref.StartLine < nested.StartLine || ref.EndLine > nested.EndLine) {
				return true
			}
		}
	}
	return false
}

func findingPrimaryEvidenceLocationsAgree(left, right *store.Finding) bool {
	leftRefs := findingPrimaryEvidenceRefs(left)
	rightRefs := findingPrimaryEvidenceRefs(right)
	if len(leftRefs) == 0 || len(rightRefs) == 0 {
		return left.Line <= 0 || right.Line <= 0 || absInt(left.Line-right.Line) <= 5
	}
	for _, leftRef := range leftRefs {
		for _, rightRef := range rightRefs {
			if leftRef.Path != rightRef.Path {
				continue
			}
			if findingRangesOverlap(leftRef.StartLine, leftRef.EndLine, rightRef.StartLine, rightRef.EndLine) || absInt(leftRef.StartLine-rightRef.StartLine) <= 5 {
				return true
			}
		}
	}
	return false
}

func findingEvidenceRulesOutIdentity(left, right *store.Finding) bool {
	return findingHasEnclosingPrimaryEvidence(left) || findingHasEnclosingPrimaryEvidence(right) ||
		!findingPrimaryEvidenceLocationsAgree(left, right) ||
		findingPrimaryEvidenceSymbolsConflict(left, right) ||
		findingSinkEvidenceConflicts(left, right)
}

func findingSinkEvidenceConflicts(left, right *store.Finding) bool {
	leftSinks, rightSinks := findingEvidenceWithRole(left, "sink"), findingEvidenceWithRole(right, "sink")
	if len(leftSinks) == 0 || len(rightSinks) == 0 {
		return false
	}
	for _, leftSink := range leftSinks {
		for _, rightSink := range rightSinks {
			if findingSinksAgree(leftSink, rightSink) {
				return false
			}
		}
	}
	return true
}

func findingSinksAgree(left, right store.FindingEvidenceRef) bool {
	if left.Path != right.Path {
		return false
	}
	if findingSinkSymbolsConflict(left.Symbol, right.Symbol) {
		return false
	}
	return left.StartLine <= 0 || right.StartLine <= 0 || findingRangeGap(left, right) <= 5
}

func findingSinkSymbolsConflict(left, right string) bool {
	left, right = findingSinkSymbolName(left), findingSinkSymbolName(right)
	if left == "" || right == "" || left == right {
		return false
	}
	return !strings.HasSuffix(left, "."+right) && !strings.HasSuffix(right, "."+left)
}

var findingSinkSymbolQualifiers = strings.NewReplacer("::", ".", "->", ".", "#", ".")

func findingSinkSymbolName(symbol string) string {
	symbol = strings.TrimSuffix(strings.TrimSpace(symbol), "()")
	return findingSinkSymbolQualifiers.Replace(symbol)
}

func findingRangeGap(left, right store.FindingEvidenceRef) int {
	leftEnd, rightEnd := max(left.StartLine, left.EndLine), max(right.StartLine, right.EndLine)
	return max(0, max(left.StartLine, right.StartLine)-min(leftEnd, rightEnd))
}

func findingPrimaryEvidenceSymbolsConflict(left, right *store.Finding) bool {
	leftSymbols := findingPrimaryEvidenceSymbols(left)
	rightSymbols := findingPrimaryEvidenceSymbols(right)
	if len(leftSymbols) == 0 || len(rightSymbols) == 0 {
		return false
	}
	for symbol := range leftSymbols {
		if _, ok := rightSymbols[symbol]; ok {
			return false
		}
	}
	return true
}

func findingPrimaryEvidenceSymbols(finding *store.Finding) map[string]struct{} {
	symbols := map[string]struct{}{}
	for _, ref := range findingPrimaryEvidenceRefs(finding) {
		if symbol := normalizeFindingIdentityText(ref.Symbol); symbol != "" {
			symbols[symbol] = struct{}{}
		}
	}
	return symbols
}

func findingPrimaryEvidenceRefs(finding *store.Finding) []store.FindingEvidenceRef {
	if finding == nil || finding.Line <= 0 {
		return nil
	}
	refs := make([]store.FindingEvidenceRef, 0, len(finding.Evidence))
	for _, ref := range finding.Evidence {
		if ref.Path != finding.FilePath || ref.StartLine <= 0 {
			continue
		}
		endLine := max(ref.StartLine, ref.EndLine)
		if finding.Line >= ref.StartLine && finding.Line <= endLine {
			refs = append(refs, ref)
		}
	}
	return refs
}

func findingCategoryMatches(left, right string) bool {
	leftTokens, rightTokens := findingIdentityTokens(left), findingIdentityTokens(right)
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return false
	}
	leftCWEs, rightCWEs := findingCategoryCWEIDs(leftTokens), findingCategoryCWEIDs(rightTokens)
	if len(leftCWEs) > 0 && len(rightCWEs) > 0 {
		for cwe := range leftCWEs {
			if _, ok := rightCWEs[cwe]; ok {
				return true
			}
		}
		return false
	}
	leftTokens, rightTokens = findingCategoryTerms(leftTokens), findingCategoryTerms(rightTokens)
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return false
	}
	if slices.Equal(leftTokens, rightTokens) {
		return true
	}
	leftTokens, rightTokens = findingCategoryDiscriminatingTerms(leftTokens), findingCategoryDiscriminatingTerms(rightTokens)
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return false
	}
	if len(leftTokens) > len(rightTokens) {
		leftTokens, rightTokens = rightTokens, leftTokens
	}
	if len(leftTokens) < 2 {
		return false
	}
	rightSet := make(map[string]struct{}, len(rightTokens))
	for _, token := range rightTokens {
		rightSet[token] = struct{}{}
	}
	for _, token := range leftTokens {
		if _, ok := rightSet[token]; !ok {
			return false
		}
	}
	return true
}

func findingCategoryCWEIDs(tokens []string) map[string]struct{} {
	ids := map[string]struct{}{}
	for i, token := range tokens {
		if token == findingCategoryCWEPrefix && i+1 < len(tokens) {
			if _, err := strconv.Atoi(tokens[i+1]); err == nil {
				ids[tokens[i+1]] = struct{}{}
			}
			continue
		}
		if after, ok := strings.CutPrefix(token, findingCategoryCWEPrefix); ok {
			id := after
			if id != "" {
				if _, err := strconv.Atoi(id); err == nil {
					ids[id] = struct{}{}
				}
			}
		}
	}
	return ids
}

func findingCategoryTerms(tokens []string) []string {
	terms := make([]string, 0, len(tokens))
	seen := map[string]struct{}{}
	for i, token := range tokens {
		if token == findingCategoryCWEPrefix || strings.HasPrefix(token, findingCategoryCWEPrefix) {
			continue
		}
		if i > 0 && tokens[i-1] == findingCategoryCWEPrefix {
			if _, err := strconv.Atoi(token); err == nil {
				continue
			}
		}
		if _, ok := seen[token]; ok {
			continue
		}
		seen[token] = struct{}{}
		terms = append(terms, token)
	}
	return terms
}

func findingCategoryDiscriminatingTerms(tokens []string) []string {
	terms := make([]string, 0, len(tokens))
	for _, token := range tokens {
		switch token {
		case "attacker", "controlled", findingCategoryFromTerm, "input", "through", "untrusted", "user", "using", "via", "with":
			continue
		default:
			terms = append(terms, token)
		}
	}
	return terms
}

func findingIdentityTokens(value string) []string {
	return strings.FieldsFunc(strings.ToLower(strings.TrimSpace(value)), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func normalizeFindingIdentityText(value string) string {
	return strings.Join(findingIdentityTokens(value), " ")
}

func findingRangesOverlap(leftStart, leftEnd, rightStart, rightEnd int) bool {
	return leftStart > 0 && rightStart > 0 && leftEnd >= leftStart && rightEnd >= rightStart && leftStart <= rightEnd && rightStart <= leftEnd
}

func absInt(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func (r *RepositoryScanReconciler) repositoryScanInconclusiveFindingSlices(ctx context.Context, scan *corev1alpha1.RepositoryScan, runID string) (map[string]struct{}, bool, bool, error) {
	inconclusiveSlices := map[string]struct{}{}
	allSlicesInconclusive := false
	cursor := ""
	for {
		dropped, next, err := r.SecurityStore.ListDroppedFindings(ctx, store.DroppedFindingFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			ScanRunID:      runID,
			Limit:          200,
			Cursor:         cursor,
		})
		if err != nil {
			return nil, false, false, err
		}
		for i := range dropped {
			if dropped[i].Layer == securityDroppedLayerCap {
				return nil, false, true, nil
			}
			sliceID := strings.TrimSpace(dropped[i].SliceID)
			if sliceID == "" {
				allSlicesInconclusive = true
				continue
			}
			inconclusiveSlices[sliceID] = struct{}{}
		}
		if next == "" {
			return inconclusiveSlices, allSlicesInconclusive, false, nil
		}
		cursor = next
	}
}

func (r *RepositoryScanReconciler) repositoryScanReviewedSlicesForResolution(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) (map[string]map[string][]security.ReviewContextLineRange, error) {
	reviewedSlices := map[string]map[string][]security.ReviewContextLineRange{}
	cursor := ""
	for {
		scanSlices, next, err := r.SecurityStore.ListReviewSlices(ctx, store.ReviewSliceFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			Status:         reviewSliceStatusReviewed,
			LastScanRunID:  run.ID,
			Limit:          200,
			Cursor:         cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range scanSlices {
			reviewSlice := &scanSlices[i]
			manifest, digest, err := security.ParseTrustedReviewContextManifest([]byte(reviewSlice.ReviewContextJSON))
			if err != nil {
				return nil, fmt.Errorf("review slice %s trusted context: %w", reviewSlice.ID, err)
			}
			if digest != reviewSlice.ReviewContextHash {
				return nil, fmt.Errorf("review slice %s trusted context digest changed", reviewSlice.ID)
			}
			if strings.TrimSpace(manifest.SliceID) != reviewSlice.ID {
				return nil, fmt.Errorf("review slice %s trusted context has slice ID %s", reviewSlice.ID, manifest.SliceID)
			}
			includedRanges := map[string][]security.ReviewContextLineRange{}
			for _, file := range manifest.IncludedFiles {
				path := normalizeRepoPath(file.Path)
				if file.Readable && security.SafeRepoPath(path) {
					includedRanges[path] = append(includedRanges[path], file.IncludedLineRanges...)
				}
			}
			reviewedSlices[reviewSlice.ID] = includedRanges
		}
		if next == "" {
			return reviewedSlices, nil
		}
		cursor = next
	}
}

func findingEligibleForMergedResolution(finding *store.Finding, run *store.ScanRun, inconclusiveSlices map[string]struct{}, reviewedSlices map[string]map[string][]security.ReviewContextLineRange, allSlicesInconclusive bool) bool {
	if finding == nil || finding.ScanRunID == run.ID || finding.PRNumber == nil || *finding.PRNumber < 1 {
		return false
	}
	sliceID := strings.TrimSpace(finding.SliceID)
	if allSlicesInconclusive || (sliceID == "" && len(inconclusiveSlices) > 0) {
		return false
	}
	if _, inconclusive := inconclusiveSlices[sliceID]; inconclusive {
		return false
	}
	includedRanges, reviewed := reviewedSlices[sliceID]
	if !reviewed {
		return false
	}
	filePath := normalizeRepoPath(finding.FilePath)
	if !security.SafeRepoPath(filePath) || finding.Line <= 0 {
		return false
	}
	for _, lineRange := range includedRanges[filePath] {
		if finding.Line >= lineRange.StartLine && finding.Line <= lineRange.EndLine {
			return true
		}
	}
	return false
}

func (r *RepositoryScanReconciler) repositoryScanOpenFindingsForResolution(ctx context.Context, scan *corev1alpha1.RepositoryScan) ([]store.Finding, error) {
	var findings []store.Finding
	cursor := ""
	for {
		page, next, err := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			State:          findingStatePROpen,
			Limit:          200,
			Cursor:         cursor,
		})
		if err != nil {
			return nil, err
		}
		findings = append(findings, page...)
		if next == "" {
			return findings, nil
		}
		cursor = next
	}
}

func (r *RepositoryScanReconciler) resolveMergedFindingsNotObserved(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, target security.FindingsV2Repository) error {
	if r.SecurityStore == nil || scan == nil || run == nil || run.Phase != scanRunPhaseSucceeded {
		return nil
	}
	inconclusiveSlices, allSlicesInconclusive, capped, err := r.repositoryScanInconclusiveFindingSlices(ctx, scan, run.ID)
	if err != nil {
		return err
	}
	if capped {
		return nil
	}

	reviewedSlices, err := r.repositoryScanReviewedSlicesForResolution(ctx, scan, run)
	if err != nil {
		return err
	}
	if len(reviewedSlices) == 0 {
		return nil
	}

	findings, err := r.repositoryScanOpenFindingsForResolution(ctx, scan)
	if err != nil {
		return err
	}
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	targetKeysByRun := map[string]findingRunTargetKey{}
	eligible := make([]*store.Finding, 0, len(findings))
	for i := range findings {
		finding := &findings[i]
		targetMatches, err := r.findingTargetKeyMatches(ctx, scan, target, targetKey, finding, targetKeysByRun)
		if err != nil {
			return err
		}
		if !targetMatches || !findingEligibleForMergedResolution(finding, run, inconclusiveSlices, reviewedSlices, allSlicesInconclusive) {
			continue
		}
		eligible = append(eligible, finding)
	}
	if len(eligible) == 0 {
		return nil
	}

	token, reason, tokenErr := r.repositoryScanForgeToken(ctx, scan)
	if tokenErr != nil {
		return tokenErr
	}
	if reason != "" {
		return fmt.Errorf("merged-finding resolution is waiting for forge credentials: %s", reason)
	}
	targetRepo := security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL)
	owner, repository, err := security.ParseGitHubRepositoryURL(targetRepo)
	if err != nil {
		return nil
	}

	mergeStateByPR := map[int]bool{}
	verifiedPRs := map[int]struct{}{}
	for _, finding := range eligible {
		prNumber := *finding.PRNumber
		if _, verified := verifiedPRs[prNumber]; !verified {
			merged, err := r.repositoryScanPullRequestMerged(ctx, owner, repository, token, prNumber, target.Branch, run.HeadCommit)
			if err != nil {
				return err
			}
			verifiedPRs[prNumber] = struct{}{}
			mergeStateByPR[prNumber] = merged
		}
		if mergeStateByPR[prNumber] {
			if _, err := r.SecurityStore.ResolveFindingIfCurrent(ctx, scan.Namespace, finding.ID, finding.ScanRunID, prNumber); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *RepositoryScanReconciler) persistDroppedFindingDiagnostics(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	diagnostics []security.DroppedFindingDiagnostic,
) (string, error) {
	if len(diagnostics) == 0 {
		return "", nil
	}
	sliceID := strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID])
	for _, diagnostic := range diagnostics {
		dropped := &store.DroppedFinding{
			ID:             "drop_" + security.FindingID(strings.Join([]string{run.ID, task.Name, string(task.UID), sliceID, fmt.Sprint(diagnostic.Index), diagnostic.Reason}, "|")),
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			ScanRunID:      run.ID,
			TaskName:       task.Name,
			SliceID:        sliceID,
			Reason:         diagnostic.Reason,
			Layer:          diagnostic.Layer,
			SampleJSON:     security.DroppedFindingSampleJSON(diagnostic),
		}
		if err := r.SecurityStore.CreateDroppedFinding(ctx, dropped); err != nil {
			return "", err
		}
	}
	artifact := security.DroppedFindingArtifact{SchemaVersion: 1, Dropped: diagnostics}
	data, err := json.MarshalIndent(artifact, "", "  ")
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (r *RepositoryScanReconciler) validationTaskCountForScanRun(ctx context.Context, scan *corev1alpha1.RepositoryScan, scanRunID string) (int, error) {
	if r.Client == nil || strings.TrimSpace(scanRunID) == "" {
		return 0, nil
	}
	var tasks corev1alpha1.TaskList
	if err := r.List(ctx, &tasks,
		client.InNamespace(scan.Namespace),
		client.MatchingLabels(map[string]string{
			labels.LabelSecurityTarget: labels.SelectorValue(scan.Name),
			labels.LabelSecurityStage:  security.StageValidation,
			labels.LabelSecurityScanID: scanRunID,
		}),
	); err != nil {
		return 0, err
	}
	seenFindings := make(map[string]struct{}, len(tasks.Items))
	count := 0
	for i := range tasks.Items {
		findingID := strings.TrimSpace(tasks.Items[i].Labels[labels.LabelSecurityFindingID])
		if findingID == "" {
			count++
			continue
		}
		if _, seen := seenFindings[findingID]; seen {
			continue
		}
		seenFindings[findingID] = struct{}{}
		count++
	}
	return count, nil
}

func (r *RepositoryScanReconciler) enqueueAutoValidationTasks(ctx context.Context, scan *corev1alpha1.RepositoryScan, findings []*store.Finding) error {
	createdByRun := map[string]int{}
	for _, finding := range findings {
		if finding == nil || finding.DuplicateOf != "" ||
			finding.ValidationStatus == findingValidationStatusValidated ||
			finding.ValidationStatus == findingValidationStatusFailed ||
			finding.ValidationStatus == findingValidationStatusSkipped ||
			finding.ValidationStatus == findingValidationStatusError ||
			finding.ValidationStatus == findingValidationStatusPending {
			continue
		}
		created, ok := createdByRun[finding.ScanRunID]
		if !ok {
			existing, err := r.validationTaskCountForScanRun(ctx, scan, finding.ScanRunID)
			if err != nil {
				return err
			}
			created = existing
			createdByRun[finding.ScanRunID] = created
		}
		existing, err := r.validationTaskForFinding(ctx, scan, finding.ID, finding.ScanRunID)
		if err != nil {
			return err
		}
		if existing == nil && !r.shouldAutoValidateFinding(scan, finding, created) {
			continue
		}
		if err := r.ensureValidationTask(ctx, scan, finding, existing); err != nil {
			return err
		}
		if existing == nil {
			createdByRun[finding.ScanRunID] = created + 1
		}
	}
	return nil
}

func clearRunError(run *store.ScanRun) {
	if run == nil {
		return
	}
	if run.Summary == run.ErrorMessage {
		run.Summary = ""
	}
	run.ErrorMessage = ""
}

func clearThreatModelRunError(run *store.ScanRun) {
	if run == nil || run.ErrorMessage == "" {
		return
	}
	if strings.Contains(run.ErrorMessage, security.ArtifactThreatModel) ||
		strings.Contains(run.ErrorMessage, "threat model stage failed") ||
		strings.Contains(run.ErrorMessage, "threat model terminal result") {
		clearRunError(run)
	}
}

func clearReviewRunError(run *store.ScanRun, sliceID string) {
	if run == nil || run.ErrorMessage == "" {
		return
	}
	if sliceID != "" {
		if strings.Contains(run.ErrorMessage, fmt.Sprintf("slice %s:", sliceID)) {
			clearRunError(run)
		}
		if strings.Contains(run.ErrorMessage, "slice ") {
			return
		}
	}
	if strings.Contains(run.ErrorMessage, security.ArtifactFindingsV2) ||
		strings.Contains(run.ErrorMessage, "review stage failed") {
		clearRunError(run)
	}
}

func (r *RepositoryScanReconciler) ingestThreatModelTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, run *store.ScanRun) error {
	if terminalScanRunPhase(run.Phase) {
		return nil
	}
	var threatModel, failure string
	if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		if err := r.ensureActiveScanRunPolicyCurrent(ctx, scan, run); err != nil {
			return err
		}
		result, validationProblem, err := r.loadAgentTaskResult(ctx, task)
		if err != nil {
			return err
		}
		if validationProblem == "" {
			threatModel, err = security.ParseThreatModelResult(result, security.AgentResultBinding{
				RepositoryScan: scan.Name, ScanID: run.ID, PolicyDigest: run.PolicyDigest,
			})
			if err != nil {
				validationProblem = err.Error()
			}
		}
		if validationProblem != "" {
			failure = "threat model terminal result is missing or invalid: " + validationProblem
		}
	} else {
		failure = r.pipelineTaskFailureSummary(ctx, task)
	}
	var threatModelUpdated bool
	return r.applyScanTaskIngestionWithCallback(ctx, scan, task, run, func(tx *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
		current.TaskName = task.Name
		if mode := task.Labels[labels.LabelSecurityMode]; mode != "" {
			current.Mode = mode
		}
		if failure != "" {
			current.ErrorMessage = failure
			return nil
		}
		content := threatModel
		if current.BaseCommit != "" {
			var err error
			if content, err = tx.keepThreatModelInvestigations(ctx, scan, content); err != nil {
				return err
			}
		}
		var err error
		if content, err = tx.keepThreatModelOperationalNotes(ctx, scan, current, content); err != nil {
			return err
		}
		saved, err := tx.persistThreatModelIfChanged(ctx, scan, current.ID, current.StartedAt, content)
		if err != nil {
			return err
		}
		threatModelUpdated = saved
		clearThreatModelRunError(current)
		current.Summary = scanSummaryThreatModelPending
		return nil
	}, func(_ *store.ScanRun) {
		if threatModelUpdated {
			metrics.RecordSecurityThreatModelUpdate("generated")
		}
	})
}

func (r *RepositoryScanReconciler) keepThreatModelInvestigations(ctx context.Context, scan *corev1alpha1.RepositoryScan, content string) (string, error) {
	if len(security.ThreatModelInvestigations(content)) > 0 {
		return content, nil
	}
	saved, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	if errors.Is(err, store.ErrNotFound) {
		return content, nil
	}
	if err != nil {
		return "", err
	}
	investigations := security.ThreatModelInvestigations(saved.Content)
	if len(investigations) == 0 {
		return content, nil
	}
	return security.RenderThreatModelInvestigations(content, investigations), nil
}

func (r *RepositoryScanReconciler) validationPromptPolicyForFinding(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	promptPolicy security.PromptPolicy,
	finding *store.Finding,
) security.PromptPolicy {
	if r.SecurityStore == nil || scan == nil || finding == nil {
		return promptPolicy
	}
	model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	if err != nil || model == nil {
		return promptPolicy
	}
	targetKey := strings.TrimSpace(finding.TargetKey)
	if targetKey == "" {
		foundKey, ok, keyErr := r.findingRunTargetKey(ctx, scan, finding, map[string]findingRunTargetKey{})
		if keyErr != nil || !ok || strings.TrimSpace(foundKey) == "" {
			return promptPolicy
		}
		targetKey = strings.TrimSpace(foundKey)
	}
	promptPolicy.OperationalNotes = security.FormatOperationalNotesForPrompt(
		security.FilterOperationalNotesByTarget(security.ThreatModelOperationalNotes(model.Content), targetKey),
	)
	return promptPolicy
}

func (r *RepositoryScanReconciler) keepThreatModelOperationalNotes(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun, content string) (string, error) {
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		targetScan = scan
	}
	target := trustedFindingsRepository(targetScan, run)
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	incoming := security.FilterOperationalNotesByTarget(security.ThreatModelOperationalNotes(content), targetKey)

	var existing []security.OperationalNote
	saved, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err == nil && saved != nil {
		existing = security.FilterOperationalNotesByTarget(security.ThreatModelOperationalNotes(saved.Content), targetKey)
	}
	merged := security.MergeOperationalNotes(incoming, existing)
	return security.RenderThreatModelOperationalNotes(content, merged), nil
}

func (r *RepositoryScanReconciler) reflectOperationalNotesAfterValidation(ctx context.Context, scan *corev1alpha1.RepositoryScan, scanRunID string) error {
	if r.SecurityStore == nil || scan == nil || strings.TrimSpace(scanRunID) == "" {
		return nil
	}
	run, err := r.SecurityStore.GetScanRun(ctx, scan.Namespace, scanRunID)
	if err != nil || run == nil || run.Phase != scanRunPhaseSucceeded {
		return nil
	}
	return r.reflectOperationalNotesIntoThreatModel(ctx, scan, run)
}

func (r *RepositoryScanReconciler) reflectOperationalNotesIntoThreatModel(ctx context.Context, scan *corev1alpha1.RepositoryScan, run *store.ScanRun) error {
	if r.SecurityStore == nil || scan == nil || run == nil {
		return nil
	}
	saved, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		targetScan = scan
	}
	target := trustedFindingsRepository(targetScan, run)
	targetKey := security.FindingV2TargetKey(target.RepoURL, target.Branch, target.SubPath)
	currentTargetKey := security.FindingV2TargetKey(scan.Spec.RepoURL, security.LogicalTargetBranch(scan), scan.Spec.SubPath)
	if targetKey != currentTargetKey {
		return nil
	}
	targetKeysByRun := make(map[string]findingRunTargetKey)

	var distilled []security.OperationalNote
	cursor := ""
	for len(distilled) < security.MaxThreatModelOperationalNotes {
		page, next, listErr := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			Limit:          100,
			Cursor:         cursor,
		})
		if listErr != nil {
			return listErr
		}
		matched := make([]store.Finding, 0, len(page))
		for i := range page {
			candidate := page[i]
			ok, matchErr := r.findingTargetKeyMatches(ctx, targetScan, target, targetKey, &candidate, targetKeysByRun)
			if matchErr != nil {
				return matchErr
			}
			if ok {
				matched = append(matched, candidate)
			}
		}
		if len(matched) > 0 {
			distilled = security.MergeOperationalNotes(security.BuildOperationalNotesFromFindings(matched, targetKey), distilled)
		}
		if next == "" {
			break
		}
		cursor = next
	}
	var manualNotes []security.OperationalNote
	for _, note := range security.FilterOperationalNotesByTarget(security.ThreatModelOperationalNotes(saved.Content), targetKey) {
		if strings.TrimSpace(note.FindingID) == "" {
			manualNotes = append(manualNotes, note)
		}
	}
	merged := security.MergeOperationalNotes(manualNotes, distilled)
	updated := security.RenderThreatModelOperationalNotes(saved.Content, merged)
	if updated == saved.Content {
		return nil
	}
	nextModel := *saved
	nextModel.Version = 0
	nextModel.Content = updated
	if saved.Source == "generated" {
		nextModel.Source = "reflected"
	}
	if err := r.SecurityStore.SaveThreatModelIfVersion(ctx, &nextModel, saved.Version); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return nil
		}
		return err
	}
	return nil
}

//nolint:gocyclo // Review ingestion keeps terminal outcomes and result validation in one state transition.
func (r *RepositoryScanReconciler) ingestReviewTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, run *store.ScanRun) error {
	if terminalScanRunPhase(run.Phase) {
		return nil
	}
	sliceID := strings.TrimSpace(task.Labels[labels.LabelSecuritySliceID])
	reviewSlice, staleReviewTask, err := r.reviewSliceForTaskRun(ctx, scan, sliceID, run.ID)
	if err != nil {
		return err
	}
	if staleReviewTask {
		return nil
	}
	if reviewSlice != nil && reviewSlice.Status == reviewSliceStatusReviewed {
		return r.refreshScanRunStatus(ctx, scan, run, run.ID, false)
	}
	attempt, validAttempt := securityReviewAttempt(task)
	retryTaskName := security.ScanStageRetryTaskName(scan.Name, run.ID, security.StageReview, sliceID, securityReviewRetryAttempt)
	if !validAttempt ||
		(attempt == securityReviewRetryAttempt && task.Name != retryTaskName) ||
		(attempt == securityReviewInitialAttempt && task.Name == retryTaskName) {
		return r.failReviewTask(ctx, scan, task, run, sliceID, "invalid security review attempt identity")
	}

	if task.Status.Phase != corev1alpha1.TaskPhaseSucceeded {
		if task.Status.Phase == corev1alpha1.TaskPhaseFailed {
			retried, err := r.retryReviewSlice(ctx, scan, task, run, reviewSlice, sliceID, "a failed review prompt")
			if err != nil || retried {
				return err
			}
		}
		if unreviewableAfterRetry(task) {
			return r.leaveReviewSliceUnreviewed(ctx, scan, task, run, sliceID, r.pipelineTaskFailureSummary(ctx, task))
		}
		return r.failReviewTask(ctx, scan, task, run, sliceID, r.pipelineTaskFailureSummary(ctx, task))
	}

	trustedRepository, targetProblem := r.trustedFindingsRepositoryForRunTask(ctx, scan, run, task)
	if targetProblem != "" {
		return r.failReviewTask(ctx, scan, task, run, sliceID, targetProblem)
	}
	manifest, findingsV2, validationProblem, retryableResult, err := r.validateReviewTaskResult(ctx, scan, task, run, reviewSlice, sliceID, trustedRepository)
	if err != nil {
		return err
	}
	if validationProblem != "" {
		log.FromContext(ctx).Info("Security review slice terminal result failed validation",
			"scan", scan.Name,
			"scanRunId", run.ID,
			"slice", sliceID,
			"task", task.Name,
			"retryable", retryableResult,
			"reason", validationProblem,
		)
		if retryableResult {
			retried, retryErr := r.retryReviewSlice(ctx, scan, task, run, reviewSlice, sliceID, "an invalid terminal result")
			if retryErr != nil || retried {
				return retryErr
			}
		}
		sliceMetricStatus := reviewSliceStatusFailed
		if strings.HasPrefix(validationProblem, "review result is inconclusive:") {
			sliceMetricStatus = "inconclusive"
		}
		message := validationProblem
		if sliceID != "" {
			message = fmt.Sprintf("slice %s: %s", sliceID, validationProblem)
		}
		return r.failReviewTaskWithMetric(ctx, scan, task, run, sliceID, message, sliceMetricStatus)
	}

	clearReviewRunError(run, sliceID)
	partition := security.ValidateFindingsV2(*findingsV2, *manifest, security.FindingValidationOptions{
		Namespace:            scan.Namespace,
		RepositoryScan:       scan.Name,
		ScanRunID:            run.ID,
		TaskName:             task.Name,
		TrustedRepository:    trustedRepository,
		UseTrustedRepository: true,
	})
	if err := r.ensureActiveScanRunPolicyCurrent(ctx, scan, run); err != nil {
		return err
	}
	filterResult := security.FilterFindings(partition.Accepted)
	partition.Accepted = filterResult.Kept
	partition.Dropped = append(partition.Dropped, filterResult.Dropped...)
	var (
		committedAccepted   int
		committedDuplicates int
		committedDrops      []security.DroppedFindingDiagnostic
	)
	return r.applyScanTaskIngestionWithCallback(ctx, scan, task, run, func(tx *RepositoryScanReconciler, current *store.ScanRun, ingestion *store.ScanTaskIngestion) error {
		committedAccepted = 0
		committedDuplicates = 0
		committedDrops = nil
		owned, err := tx.SecurityStore.GetReviewSlice(ctx, scan.Namespace, scan.Name, sliceID)
		if err != nil {
			return err
		}
		if owned.LastScanRunID != current.ID || owned.ReviewContextHash != reviewSlice.ReviewContextHash {
			return fmt.Errorf("%w: review slice ownership or context changed before ingestion", store.ErrConflict)
		}
		if owned.Status == reviewSliceStatusReviewed {
			return nil
		}
		if err := tx.SecurityStore.UpdateReviewSliceStatus(ctx, scan.Namespace, scan.Name, sliceID, current.ID, reviewSliceStatusReviewed); err != nil {
			return err
		}
		kept, err := tx.runCanonicalFindings(ctx, scan, current.ID)
		if err != nil {
			return err
		}
		stored := make(map[*store.Finding]struct{}, len(kept))
		storedIDs := make(map[string]struct{}, len(kept))
		for _, finding := range kept {
			stored[finding] = struct{}{}
			storedIDs[finding.ID] = struct{}{}
		}
		keptIDs := maps.Clone(storedIDs)
		unique := make([]*store.Finding, 0, len(partition.Accepted))
		type duplicateFinding struct{ finding, canonical *store.Finding }
		var duplicates []duplicateFinding
		for _, finding := range partition.Accepted {
			if _, ok := keptIDs[finding.ID]; ok {
				continue
			}
			keptIDs[finding.ID] = struct{}{}
			if canonical := findingWithSharedAnchor(finding, kept); canonical != nil {
				duplicates = append(duplicates, duplicateFinding{finding, canonical})
				continue
			}
			unique = append(unique, finding)
			kept = append(kept, finding)
		}
		accepted, capDrops := capAcceptedFindingsForRun(scan, current, unique)
		dropped := append(partition.Dropped, capDrops...)
		ingestion.DroppedFindingsJSON, err = tx.persistDroppedFindingDiagnostics(ctx, scan, task, current, dropped)
		if err != nil {
			return err
		}
		newlyAccepted := 0
		for _, finding := range accepted {
			if err := tx.mergeExistingFindingForTarget(ctx, scan, trustedRepository, finding); err != nil {
				return err
			}
			if err := tx.SecurityStore.UpsertObservedFinding(ctx, finding); err != nil {
				return err
			}
			stored[finding] = struct{}{}
			if !slices.Contains(ingestion.FindingIDs, finding.ID) {
				ingestion.FindingIDs = append(ingestion.FindingIDs, finding.ID)
			}
			if _, ok := storedIDs[finding.ID]; ok {
				continue
			}
			storedIDs[finding.ID] = struct{}{}
			newlyAccepted++
		}
		for _, duplicate := range duplicates {
			if _, ok := stored[duplicate.canonical]; !ok {
				continue
			}
			if err := tx.mergeExistingFindingForTarget(ctx, scan, trustedRepository, duplicate.finding); err != nil {
				return err
			}
			if _, ok := storedIDs[duplicate.finding.ID]; ok {
				continue
			}
			if err := tx.SecurityStore.UpsertObservedFinding(ctx, duplicate.finding); err != nil {
				return err
			}
			if err := tx.SecurityStore.MarkFindingDuplicate(ctx, scan.Namespace, duplicate.finding.ID, duplicate.canonical.ID); err != nil {
				return err
			}
		}
		clearReviewRunError(current, sliceID)
		current.AcceptedFindings += newlyAccepted
		current.DroppedFindings += len(dropped)
		current.ReviewedSliceCount++
		current.Summary = mergeReviewSliceSummary(current.Summary, sliceID, findingsV2.Scan)
		ingestion.Completed = false
		committedAccepted = newlyAccepted
		committedDuplicates = len(duplicates)
		committedDrops = dropped
		return nil
	}, func(_ *store.ScanRun) {
		metrics.RecordSecurityReviewSlice(reviewSliceStatusReviewed)
		metrics.RecordSecurityFindingsIngested("v2", "accepted", committedAccepted)
		metrics.RecordSecurityFindingsIngested("v2", "duplicate", committedDuplicates)
		metrics.RecordSecurityFindingsIngested("v2", "dropped", len(committedDrops))
		for _, drop := range committedDrops {
			metrics.RecordSecurityFindingDropped(drop.Layer, securityDroppedReasonBucket(drop.Layer, drop.Reason))
		}
	})
}

const securityDroppedLayerCap = "cap"

func mergeReviewSliceSummary(previousSummary, sliceID string, scan security.FindingsV2Scan) string {
	prior, priorExtra := extractSummaryLimitations(previousSummary)
	combined := make([]string, 0, len(prior)+len(scan.Limitations))
	seen := make(map[string]struct{}, len(prior)+len(scan.Limitations))
	for _, item := range append(prior, scan.Limitations...) {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, exists := seen[item]; exists {
			continue
		}
		seen[item] = struct{}{}
		combined = append(combined, item)
	}
	summary := strings.TrimSpace(scan.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Reviewed slice %s", sliceID)
	}
	return appendLimitationsWithExtraToSummary(summary, combined, priorExtra)
}

func formatReviewSliceSummary(sliceID string, scan security.FindingsV2Scan) string {
	summary := strings.TrimSpace(scan.Summary)
	if summary == "" {
		summary = fmt.Sprintf("Reviewed slice %s", sliceID)
	}
	return appendLimitationsWithExtraToSummary(summary, scan.Limitations, 0)
}

func extractSummaryLimitations(summary string) ([]string, int) {
	suffix := extractSummaryLimitationsSuffix(summary)
	if suffix == "" {
		return nil, 0
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(suffix, " (limitations: "), ")")
	parts := strings.Split(inner, "; ")
	out := make([]string, 0, len(parts))
	extra := 0
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.HasPrefix(part, "+") && strings.HasSuffix(part, " more") {
			if n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(part, "+"), " more")); err == nil && n > 0 {
				extra += n
			}
			continue
		}
		out = append(out, part)
	}
	return out, extra
}

func extractSummaryLimitationsSuffix(summary string) string {
	idx := strings.LastIndex(summary, " (limitations: ")
	if idx < 0 || !strings.HasSuffix(summary, ")") {
		return ""
	}
	return summary[idx:]
}

func appendLimitationsWithExtraToSummary(summary string, limitations []string, priorExtra int) string {
	if len(limitations) == 0 && priorExtra <= 0 {
		return summary
	}
	const maxSummaryLimitations = 3
	shown := make([]string, 0, min(len(limitations), maxSummaryLimitations))
	nonEmpty := 0
	for _, limitation := range limitations {
		limitation = strings.TrimSpace(limitation)
		if limitation == "" {
			continue
		}
		nonEmpty++
		if len(shown) < maxSummaryLimitations {
			shown = append(shown, limitation)
		}
	}
	if len(shown) == 0 {
		return summary
	}
	suffix := " (limitations: " + strings.Join(shown, "; ")
	if extra := (nonEmpty - len(shown)) + priorExtra; extra > 0 {
		suffix += fmt.Sprintf("; +%d more", extra)
	}
	suffix += ")"
	return summary + suffix
}

func securityDroppedReasonBucket(layer, reason string) string {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	switch strings.ToLower(strings.TrimSpace(layer)) {
	case securityDroppedLayerCap:
		return "run_cap"
	case "filter":
		switch {
		case strings.Contains(normalized, "docs-only"):
			return "docs_only"
		case strings.Contains(normalized, "test-only"):
			return "test_only"
		case strings.Contains(normalized, "demo or example"):
			return "example_only"
		case strings.Contains(normalized, "dependency"):
			return "dependency_version"
		case strings.Contains(normalized, "rate-limit") || strings.Contains(normalized, "rate limit"):
			return "generic_rate_limit"
		case strings.Contains(normalized, "dos") || strings.Contains(normalized, "exhaustion"):
			return "generic_dos"
		case strings.Contains(normalized, "client-side"):
			return "client_side_auth"
		case strings.Contains(normalized, "react xss"):
			return "react_xss"
		case strings.Contains(normalized, "command-injection") || strings.Contains(normalized, "shell"):
			return "shell_no_untrusted_input"
		case strings.Contains(normalized, "logging"):
			return "non_sensitive_logging"
		case strings.Contains(normalized, "prompt-injection"):
			return "generic_prompt_injection"
		case strings.Contains(normalized, "best-practice") || strings.Contains(normalized, "hardening"):
			return "generic_hardening"
		default:
			return "filter_other"
		}
	case security.StageValidation:
		switch {
		case strings.Contains(normalized, "required"):
			return "missing_required_field"
		case strings.Contains(normalized, "severity") || strings.Contains(normalized, "confidence"):
			return "unsupported_enum"
		case strings.Contains(normalized, "quote"):
			return "quote_mismatch"
		case strings.Contains(normalized, "line") || strings.Contains(normalized, "range"):
			return "invalid_line_range"
		case strings.Contains(normalized, "evidence") || strings.Contains(normalized, "path") || strings.Contains(normalized, "manifest"):
			return "invalid_evidence"
		default:
			return "validation_other"
		}
	default:
		return "other"
	}
}

func securityPatchFailureReasonBucket(reason string) string {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	switch {
	case strings.Contains(normalized, "changedfiles"):
		return "changed_files_mismatch"
	case strings.Contains(normalized, "diff"):
		return "diff_mismatch"
	case strings.Contains(normalized, "publication") || strings.Contains(normalized, "commit"):
		return "publication_unverified"
	case strings.Contains(normalized, "artifact"):
		return "artifact_missing_or_invalid"
	case strings.Contains(normalized, "credential") || strings.Contains(normalized, "token"):
		return "credential_unavailable"
	default:
		return "verification_failed"
	}
}
func (r *RepositoryScanReconciler) leaveReviewSliceUnreviewed(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	sliceID string,
	message string,
) error {
	log.FromContext(ctx).Info("Review slice could not be reviewed after its retry; continuing the scan run",
		"task", task.Name, "slice", sliceID, "reason", message)
	return r.applyScanTaskIngestionWithCallback(ctx, scan, task, run, func(tx *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
		if sliceID != "" {
			if err := tx.SecurityStore.UpdateReviewSliceStatus(ctx, scan.Namespace, scan.Name, sliceID, current.ID, reviewSliceStatusFailed); err != nil {
				return err
			}
		}
		current.Summary = fmt.Sprintf("Review slice %s could not be reviewed after a retry: %s", sliceID, message) +
			extractSummaryLimitationsSuffix(current.Summary)
		return nil
	}, func(_ *store.ScanRun) {
		metrics.RecordSecurityReviewSlice(reviewSliceStatusFailed)
	})
}

func (r *RepositoryScanReconciler) failReviewTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	sliceID string,
	message string,
) error {
	return r.failReviewTaskWithMetric(ctx, scan, task, run, sliceID, message, reviewSliceStatusFailed)
}

func (r *RepositoryScanReconciler) failReviewTaskWithMetric(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	sliceID string,
	message string,
	metricStatus string,
) error {
	return r.applyScanTaskIngestionWithCallback(ctx, scan, task, run, func(tx *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
		if sliceID != "" {
			if err := tx.SecurityStore.UpdateReviewSliceStatus(ctx, scan.Namespace, scan.Name, sliceID, current.ID, reviewSliceStatusFailed); err != nil {
				return err
			}
		}
		current.ErrorMessage = message
		return nil
	}, func(_ *store.ScanRun) {
		metrics.RecordSecurityReviewSlice(metricStatus)
	})
}

func (r *RepositoryScanReconciler) validateReviewTaskResult(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	reviewSlice *store.ReviewSlice,
	sliceID string,
	trustedRepository security.FindingsV2Repository,
) (*security.ReviewContextManifest, *security.FindingsV2Artifact, string, bool, error) {
	if reviewSlice == nil {
		return nil, nil, "trusted review slice was not found", false, nil
	}

	manifest, digest, err := security.ParseTrustedReviewContextManifest([]byte(reviewSlice.ReviewContextJSON))
	if err != nil {
		return nil, nil, "trusted review context is invalid: " + err.Error(), false, nil
	}
	if digest != reviewSlice.ReviewContextHash {
		return nil, nil, "trusted review context digest changed", false, nil
	}
	if strings.TrimSpace(manifest.SliceID) != sliceID {
		return nil, nil, "trusted review context slice does not match task slice", false, nil
	}
	if err := r.ensureActiveScanRunPolicyCurrent(ctx, scan, run); err != nil {
		return nil, nil, "", false, err
	}

	if r.ResultStore == nil {
		return nil, nil, "result store is not configured", false, nil
	}
	if task == nil || task.Status.ResultRef == nil || !task.Status.ResultRef.Available {
		return nil, nil, "terminal task result is not available", true, nil
	}
	result, err := r.ResultStore.GetResult(ctx, task.Namespace, task.Name)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		return nil, nil, "terminal task result was not found", true, nil
	default:
		return nil, nil, "", false, err
	}
	findings, err := security.ParseFindingsResult(result, security.FindingsResultExpectation{
		Binding: security.AgentResultBinding{
			RepositoryScan: scan.Name,
			ScanID:         run.ID,
			PolicyDigest:   run.PolicyDigest,
			ContextDigest:  reviewSlice.ReviewContextHash,
		},
		SliceID:    sliceID,
		Mode:       run.Mode,
		Repository: trustedRepository,
	})
	if err != nil {
		return nil, nil, err.Error(), true, nil
	}
	if security.ReviewResultIsInconclusive(*findings) {
		return nil, nil, "review result is inconclusive: zero findings with no reviewed files, resolved questions, or summary", true, nil
	}
	return manifest, findings, "", false, nil
}

func (r *RepositoryScanReconciler) ensureReviewResultRetry(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	sourceTask *corev1alpha1.Task,
	run *store.ScanRun,
	reviewSlice *store.ReviewSlice,
	sliceID string,
) (bool, error) {
	if r.Client == nil || r.Scheme == nil || r.SecurityStore == nil {
		return false, nil
	}
	if !reviewResultRetryEligible(scan, sourceTask, run, reviewSlice, sliceID) {
		return false, nil
	}

	policy, err := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if err != nil {
		return false, err
	}
	if err := ensureScanRunPolicyDigest(run, policy); err != nil {
		return false, err
	}
	var threatModel string
	model, err := r.SecurityStore.GetLatestThreatModel(ctx, scan.Namespace, scan.Name)
	switch {
	case err == nil:
		threatModel = model.Content
	case errors.Is(err, store.ErrNotFound):
	default:
		return false, err
	}
	targetScan, err := r.repositoryScanWithFrozenRunTarget(ctx, scan, run)
	if err != nil {
		targetScan, err = repositoryScanWithFrozenWorkspaceTarget(scan, sourceTask.Spec.Workspace)
		if err != nil {
			return false, err
		}
		if sourceTask.Spec.Workspace != nil {
			if pinnedRef := strings.TrimSpace(sourceTask.Spec.Workspace.Ref); pinnedRef != "" &&
				strings.TrimSpace(run.HeadCommit) != "" &&
				pinnedRef == strings.TrimSpace(run.HeadCommit) &&
				strings.TrimSpace(sourceTask.Spec.Workspace.Branch) != "" &&
				store.ValidateGitObjectID("pinned scan commit", pinnedRef) == nil {
				targetScan.Spec.Ref = ""
			}
		}
	}

	desired, err := r.buildReviewTask(ctx, targetScan, run, threatModel, *reviewSlice, policy, securityReviewRetryAttempt)
	if err != nil {
		return false, err
	}
	if sourceTask.Name == desired.Name {
		return false, nil
	}
	if err := r.validateScanStageRun(ctx, scan, run); err != nil {
		return false, err
	}
	var retryPool types.NamespacedName
	if sourceTask.Status.Execution != nil {
		retryPool = types.NamespacedName{Namespace: sourceTask.Namespace, Name: strings.TrimSpace(sourceTask.Status.Execution.RuntimePoolName)}
	}
	var retryScope reviewAgentScopeKey
	if desired.Spec.AgentRef != nil {
		retryScope = reviewAgentScopeKey{
			taskNamespace: desired.Namespace,
			agent:         agentRefKey(desired.Namespace, *desired.Spec.AgentRef),
		}
	}
	r.reviewTaskLedger().recordForAgent(client.ObjectKeyFromObject(desired), retryPool, retryScope, time.Now())
	if err := r.Create(ctx, desired); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		existing := &corev1alpha1.Task{}
		if getErr := r.Get(ctx, client.ObjectKeyFromObject(desired), existing); getErr != nil {
			return false, getErr
		}
		if !matchingReviewRetryTask(existing, desired) {
			return false, &reviewRetryIdentityConflictError{
				message: fmt.Sprintf("review retry task %s/%s conflicts with the expected retry identity: %s", desired.Namespace, desired.Name, reviewRetryTaskMismatch(existing, desired)),
			}
		}
	}
	if err := r.validateScanStageRun(ctx, scan, run); err != nil {
		return false, errors.Join(err, security.CancelScanRun(ctx, r.SecurityStore, r.Client, r.APIReader, scan, run,
			"scan stage creation lost repository scan run ownership"))
	}
	return true, nil
}

type reviewRetryIdentityConflictError struct {
	message string
}

func (e *reviewRetryIdentityConflictError) Error() string {
	return e.message + "; re-run the scan after removing the stale retry Task"
}

func (r *RepositoryScanReconciler) retryReviewSlice(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	run *store.ScanRun,
	reviewSlice *store.ReviewSlice,
	sliceID, cause string,
) (bool, error) {
	retried, err := r.ensureReviewResultRetry(ctx, scan, task, run, reviewSlice, sliceID)
	if err != nil {
		if conflict, ok := errors.AsType[*reviewRetryIdentityConflictError](err); ok {
			return true, r.failReviewTask(ctx, scan, task, run, sliceID, conflict.Error())
		}
		return false, err
	}
	if !retried {
		return false, nil
	}
	return true, r.applyScanTaskIngestion(ctx, scan, task, run, func(_ *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
		current.Phase = scanRunPhaseRunning
		current.CompletedAt = nil
		current.ErrorMessage = ""
		current.Summary = fmt.Sprintf("Retrying review slice %s after %s", sliceID, cause) +
			extractSummaryLimitationsSuffix(current.Summary)
		return nil
	})
}

func reviewResultRetryEligible(
	scan *corev1alpha1.RepositoryScan,
	sourceTask *corev1alpha1.Task,
	run *store.ScanRun,
	reviewSlice *store.ReviewSlice,
	sliceID string,
) bool {
	if scan == nil || sourceTask == nil || run == nil || reviewSlice == nil {
		return false
	}
	attempt, validAttempt := securityReviewAttempt(sourceTask)
	if !validAttempt || attempt != securityReviewInitialAttempt ||
		(sourceTask.Status.Phase != corev1alpha1.TaskPhaseSucceeded && sourceTask.Status.Phase != corev1alpha1.TaskPhaseFailed) {
		return false
	}
	if !activeScanRunPhase(run.Phase) || run.Namespace != scan.Namespace || run.RepositoryScan != scan.Name {
		return false
	}
	if sourceTask.Namespace != scan.Namespace || scanTaskRunID(sourceTask) != run.ID || taskSecurityStage(sourceTask) != security.StageReview {
		return false
	}
	if strings.TrimSpace(sourceTask.Labels[labels.LabelSecuritySliceID]) != sliceID ||
		strings.TrimSpace(reviewSlice.ID) != sliceID ||
		strings.TrimSpace(reviewSlice.LastScanRunID) != run.ID ||
		reviewSlice.Status != reviewSliceStatusPending {
		return false
	}
	return metav1.IsControlledBy(sourceTask, scan)
}

func reviewRetryTaskMismatch(existing, desired *corev1alpha1.Task) string {
	if existing == nil || desired == nil {
		return "missing task"
	}
	for key, value := range desired.Labels {
		if existing.Labels[key] != value {
			return fmt.Sprintf("label %s differs", key)
		}
	}
	if existing.Annotations[labels.AnnotationSecurityReviewAttempt] != strconv.Itoa(securityReviewRetryAttempt) {
		return "review attempt annotation differs"
	}
	existingOwner := metav1.GetControllerOf(existing)
	desiredOwner := metav1.GetControllerOf(desired)
	if existingOwner == nil || desiredOwner == nil || existingOwner.UID != desiredOwner.UID {
		return "controller owner differs"
	}
	have := taskSpecWithServerDefaults(existing.Spec)
	want := taskSpecWithServerDefaults(desired.Spec)
	if have.Prompt != want.Prompt {
		return fmt.Sprintf("prompt differs (existing sha256 %.12x len %d, desired sha256 %.12x len %d)", sha256.Sum256([]byte(have.Prompt)), len(have.Prompt), sha256.Sum256([]byte(want.Prompt)), len(want.Prompt))
	}
	have.Prompt, want.Prompt = "", ""
	if paths := specFieldDiffPaths(have, want, reviewRetryMismatchPathLimit); len(paths) > 0 {
		return "spec differs at " + strings.Join(paths, ", ")
	}
	return "unknown difference"
}

const reviewRetryMismatchPathLimit = 8

func specFieldDiffPaths(have, want any, limit int) []string {
	var haveTree, wantTree any
	haveJSON, err := json.Marshal(have)
	if err != nil {
		return []string{"(unserialisable existing spec)"}
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		return []string{"(unserialisable desired spec)"}
	}
	if err := json.Unmarshal(haveJSON, &haveTree); err != nil {
		return []string{"(unserialisable existing spec)"}
	}
	if err := json.Unmarshal(wantJSON, &wantTree); err != nil {
		return []string{"(unserialisable desired spec)"}
	}
	var paths []string
	collectJSONDiffPaths("", haveTree, wantTree, &paths)
	sort.Strings(paths)
	if limit > 0 && len(paths) > limit {
		paths = append(paths[:limit:limit], "…")
	}
	return paths
}

func collectJSONDiffPaths(prefix string, have, want any, paths *[]string) {
	haveMap, haveIsMap := have.(map[string]any)
	wantMap, wantIsMap := want.(map[string]any)
	if haveIsMap && wantIsMap {
		keys := make(map[string]struct{})
		for key := range haveMap {
			keys[key] = struct{}{}
		}
		for key := range wantMap {
			keys[key] = struct{}{}
		}
		for key := range keys {
			child := key
			if prefix != "" {
				child = prefix + "." + key
			}
			haveChild, haveOK := haveMap[key]
			wantChild, wantOK := wantMap[key]
			if !haveOK || !wantOK {
				*paths = append(*paths, child)
				continue
			}
			collectJSONDiffPaths(child, haveChild, wantChild, paths)
		}
		return
	}
	haveList, haveIsList := have.([]any)
	wantList, wantIsList := want.([]any)
	if haveIsList && wantIsList {
		if len(haveList) != len(wantList) {
			*paths = append(*paths, prefix+" (length)")
			return
		}
		for i := range haveList {
			collectJSONDiffPaths(fmt.Sprintf("%s[%d]", prefix, i), haveList[i], wantList[i], paths)
		}
		return
	}
	if !reflect.DeepEqual(have, want) {
		if prefix == "" {
			prefix = "(root)"
		}
		*paths = append(*paths, prefix)
	}
}

func matchingReviewRetryTask(existing, desired *corev1alpha1.Task) bool {
	return desired != nil && desired.Annotations[labels.AnnotationSecurityReviewAttempt] == strconv.Itoa(securityReviewRetryAttempt) &&
		matchingRepositoryScanTask(existing, desired)
}

func matchingRepositoryScanTask(existing, desired *corev1alpha1.Task) bool {
	if existing == nil || desired == nil || existing.Namespace != desired.Namespace || existing.Name != desired.Name {
		return false
	}
	for key, value := range desired.Labels {
		if existing.Labels[key] != value {
			return false
		}
	}
	if existing.Annotations[labels.AnnotationSecurityReviewAttempt] != desired.Annotations[labels.AnnotationSecurityReviewAttempt] {
		return false
	}
	if existing.Annotations[labels.AnnotationSecurityValidationAttempt] != desired.Annotations[labels.AnnotationSecurityValidationAttempt] {
		return false
	}
	existingOwner := metav1.GetControllerOf(existing)
	desiredOwner := metav1.GetControllerOf(desired)
	if existingOwner == nil || desiredOwner == nil ||
		existingOwner.APIVersion != desiredOwner.APIVersion ||
		existingOwner.Kind != desiredOwner.Kind ||
		existingOwner.Name != desiredOwner.Name ||
		existingOwner.UID != desiredOwner.UID {
		return false
	}
	return apiequality.Semantic.DeepEqual(comparableRepositoryScanTaskSpec(existing.Spec), comparableRepositoryScanTaskSpec(desired.Spec))
}

func comparableRepositoryScanTaskSpec(spec corev1alpha1.TaskSpec) corev1alpha1.TaskSpec {
	spec = taskSpecWithServerDefaults(spec)
	spec.RequestedBy = nil
	spec.Transaction = nil
	if spec.Schedule == "" {
		spec.TimeZone = nil
		spec.ConcurrencyPolicy = ""
		spec.StartingDeadlineSeconds = nil
		spec.SuccessfulRunsHistoryLimit = nil
		spec.FailedRunsHistoryLimit = nil
		spec.Suspend = nil
	}
	return spec
}

func (r *RepositoryScanReconciler) runCanonicalFindings(ctx context.Context, scan *corev1alpha1.RepositoryScan, runID string) ([]*store.Finding, error) {
	var out []*store.Finding
	cursor := ""
	for {
		page, next, err := r.SecurityStore.ListFindings(ctx, store.FindingFilter{
			Namespace: scan.Namespace, RepositoryScan: scan.Name, ScanRunID: runID, Limit: 200, Cursor: cursor,
		})
		if err != nil {
			return nil, err
		}
		for i := range page {
			if page[i].ScanRunID == runID {
				out = append(out, &page[i])
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

func findingWithSharedAnchor(finding *store.Finding, kept []*store.Finding) *store.Finding {
	for _, role := range []string{"root_control", "sink"} {
		anchors := findingEvidenceWithRole(finding, role)
		if len(anchors) == 0 {
			continue
		}
		for _, candidate := range kept {
			if candidate == nil || candidate.ID == finding.ID || candidate.DuplicateOf != "" {
				continue
			}
			if role == "sink" {
				if len(findingEvidenceWithRole(candidate, "root_control")) > 0 {
					continue
				}
				if strings.TrimSpace(finding.Category) != "" && strings.TrimSpace(candidate.Category) != "" &&
					!findingSharedSinkCategoryMatches(finding.Category, candidate.Category) {
					continue
				}
			}
			for _, left := range anchors {
				for _, right := range findingEvidenceWithRole(candidate, role) {
					if left.Path == right.Path && findingRangesOverlap(left.StartLine, left.EndLine, right.StartLine, right.EndLine) {
						return candidate
					}
				}
			}
		}
		return nil
	}
	return nil
}

func findingSharedSinkCategoryMatches(left, right string) bool {
	leftTokens, rightTokens := findingIdentityTokens(left), findingIdentityTokens(right)
	if len(leftTokens) == 0 || len(rightTokens) == 0 {
		return false
	}
	leftCWEs, rightCWEs := findingCategoryCWEIDs(leftTokens), findingCategoryCWEIDs(rightTokens)
	if len(leftCWEs) > 0 && len(rightCWEs) > 0 {
		for cwe := range leftCWEs {
			if _, ok := rightCWEs[cwe]; ok {
				return true
			}
		}
		return false
	}
	leftTerms, rightTerms := findingCategoryTerms(leftTokens), findingCategoryTerms(rightTokens)
	return len(leftTerms) > 0 && slices.Equal(leftTerms, rightTerms)
}

func findingEvidenceWithRole(finding *store.Finding, role string) []store.FindingEvidenceRef {
	var out []store.FindingEvidenceRef
	for _, ref := range finding.Evidence {
		if ref.Role == role && ref.Path != "" {
			out = append(out, ref)
		}
	}
	return out
}

func capAcceptedFindingsForRun(scan *corev1alpha1.RepositoryScan, run *store.ScanRun, accepted []*store.Finding) ([]*store.Finding, []security.DroppedFindingDiagnostic) {
	if len(accepted) == 0 {
		return accepted, nil
	}
	limit := int(security.EffectiveMaxFindingsPerRun(scan))
	remaining := limit - run.AcceptedFindings
	if remaining >= len(accepted) {
		return accepted, nil
	}
	if remaining < 0 {
		remaining = 0
	}

	dropped := make([]security.DroppedFindingDiagnostic, 0, len(accepted)-remaining)
	for i, finding := range accepted[remaining:] {
		dropped = append(dropped, cappedFindingDiagnostic(remaining+i, finding, limit))
	}
	return accepted[:remaining], dropped
}

func cappedFindingDiagnostic(index int, finding *store.Finding, limit int) security.DroppedFindingDiagnostic {
	sample := map[string]string{}
	if finding != nil {
		if strings.TrimSpace(finding.Title) != "" {
			sample["title"] = finding.Title
		}
		if strings.TrimSpace(finding.Category) != "" {
			sample["category"] = finding.Category
		}
		if strings.TrimSpace(finding.Severity) != "" {
			sample["severity"] = finding.Severity
		}
	}
	return security.DroppedFindingDiagnostic{
		Index:  index,
		Reason: fmt.Sprintf("maxFindingsPerRun limit %d reached", limit),
		Sample: sample,
		Layer:  "cap",
	}
}

func (r *RepositoryScanReconciler) reviewSliceForTaskRun(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	sliceID string,
	runID string,
) (*store.ReviewSlice, bool, error) {
	if strings.TrimSpace(sliceID) == "" {
		return nil, false, nil
	}
	reviewSlice, err := r.SecurityStore.GetReviewSlice(ctx, scan.Namespace, scan.Name, sliceID)
	if err != nil {
		return nil, false, err
	}
	if reviewSlice.LastScanRunID != "" && reviewSlice.LastScanRunID != runID {
		return reviewSlice, true, nil
	}
	return reviewSlice, false, nil
}

type failedSliceCoverage struct {
	ids   map[string]struct{}
	files map[string]struct{}
}

type reviewedFileCoverage struct {
	runOrder   int
	reviewedAt time.Time
}

func (r *RepositoryScanReconciler) scanRunLineageOrder(ctx context.Context, scan *corev1alpha1.RepositoryScan) (map[string]int, error) {
	var matchingIDs []string
	cursor := ""
	for {
		runs, next, err := r.SecurityStore.ListScanRuns(ctx, scan.Namespace, scan.Name, 200, cursor)
		if err != nil {
			return nil, err
		}
		for i := range runs {
			if security.ScanRunMatchesRepositoryScan(&runs[i], scan) {
				matchingIDs = append(matchingIDs, runs[i].ID)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	order := make(map[string]int, len(matchingIDs))
	total := len(matchingIDs)
	for i, id := range matchingIDs {
		order[id] = total - i
	}
	return order, nil
}

func sliceReviewedTimestamp(slice store.ReviewSlice) time.Time {
	if slice.LastReviewedAt != nil && !slice.LastReviewedAt.IsZero() {
		return *slice.LastReviewedAt
	}
	return slice.UpdatedAt
}

func reviewedSliceSupersedesUnresolved(reviewed reviewedFileCoverage, unresolved store.ReviewSlice, lineageOrder map[string]int) bool {
	if reviewed.runOrder > 0 {
		if unresolved.LastScanRunID == "" {
			return !reviewed.reviewedAt.Before(unresolved.UpdatedAt)
		}
		unresolvedOrder, ok := lineageOrder[unresolved.LastScanRunID]
		if !ok {
			return true
		}
		return reviewed.runOrder > unresolvedOrder
	}
	if !reviewed.reviewedAt.IsZero() && reviewed.reviewedAt.After(unresolved.UpdatedAt) {
		return true
	}
	return false
}

func recordReviewedSliceCoverage(
	reviewedFiles map[string]reviewedFileCoverage,
	slice store.ReviewSlice,
	lineageOrder map[string]int,
) {
	if len(slice.ChangedFiles) > 0 || len(slice.ChangedLineRanges) > 0 {
		return
	}
	runOrder := 0
	if slice.LastScanRunID != "" {
		var ok bool
		runOrder, ok = lineageOrder[slice.LastScanRunID]
		if !ok {
			return
		}
	}
	cov := reviewedFileCoverage{
		runOrder:   runOrder,
		reviewedAt: sliceReviewedTimestamp(slice),
	}
	for _, f := range slice.OwnedFiles {
		normalized := normalizeRepoPath(f.Path)
		if normalized == "" {
			continue
		}
		prev, exists := reviewedFiles[normalized]
		if !exists || cov.runOrder > prev.runOrder || (cov.runOrder == prev.runOrder && cov.reviewedAt.After(prev.reviewedAt)) {
			reviewedFiles[normalized] = cov
		}
	}
}

func (r *RepositoryScanReconciler) listFailedReviewSliceCoverage(ctx context.Context, scan *corev1alpha1.RepositoryScan) (failedSliceCoverage, error) {
	result := failedSliceCoverage{
		ids:   make(map[string]struct{}),
		files: make(map[string]struct{}),
	}
	lineageOrder, err := r.scanRunLineageOrder(ctx, scan)
	if err != nil {
		return failedSliceCoverage{}, err
	}
	reviewedFiles := make(map[string]reviewedFileCoverage)
	var unresolved []store.ReviewSlice
	cursor := ""
	for {
		page, next, err := r.SecurityStore.ListReviewSlices(ctx, store.ReviewSliceFilter{
			Namespace:      scan.Namespace,
			RepositoryScan: scan.Name,
			Limit:          200,
			Cursor:         cursor,
		})
		if err != nil {
			return failedSliceCoverage{}, err
		}
		for i := range page {
			slice := page[i]
			switch slice.Status {
			case reviewSliceStatusReviewed, reviewSliceStatusCompleted:
				recordReviewedSliceCoverage(reviewedFiles, slice, lineageOrder)
			case reviewSliceStatusFailed, reviewSliceStatusPending:
				if slice.LastScanRunID != "" {
					if _, ok := lineageOrder[slice.LastScanRunID]; !ok {
						continue
					}
				}
				unresolved = append(unresolved, slice)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	for i := range unresolved {
		slice := unresolved[i]
		hasUncoveredFile := false
		for _, f := range slice.OwnedFiles {
			normalized := normalizeRepoPath(f.Path)
			if normalized == "" {
				continue
			}
			if reviewed, covered := reviewedFiles[normalized]; covered && reviewedSliceSupersedesUnresolved(reviewed, slice, lineageOrder) {
				continue
			}
			result.files[normalized] = struct{}{}
			hasUncoveredFile = true
		}
		if len(slice.OwnedFiles) == 0 || hasUncoveredFile {
			result.ids[slice.ID] = struct{}{}
		}
	}
	return result, nil
}

func (r *RepositoryScanReconciler) loadFailedSlicesForIncremental(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	incrementalSelection bool,
) (failedSliceCoverage, error) {
	if !incrementalSelection {
		return failedSliceCoverage{}, nil
	}
	return r.listFailedReviewSliceCoverage(ctx, scan)
}

func sliceRequiresRecovery(slice store.ReviewSlice, failedSlices failedSliceCoverage) bool {
	if _, previouslyFailed := failedSlices.ids[slice.ID]; previouslyFailed {
		return true
	}
	return reviewSliceMatchesChangedFiles(slice, failedSlices.files)
}

func applyIncrementalSliceSelection(
	slice *store.ReviewSlice,
	changedFiles map[string]struct{},
	failedSlices failedSliceCoverage,
) (skipped bool, recovery bool) {
	if sliceRequiresRecovery(*slice, failedSlices) {
		slice.Status = reviewSliceStatusPending
		slice.ChangedFiles = nil
		slice.ChangedLineRanges = nil
		return false, true
	}
	if reviewSliceMatchesChangedFiles(*slice, changedFiles) {
		slice.Status = reviewSliceStatusPending
		return false, false
	}
	slice.Status = reviewSliceStatusSkipped
	return true, false
}

func prepareMapperReviewSliceSelection(
	slice *store.ReviewSlice,
	artifact *security.ReviewSlicesArtifact,
	changedFiles map[string]struct{},
	failedSlices failedSliceCoverage,
	incrementalSelection bool,
	annotateChangedMetadata bool,
) (skipped bool, recovery bool) {
	if annotateChangedMetadata {
		attachChangedMetadataToReviewSlice(slice, artifact.ChangedFiles, artifact.ChangedLineRanges)
	}
	if incrementalSelection {
		return applyIncrementalSliceSelection(slice, changedFiles, failedSlices)
	}
	if annotateChangedMetadata && sliceRequiresRecovery(*slice, failedSlices) {
		slice.ChangedFiles = nil
		slice.ChangedLineRanges = nil
		return false, true
	}
	return false, false
}

func (r *RepositoryScanReconciler) ingestMapperTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, run *store.ScanRun) error {
	if terminalScanRunPhase(run.Phase) {
		return nil
	}
	fail := func(message string) error {
		return r.applyScanTaskIngestion(ctx, scan, task, run, func(_ *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
			current.ErrorMessage = message
			return nil
		})
	}
	if task.Status.Phase != corev1alpha1.TaskPhaseSucceeded {
		return fail(r.pipelineTaskFailureSummary(ctx, task))
	}
	artifact, validationProblem, err := r.loadReviewSlicesArtifact(ctx, task)
	if err != nil {
		return err
	}
	if validationProblem != "" {
		return fail("mapper stage failed: " + validationProblem)
	}
	if artifact == nil {
		return fail("mapper stage failed: " + repositoryScanArtifactStoreNotConfigured)
	}
	changedFiles := changedFileSet(artifact.ChangedFiles)
	incrementalSelection := run.Mode == scanModeIncremental && artifact.ChangedFilesComputed
	annotateChangedMetadata := artifact.ChangedFilesComputed && (run.Mode == scanModeIncremental || run.Mode == scanModeManual)
	skippedSlices := 0
	preparedSlices := make([]store.ReviewSlice, 0, len(artifact.Slices))
	failedSlices, err := r.loadFailedSlicesForIncremental(ctx, scan, incrementalSelection || annotateChangedMetadata)
	if err != nil {
		return err
	}
	dismissedFeedback, err := r.collectDismissedFeedbackForRun(ctx, scan, run)
	if err != nil {
		return err
	}
	for i := range artifact.Slices {
		slice := artifact.Slices[i]
		slice.Namespace = scan.Namespace
		slice.RepositoryScan = scan.Name
		slice.LastScanRunID = run.ID
		skipped, recoverySlice := prepareMapperReviewSliceSelection(
			&slice,
			artifact,
			changedFiles,
			failedSlices,
			incrementalSelection,
			annotateChangedMetadata,
		)
		if skipped {
			skippedSlices++
		}
		contextJSON, contextHash, contextProblem, err := r.loadMapperReviewContext(ctx, task, slice.ID, dismissedFeedback, recoverySlice)
		if err != nil {
			return err
		}
		if contextProblem != "" {
			return fail("mapper stage failed: " + contextProblem)
		}
		slice.ReviewContextJSON = contextJSON
		slice.ReviewContextHash = contextHash
		preparedSlices = append(preparedSlices, slice)
	}
	return r.applyScanTaskIngestionWithCallback(ctx, scan, task, run, func(tx *RepositoryScanReconciler, current *store.ScanRun, _ *store.ScanTaskIngestion) error {
		for i := range preparedSlices {
			slice := &preparedSlices[i]
			if err := tx.preserveCurrentRunReviewSliceTerminalState(ctx, scan, slice); err != nil {
				return err
			}
			if err := tx.SecurityStore.UpsertReviewSlice(ctx, slice); err != nil {
				return err
			}
		}
		clearRunError(current)
		if artifact.BaseCommit != "" {
			current.BaseCommit = artifact.BaseCommit
		}
		if artifact.HeadCommit != "" {
			current.HeadCommit = artifact.HeadCommit
		}
		if current.PolicyDigest == "" {
			current.PolicyDigest = security.ScannerPolicyDigest(security.ScannerPolicy{})
		}
		if current.IdempotencyKey == "" {
			current.IdempotencyKey = security.ScanRunIdempotencyKey(scan.Namespace, scan.Name, current.Mode, current.BaseCommit, current.HeadCommit, scan.Spec.SubPath, current.PolicyDigest)
		}
		current.SliceCount = len(artifact.Slices)
		current.SkippedSliceCount = skippedSlices
		switch {
		case incrementalSelection && skippedSlices == len(artifact.Slices):
			current.Summary = fmt.Sprintf("Threat model generated; no review slices matched %d changed files", len(artifact.ChangedFiles))
		case incrementalSelection:
			current.Summary = fmt.Sprintf(
				"Threat model generated; deterministic mapper selected %d/%d review slices from %d changed files",
				len(artifact.Slices)-skippedSlices,
				len(artifact.Slices),
				len(artifact.ChangedFiles),
			)
		case current.Mode == scanModeIncremental && artifact.ChangedFilesError != "":
			current.Summary = fmt.Sprintf("Threat model generated; deterministic mapper produced %d review slices after changed-file selection failed", len(artifact.Slices))
		default:
			current.Summary = fmt.Sprintf("Threat model generated; deterministic mapper produced %d review slices", len(artifact.Slices))
		}
		return nil
	}, func(_ *store.ScanRun) {
		for range skippedSlices {
			metrics.RecordSecurityReviewSlice(reviewSliceStatusSkipped)
		}
	})
}

func (r *RepositoryScanReconciler) preserveCurrentRunReviewSliceTerminalState(ctx context.Context, scan *corev1alpha1.RepositoryScan, slice *store.ReviewSlice) error {
	if slice == nil || strings.TrimSpace(slice.ID) == "" || strings.TrimSpace(slice.LastScanRunID) == "" {
		return nil
	}
	existing, err := r.SecurityStore.GetReviewSlice(ctx, scan.Namespace, scan.Name, slice.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if existing.LastScanRunID != slice.LastScanRunID || !terminalReviewSliceStatus(existing.Status) {
		return nil
	}
	slice.Status = existing.Status
	slice.LastReviewedAt = existing.LastReviewedAt
	return nil
}

func terminalReviewSliceStatus(status string) bool {
	switch status {
	case reviewSliceStatusReviewed, reviewSliceStatusFailed, reviewSliceStatusCompleted:
		return true
	default:
		return false
	}
}

func (r *RepositoryScanReconciler) ingestScanTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task) error {
	run, err := r.getScanRunForTask(ctx, scan, task)
	if err != nil {
		return err
	}

	identity := scanTaskIngestionIdentity(scan, task)
	ingestion, err := r.SecurityStore.GetScanTaskIngestion(ctx, identity)
	if err == nil {
		return r.finishScanTaskIngestion(ctx, scan, ingestion)
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if terminalScanRunPhase(run.Phase) {
		return nil
	}

	switch taskSecurityStage(task) {
	case security.StageThreatModel:
		return r.ingestThreatModelTask(ctx, scan, task, run)
	case security.StageMapper:
		return r.ingestMapperTask(ctx, scan, task, run)
	case security.StageReview:
		return r.ingestReviewTask(ctx, scan, task, run)
	default:
		return nil
	}
}

func (r *RepositoryScanReconciler) ingestValidationTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task) error {
	findingID := task.Labels[labels.LabelSecurityFindingID]
	if findingID == "" {
		return nil
	}

	finding, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, findingID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	taskScanRunID := strings.TrimSpace(task.Labels[labels.LabelSecurityScanID])
	if taskScanRunID != "" && taskScanRunID != strings.TrimSpace(finding.ScanRunID) {
		return nil
	}
	if task.Status.Phase == corev1alpha1.TaskPhaseCancelled &&
		(finding.ValidationStatus != findingValidationStatusPending || !isOwnedValidationRetryTask(scan, task, finding)) {
		return nil
	}
	var canonical *store.Finding
	if finding.DuplicateOf != "" {
		canonical, err = r.canonicalFindingForUpdate(ctx, scan, finding)
		if err != nil {
			return err
		}
		if taskScanRunID == "" || taskScanRunID != strings.TrimSpace(canonical.ScanRunID) {
			return nil
		}
	}

	previousValidationStatus := finding.ValidationStatus
	previousValidationJSON := finding.ValidationJSON

	if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		return r.ingestSucceededValidationTask(ctx, scan, task, finding, canonical, previousValidationStatus, previousValidationJSON)
	}
	if retried, retryErr := r.retryValidationTaskIfEligible(ctx, scan, task, finding); retryErr != nil {
		return retryErr
	} else if retried {
		return nil
	}
	if task.Status.Phase == corev1alpha1.TaskPhaseCancelled {
		recordValidationError(finding, "automatic validation retry was cancelled")
	} else {
		recordValidationError(finding, r.pipelineTaskSummary(ctx, task, "validation task failed"))
	}
	if err := r.persistValidatedFinding(ctx, finding, canonical); err != nil {
		return err
	}
	persisted, err := r.SecurityStore.GetFinding(ctx, finding.Namespace, finding.ID)
	if err != nil {
		return err
	}
	if validationStatusChanged(previousValidationStatus, previousValidationJSON, persisted) {
		metrics.RecordSecurityValidationOutcome(persisted.ValidationStatus)
	}
	return nil
}

func (r *RepositoryScanReconciler) ingestSucceededValidationTask(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	finding, canonical *store.Finding,
	previousValidationStatus, previousValidationJSON string,
) error {
	validationProblem := validationTaskBindingProblem(task, finding)
	policy, policyErr := security.LoadScannerPolicy(ctx, r.Client, scan.Namespace, scan.Spec)
	if policyErr != nil {
		return policyErr
	}
	var artifact *security.ValidationArtifact
	if validationProblem == "" {
		result, resultProblem, err := r.loadAgentTaskResult(ctx, task)
		if err != nil {
			return err
		}
		validationProblem = resultProblem
		if validationProblem == "" {
			artifact, err = security.ParseValidationResult(result, security.ValidationResultExpectation{
				Binding: security.AgentResultBinding{
					RepositoryScan: scan.Name,
					ScanID:         finding.ScanRunID,
					PolicyDigest:   policy.Digest,
				},
				Finding: finding,
			})
			if err != nil {
				validationProblem = err.Error()
			}
		}
	}
	var validationMetricStatus string
	if validationProblem != "" {
		if retried, retryErr := r.retryValidationTaskIfEligible(ctx, scan, task, finding); retryErr != nil {
			return retryErr
		} else if retried {
			return nil
		}
		if r.shouldLogRejectedValidation(scan, task.UID) {
			log.FromContext(ctx).Info("Validation result was rejected; a prior validation outcome is kept if the finding has one",
				"task", task.Name, "finding", finding.ID,
				"reason", boundACPStatusMessage(repositoryMonitorReviewContextSanitize(validationProblem)))
		}
		recordValidationError(finding, validationProblem)
		validationMetricStatus = findingValidationStatusError
	} else if artifact != nil {
		pendingPoC, pocErr := r.reconcileValidationPoC(ctx, scan, task, finding, canonical, artifact)
		if pocErr != nil {
			return pocErr
		}
		if pendingPoC {
			return nil
		}
		if err := applyValidationArtifactOutcome(finding, task.Name, artifact); err != nil {
			return err
		}
		validationMetricStatus = finding.ValidationStatus
	}
	if err := r.persistValidatedFinding(ctx, finding, canonical); err != nil {
		return err
	}
	persisted, err := r.SecurityStore.GetFinding(ctx, finding.Namespace, finding.ID)
	if err != nil {
		return err
	}
	if validationMetricStatus != "" && validationStatusChanged(previousValidationStatus, previousValidationJSON, persisted) {
		metrics.RecordSecurityValidationOutcome(persisted.ValidationStatus)
		return r.reflectOperationalNotesAfterValidation(ctx, scan, finding.ScanRunID)
	}
	return nil
}

func securityValidationAttempt(task *corev1alpha1.Task) (int, bool) {
	if task == nil {
		return 0, false
	}
	value := strings.TrimSpace(task.Annotations[labels.AnnotationSecurityValidationAttempt])
	switch value {
	case "":
		return securityValidationInitialAttempt, true
	case strconv.Itoa(securityValidationInitialAttempt):
		return securityValidationInitialAttempt, true
	case strconv.Itoa(securityValidationRetryAttempt):
		return securityValidationRetryAttempt, true
	default:
		return 0, false
	}
}

func (r *RepositoryScanReconciler) retryValidationTaskIfEligible(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, finding *store.Finding) (bool, error) {
	if r.Client == nil || r.Scheme == nil || scan == nil || task == nil || finding == nil {
		return false, nil
	}
	if task.Name != security.AutoValidationTaskName(scan.Name, finding.ID, finding.ScanRunID) {
		return false, nil
	}
	attempt, validAttempt := securityValidationAttempt(task)
	if !validAttempt || attempt != securityValidationInitialAttempt {
		return false, nil
	}
	retryName := security.AutoValidationRetryTaskName(scan.Name, finding.ID, finding.ScanRunID, securityValidationRetryAttempt)
	var existing corev1alpha1.Task
	err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: scan.Namespace, Name: retryName}, &existing)
	if err == nil {
		return isOwnedValidationRetryTask(scan, &existing, finding), nil
	}
	if !apierrors.IsNotFound(err) {
		return false, err
	}
	if (finding.ValidationStatus != findingValidationStatusPending && finding.ValidationStatus != "") || hasTerminalValidationOutcome(finding) {
		return false, nil
	}
	targetScan, err := repositoryScanWithFrozenWorkspaceTarget(scan, effectiveWorkspace(task))
	if err != nil {
		return false, nil
	}
	if err := r.ensureValidationTaskAttempt(ctx, targetScan, finding, nil, securityValidationRetryAttempt); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func isOwnedValidationRetryTask(scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, finding *store.Finding) bool {
	if scan == nil || task == nil || finding == nil || !metav1.IsControlledBy(task, scan) {
		return false
	}
	attempt, validAttempt := securityValidationAttempt(task)
	if !validAttempt || attempt != securityValidationRetryAttempt {
		return false
	}
	return task.Name == security.AutoValidationRetryTaskName(scan.Name, finding.ID, finding.ScanRunID, attempt) &&
		task.Spec.Type == corev1alpha1.TaskTypeAgent &&
		task.Labels[labels.LabelCreatedBy] == repositorySecurityTaskCreator &&
		validationTaskBindingProblem(task, finding) == "" &&
		task.Labels[labels.LabelSecurityTarget] == labels.SelectorValue(scan.Name) &&
		task.Labels[labels.LabelSecurityScanID] == finding.ScanRunID &&
		task.Labels[labels.LabelSecurityStage] == security.StageValidation &&
		task.Labels[labels.LabelSecurityFindingID] == finding.ID
}

func hasTerminalValidationOutcome(finding *store.Finding) bool {
	if finding == nil {
		return false
	}
	var prior struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(finding.ValidationJSON), &prior) != nil {
		return false
	}
	switch strings.TrimSpace(prior.Status) {
	case findingValidationStatusValidated, findingValidationStatusFailed, findingValidationStatusSkipped:
		return true
	default:
		return false
	}
}

func applyValidationArtifactOutcome(finding *store.Finding, taskName string, artifact *security.ValidationArtifact) error {
	if receipt := artifact.PoCVerification; receipt != nil {
		if receipt.ControlPassed != nil && !*receipt.ControlPassed {
			receipt.Status = pocVerifyStatusSkipped
		}
		if receipt.Status == pocVerifyStatusSkipped {
			receipt.PoCTriggered = nil
		}
	}
	artifact.VerificationClass = security.DeriveValidationVerificationClass(artifact)
	finding.ValidationStatus = strings.TrimSpace(artifact.Status)
	if artifact.VerificationClass == security.VerificationClassPoCFailed && finding.ValidationStatus == findingValidationStatusValidated {
		finding.ValidationStatus = findingValidationStatusFailed
		artifact.Status = findingValidationStatusFailed
	}
	data, err := json.Marshal(artifact)
	if err != nil {
		return err
	}
	finding.ValidationJSON = string(data)
	applyValidatedRatings(finding)
	for _, ref := range artifact.Evidence {
		ref.TaskName = taskName
		finding.Evidence = mergeEvidenceRefs(finding.Evidence, ref)
	}
	return nil
}

func validationTaskBindingProblem(task *corev1alpha1.Task, finding *store.Finding) string {
	if strings.TrimSpace(task.Labels[labels.LabelSecurityScanID]) != strings.TrimSpace(finding.ScanRunID) {
		return "validation task scan identity does not match finding"
	}
	expectedCommit := strings.TrimSpace(finding.CommitSHA)
	if expectedCommit == "" || store.ValidateGitObjectID("finding commit", expectedCommit) != nil {
		return ""
	}
	if task.Spec.Workspace == nil {
		return "validation task workspace is missing"
	}
	if actualRef := strings.TrimSpace(task.Spec.Workspace.Ref); actualRef != expectedCommit {
		return "validation task workspace commit does not match finding commit"
	}
	return ""
}

func (r *RepositoryScanReconciler) persistValidatedFinding(ctx context.Context, finding, canonical *store.Finding) error {
	if finding.DuplicateOf == "" {
		return r.SecurityStore.UpsertFinding(ctx, finding)
	}
	if err := r.SecurityStore.UpsertFinding(ctx, finding); err != nil {
		return err
	}
	mergeFindingValidationResult(canonical, finding)
	return r.SecurityStore.UpsertFinding(ctx, canonical)
}

func recordValidationError(finding *store.Finding, summary string) {
	var prior struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(finding.ValidationJSON), &prior) == nil {
		switch status := strings.TrimSpace(prior.Status); status {
		case findingValidationStatusValidated, findingValidationStatusFailed, findingValidationStatusSkipped:
			finding.ValidationStatus = status
			return
		}
	}
	finding.ValidationStatus = findingValidationStatusError
	data, _ := json.Marshal(security.ValidationArtifact{
		Version: 1, FindingID: finding.ID, Status: findingValidationStatusError, Summary: summary,
	})
	finding.ValidationJSON = string(data)
}

func (r *RepositoryScanReconciler) canonicalFindingForUpdate(ctx context.Context, scan *corev1alpha1.RepositoryScan, finding *store.Finding) (*store.Finding, error) {
	current := finding
	seen := map[string]struct{}{finding.ID: {}}
	for strings.TrimSpace(current.DuplicateOf) != "" {
		canonicalID := strings.TrimSpace(current.DuplicateOf)
		if _, duplicate := seen[canonicalID]; duplicate {
			return nil, fmt.Errorf("finding duplicate chain contains a cycle at %s", canonicalID)
		}
		seen[canonicalID] = struct{}{}
		canonical, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, canonicalID)
		if err != nil {
			return nil, err
		}
		if canonical.RepositoryScan != scan.Name {
			return nil, fmt.Errorf("finding duplicate %s points outside repository scan %s", current.ID, scan.Name)
		}
		current = canonical
	}
	return current, nil
}

func mergeFindingValidationResult(target, source *store.Finding) {
	if target == nil || source == nil {
		return
	}
	target.Evidence = mergeEvidenceRefs(target.Evidence, source.Evidence...)
	mergeFindingValidationState(target, source)
}

func mergeFindingValidationState(target, source *store.Finding) {
	if target == nil || source == nil {
		return
	}
	if (source.ValidationStatus == findingValidationStatusPending ||
		source.ValidationStatus == findingValidationStatusError) &&
		strings.TrimSpace(source.ScanRunID) != strings.TrimSpace(target.ScanRunID) {
		return
	}
	if findingValidationStatusRank(source.ValidationStatus) < findingValidationStatusRank(target.ValidationStatus) &&
		!sourcePoCFailedDemotesTarget(target, source) {
		return
	}
	target.ValidationStatus = source.ValidationStatus
	target.ValidationJSON = validationJSONForFinding(source.ValidationJSON, target.ID)
	applyValidatedRatings(target)
}

func sourcePoCFailedDemotesTarget(target, source *store.Finding) bool {
	if target == nil || source == nil || strings.TrimSpace(source.ValidationJSON) == "" {
		return false
	}
	targetRun := strings.TrimSpace(target.ScanRunID)
	sourceRun := strings.TrimSpace(source.ScanRunID)
	if targetRun == "" || sourceRun == "" || targetRun != sourceRun {
		return false
	}
	targetCommit := strings.TrimSpace(target.CommitSHA)
	if targetCommit == "" {
		return false
	}
	var artifact security.ValidationArtifact
	if json.Unmarshal([]byte(source.ValidationJSON), &artifact) != nil {
		return false
	}
	if security.DeriveValidationVerificationClass(&artifact) != security.VerificationClassPoCFailed {
		return false
	}
	if artifact.PoCVerification == nil {
		return false
	}
	receiptCommit := strings.TrimSpace(artifact.PoCVerification.CommitSHA)
	return receiptCommit != "" && strings.EqualFold(receiptCommit, targetCommit)
}

func applyValidatedRatings(finding *store.Finding) {
	var artifact security.ValidationArtifact
	if json.Unmarshal([]byte(finding.ValidationJSON), &artifact) != nil {
		return
	}
	severity, confidence := artifact.CalibratedRatings()
	if severity != "" {
		finding.Severity = severity
	}
	if confidence != "" {
		finding.Confidence = confidence
	}
}

func validationJSONForFinding(raw, findingID string) string {
	var artifact security.ValidationArtifact
	if err := json.Unmarshal([]byte(raw), &artifact); err != nil || strings.TrimSpace(artifact.FindingID) == "" {
		return raw
	}
	artifact.FindingID = findingID
	data, err := json.Marshal(artifact)
	if err != nil {
		return raw
	}
	return string(data)
}

func findingValidationStatusRank(status string) int {
	switch strings.TrimSpace(status) {
	case findingValidationStatusValidated:
		return 6
	case findingValidationStatusFailed:
		return 5
	case findingValidationStatusSkipped:
		return 4
	case findingValidationStatusError:
		return 3
	case findingValidationStatusPending:
		return 2
	case "unvalidated":
		return 1
	default:
		return 0
	}
}

type patchVerificationResult struct {
	diffArtifact    string
	summaryArtifact string
	summary         *security.PatchSummaryArtifact
}

type securityPatchPublicationReceipt struct {
	branch      string
	prNumber    int
	prURL       string
	publication *store.PatchPublicationEvidence
}

func patchArtifactNames(findingID string) (string, string) {
	return fmt.Sprintf("security-patch-%s.diff", findingID), fmt.Sprintf("security-patch-%s.json", findingID)
}

func patchTaskRequiresArtifactVerification(task *corev1alpha1.Task, findingID string) bool {
	return task != nil && strings.TrimSpace(findingID) != ""
}

func (r *RepositoryScanReconciler) verifyPatchTaskArtifacts(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, findingID string) (patchVerificationResult, string, error) {
	if r.ArtifactStore == nil {
		return patchVerificationResult{}, repositoryScanArtifactStoreNotConfigured, nil
	}

	diffName, summaryName := patchArtifactNames(findingID)
	diffData, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: diffName})
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		return patchVerificationResult{}, fmt.Sprintf("%s is missing", diffName), nil
	default:
		return patchVerificationResult{}, "", err
	}
	summaryData, _, err := r.ArtifactStore.GetArtifact(ctx, store.ArtifactKey{Owner: store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)}, Filename: summaryName})
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		return patchVerificationResult{}, fmt.Sprintf("%s is missing", summaryName), nil
	default:
		return patchVerificationResult{}, "", err
	}

	if len(summaryData) > security.MaxPatchSummaryArtifactBytes {
		return patchVerificationResult{}, fmt.Sprintf("%s exceeds %d bytes", summaryName, security.MaxPatchSummaryArtifactBytes), nil
	}
	var rawSummary security.PatchSummaryArtifact
	if err := json.Unmarshal(summaryData, &rawSummary); err != nil {
		return patchVerificationResult{}, fmt.Sprintf("%s is invalid JSON: %v", summaryName, err), nil
	}
	if rawSummary.SchemaVersion != security.SchemaVersionPatchSummary {
		return patchVerificationResult{}, fmt.Sprintf("%s has unsupported schemaVersion %d", summaryName, rawSummary.SchemaVersion), nil
	}
	if strings.TrimSpace(rawSummary.FindingID) != findingID {
		return patchVerificationResult{}, fmt.Sprintf("%s findingId does not match finding", summaryName), nil
	}
	summary, err := security.NormalizePatchSummaryArtifact(rawSummary)
	if err != nil {
		return patchVerificationResult{}, fmt.Sprintf("%s is invalid: %v", summaryName, err), nil
	}
	if strings.TrimSpace(string(diffData)) == "" {
		return patchVerificationResult{}, "patch diff artifact is empty", nil
	}
	patchFiles, err := repositoryMonitorPathsFromPatch(string(diffData))
	if err != nil {
		return patchVerificationResult{}, fmt.Sprintf("%s is not a canonical git diff: %v", diffName, err), nil
	}
	if !sameStringSet(rootRelativePatchSummaryFiles(summary.ChangedFiles, scan), patchFiles) {
		return patchVerificationResult{}, "patch summary changedFiles do not match the patch diff", nil
	}
	return patchVerificationResult{diffArtifact: diffName, summaryArtifact: summaryName, summary: summary}, "", nil
}

func rootRelativePatchSummaryFiles(files []string, scan *corev1alpha1.RepositoryScan) []string {
	subPath := ""
	if scan != nil {
		subPath = strings.Trim(strings.TrimSpace(strings.ReplaceAll(scan.Spec.SubPath, "\\", "/")), "/")
	}
	if subPath == "" || subPath == "." || !security.SafeRepoPath(subPath) {
		return files
	}

	out := make([]string, 0, len(files))
	for _, file := range files {
		normalized := normalizeRepoPath(file)
		for strings.HasPrefix(normalized, "./") {
			normalized = strings.TrimPrefix(normalized, "./")
		}
		if normalized == "" || normalized == subPath || strings.HasPrefix(normalized, subPath+"/") || strings.HasPrefix(normalized, "/") {
			out = append(out, normalized)
			continue
		}
		out = append(out, subPath+"/"+normalized)
	}
	return out
}

func sameStringSet(left, right []string) bool {
	normalize := func(values []string) []string {
		out := make([]string, 0, len(values))
		seen := map[string]struct{}{}
		for _, value := range values {
			value = strings.TrimSpace(strings.ReplaceAll(value, "\\", "/"))
			if value == "" {
				continue
			}
			if _, ok := seen[value]; ok {
				continue
			}
			seen[value] = struct{}{}
			out = append(out, value)
		}
		slices.Sort(out)
		return out
	}
	left = normalize(left)
	right = normalize(right)
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

//nolint:gocyclo // Keeping the durable publication tuple checks together makes this fail-closed trust boundary auditable.
func (r *RepositoryScanReconciler) verifiedSecurityPatchPublication(
	ctx context.Context,
	scan *corev1alpha1.RepositoryScan,
	task *corev1alpha1.Task,
	requestedBranch string,
) (securityPatchPublicationReceipt, string, error) {
	if scan == nil || task == nil || task.Spec.Workspace == nil {
		return securityPatchPublicationReceipt{}, "governed publication workspace is missing", nil
	}
	workspace := task.Spec.Workspace
	if task.Spec.Type != corev1alpha1.TaskTypeAgent || workspace.Intent != corev1alpha1.WorkspaceIntentWrite || !workspace.CreatePR {
		return securityPatchPublicationReceipt{}, "patch task did not request governed pull request publication", nil
	}
	requestedBranch = strings.TrimSpace(requestedBranch)
	if requestedBranch == "" || strings.TrimSpace(workspace.PushBranch) != requestedBranch {
		return securityPatchPublicationReceipt{}, "patch publication branch does not match the requested branch", nil
	}
	expectedPublicationRepo := security.CanonicalRepositoryCloneURL(scan.Spec.ForkRepo)
	if expectedPublicationRepo == "" {
		expectedPublicationRepo = security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL)
	}
	if security.CanonicalRepositoryCloneURL(workspace.GitRepo) != security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL) ||
		security.CanonicalRepositoryCloneURL(workspace.PublicationGitRepo) != expectedPublicationRepo {
		return securityPatchPublicationReceipt{}, "patch publication repositories do not match the repository scan", nil
	}
	expectedBase := strings.TrimPrefix(strings.TrimSpace(scan.Spec.PRBaseBranch), "refs/heads/")
	if expectedBase == "" {
		expectedBase = strings.TrimPrefix(strings.TrimSpace(security.EffectiveBranch(scan)), "refs/heads/")
	}
	if expectedBase == "" || strings.TrimPrefix(strings.TrimSpace(workspace.PRBaseBranch), "refs/heads/") != expectedBase {
		return securityPatchPublicationReceipt{}, "patch pull request base branch does not match the repository scan", nil
	}
	if r.PublicationStore == nil {
		return securityPatchPublicationReceipt{}, "publication store is not configured", nil
	}
	if task.UID == "" || task.Status.Execution.Attempt < 1 || strings.TrimSpace(task.Status.Execution.PromptID) == "" {
		return securityPatchPublicationReceipt{}, "patch task publication identity is incomplete", nil
	}
	publicationID := publicationIDForTask(task)
	publication, err := r.PublicationStore.GetPublication(ctx, publicationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return securityPatchPublicationReceipt{}, "durable patch publication record is missing", nil
		}
		return securityPatchPublicationReceipt{}, "", err
	}
	if publication.ID != publicationID || publication.Namespace != task.Namespace || publication.TaskUID != string(task.UID) ||
		publication.Attempt != int64(task.Status.Execution.Attempt) || publication.PromptID != strings.TrimSpace(task.Status.Execution.PromptID) ||
		publication.SessionUID != "" {
		return securityPatchPublicationReceipt{}, "durable patch publication identity does not match the task", nil
	}
	sourceOwner, sourceRepo, err := security.ParseGitHubRepositoryURL(scan.Spec.RepoURL)
	if err != nil {
		return securityPatchPublicationReceipt{}, "repository scan source is not a canonical GitHub repository", nil
	}
	targetOwner, targetRepo, err := security.ParseGitHubRepositoryURL(expectedPublicationRepo)
	if err != nil {
		return securityPatchPublicationReceipt{}, "repository scan publication target is not a canonical GitHub repository", nil
	}
	sourceRepositoryID := "github.com/" + sourceOwner + "/" + sourceRepo
	targetRepositoryID := "github.com/" + targetOwner + "/" + targetRepo
	targetRef, err := canonicalWorkspaceBranchRef(requestedBranch)
	if err != nil {
		return securityPatchPublicationReceipt{}, "patch publication branch is invalid", nil
	}
	baseRef, err := canonicalWorkspaceBranchRef(expectedBase)
	if err != nil {
		return securityPatchPublicationReceipt{}, "patch pull request base branch is invalid", nil
	}
	if publication.State != store.PublicationVerifiedExact || publication.PreparedReceipt == nil || publication.PublishReceipt == nil ||
		publication.VerificationReceipt == nil || publication.PRIntent == nil || publication.PullRequestReceipt == nil {
		return securityPatchPublicationReceipt{}, "durable patch publication is not fully verified with a pull request", nil
	}
	prepared := publication.PreparedReceipt
	published := publication.PublishReceipt
	verification := publication.VerificationReceipt
	intent := publication.PRIntent
	receipt := publication.PullRequestReceipt
	if !strings.EqualFold(publication.SourceRepositoryID, sourceRepositoryID) ||
		!strings.EqualFold(publication.TargetRepositoryID, targetRepositoryID) || publication.TargetRef != targetRef ||
		publication.SourceRef != publication.SourceBaselineSHA || store.ValidateGitObjectID("patch source baseline", publication.SourceBaselineSHA) != nil ||
		store.ValidateCanonicalDigest("patch publication artifact digest", publication.ArtifactDigest) != nil {
		return securityPatchPublicationReceipt{}, "durable patch publication repository or source binding does not match the scan", nil
	}
	expectedRemote := strings.TrimSpace(workspace.ExpectedRemoteSHA)
	if expectedRemote == "" {
		if !publication.Baseline.Absent || publication.Baseline.SHA != "" {
			return securityPatchPublicationReceipt{}, "durable patch publication baseline does not match the absent requested branch", nil
		}
	} else if publication.Baseline.Absent || publication.Baseline.SHA != expectedRemote {
		return securityPatchPublicationReceipt{}, "durable patch publication baseline does not match the requested branch head", nil
	}
	if published.TargetRepositoryID != publication.TargetRepositoryID || published.TargetRef != publication.TargetRef ||
		!published.RemoteBefore.Equal(publication.Baseline) || published.ExpectedCommitSHA != prepared.CommitSHA ||
		verification.Outcome != store.PublicationVerifiedExact || verification.ExpectedCommitSHA != prepared.CommitSHA ||
		verification.ObservedRemote.Absent || verification.ObservedRemote.SHA != prepared.CommitSHA {
		return securityPatchPublicationReceipt{}, "durable patch publication receipts do not prove the exact remote head", nil
	}
	if !strings.EqualFold(intent.BaseRepositoryID, sourceRepositoryID) || intent.BaseRef != baseRef ||
		!strings.EqualFold(intent.HeadRepositoryID, targetRepositoryID) || intent.HeadRef != targetRef ||
		intent.PublicationGeneration != publication.Generation || intent.ExpectedHeadSHA != prepared.CommitSHA ||
		receipt.State != "Open" || receipt.HeadSHA != prepared.CommitSHA || receipt.HeadSHA != intent.ExpectedHeadSHA ||
		store.ValidateCanonicalDigest("patch pull request intent key", receipt.IntentKey) != nil {
		return securityPatchPublicationReceipt{}, "durable patch pull request receipt does not match the exact publication tuple", nil
	}
	prNumber, ok := pullRequestNumberFromForgeID(receipt.ForgeID)
	if !ok {
		return securityPatchPublicationReceipt{}, "durable patch pull request forge identity is invalid", nil
	}
	expectedURL := strings.TrimSuffix(strings.TrimSuffix(security.CanonicalRepositoryCloneURL(scan.Spec.RepoURL), "/"), ".git") +
		"/pull/" + strconv.FormatInt(prNumber, 10)
	if !strings.EqualFold(strings.TrimSpace(receipt.URL), expectedURL) {
		return securityPatchPublicationReceipt{}, "durable patch pull request URL does not match the repository and number", nil
	}
	evidence := &store.PatchPublicationEvidence{
		PublicationID:      publication.ID,
		ArtifactDigest:     publication.ArtifactDigest,
		SourceRepositoryID: publication.SourceRepositoryID,
		SourceRef:          publication.SourceRef,
		SourceBaselineSHA:  publication.SourceBaselineSHA,
		TargetRepositoryID: publication.TargetRepositoryID,
		TargetRef:          publication.TargetRef,
		ExpectedCommitSHA:  prepared.CommitSHA,
		VerifiedRemoteSHA:  verification.ObservedRemote.SHA,
		PRIntent:           *intent,
		PRReceipt: store.PatchPullRequestEvidence{
			IntentKey: receipt.IntentKey,
			ForgeID:   receipt.ForgeID,
			Number:    int(prNumber),
			URL:       receipt.URL,
			State:     receipt.State,
			HeadSHA:   receipt.HeadSHA,
		},
	}
	return securityPatchPublicationReceipt{
		branch: requestedBranch, prNumber: int(prNumber), prURL: strings.TrimSpace(receipt.URL), publication: evidence,
	}, "", nil
}

func (r *RepositoryScanReconciler) updatePatchProposalFromSucceededTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task, finding *store.Finding, proposal *store.PatchProposal, previousStatus, previousReason string) error {
	findingID := finding.ID
	requestedBranch := ""
	if task.Spec.Workspace != nil {
		requestedBranch = strings.TrimSpace(task.Spec.Workspace.PushBranch)
	}
	publication, reason, err := r.verifiedSecurityPatchPublication(ctx, scan, task, requestedBranch)
	if err != nil {
		return err
	}
	if reason != "" {
		r.failPatchProposal(ctx, task, proposal, reason, previousStatus, previousReason)
		return nil
	}
	var verified patchVerificationResult
	if patchTaskRequiresArtifactVerification(task, findingID) {
		var reason string
		verified, reason, err = r.verifyPatchTaskEvidence(ctx, scan, task, findingID, publication)
		if err != nil {
			return err
		}
		if reason != "" {
			r.failPatchProposal(ctx, task, proposal, reason, previousStatus, previousReason)
			return nil
		}
	}
	if pending, reason, err := r.evaluateControllerPatchVerification(ctx, scan, task, finding, publication, verified); err != nil {
		return err
	} else if reason != "" {
		r.failPatchProposal(ctx, task, proposal, reason, previousStatus, previousReason)
		return nil
	} else if pending {
		proposal.Status = scanRunPhasePending
		proposal.Branch = publication.branch
		proposal.DiffArtifact = verified.diffArtifact
		proposal.SummaryArtifact = verified.summaryArtifact
		proposal.Reason = "awaiting controller patch verification"
		return nil
	}
	proposal.Reason = ""
	proposal.Branch = publication.branch
	proposal.DiffArtifact = verified.diffArtifact
	proposal.SummaryArtifact = verified.summaryArtifact
	proposal.PRNumber = &publication.prNumber
	proposal.PRURL = publication.prURL
	proposal.PublicationEvidence = publication.publication
	proposal.Status = patchProposalStatusPROpened
	if previousStatus != patchProposalStatusPROpened {
		metrics.RecordSecurityPatchVerification("verified", "ok")
	}
	r.decorateSecurityPatchPullRequest(ctx, scan, task, findingID, publication.prNumber, publication.publication.PRIntent.PublicationGeneration, verified.summaryArtifact)
	return nil
}

func (r *RepositoryScanReconciler) failPatchProposal(ctx context.Context, task *corev1alpha1.Task, proposal *store.PatchProposal, reason, previousStatus, previousReason string) {
	proposal.Status = scanRunPhaseFailed
	proposal.Reason = boundACPStatusMessage(repositoryMonitorReviewContextSanitize(reason))
	if previousStatus != scanRunPhaseFailed || previousReason != proposal.Reason {
		metrics.RecordSecurityPatchVerification("failed", securityPatchFailureReasonBucket(reason))
	}
	log.FromContext(ctx).Info("security patch proposal failed verification",
		"namespace", task.Namespace, "task", task.Name, "finding", proposal.FindingID, "proposal", proposal.ID, "reason", proposal.Reason)
}

//nolint:gocyclo // Patch ingestion keeps terminal outcomes and publication evidence in one state transition.
func (r *RepositoryScanReconciler) ingestPatchTask(ctx context.Context, scan *corev1alpha1.RepositoryScan, task *corev1alpha1.Task) error {
	findingID := task.Labels[labels.LabelSecurityFindingID]
	if findingID == "" {
		return nil
	}

	proposals, err := r.SecurityStore.ListPatchProposals(ctx, scan.Namespace, findingID)
	if err != nil {
		return err
	}

	var proposal *store.PatchProposal
	for i := range proposals {
		if proposals[i].TaskName == task.Name {
			proposal = &proposals[i]
			break
		}
	}
	if proposal == nil {
		return nil
	}

	finding, err := r.SecurityStore.GetFinding(ctx, scan.Namespace, findingID)
	if err != nil {
		return err
	}
	if finding.DuplicateOf != "" {
		finding, err = r.SecurityStore.GetFinding(ctx, scan.Namespace, finding.DuplicateOf)
		if err != nil {
			return err
		}
	}
	if !patchTaskMatchesCurrentFindingOccurrence(task, proposal, finding) {
		return nil
	}

	if proposal.Status == patchProposalStatusPROpened && proposal.PublicationEvidence != nil {
		if proposal.PRNumber != nil {
			r.decorateSecurityPatchPullRequest(ctx, scan, task, findingID, *proposal.PRNumber, proposal.PublicationEvidence.PRIntent.PublicationGeneration, proposal.SummaryArtifact)
		}
		finding.PatchProposalID = proposal.ID
		finding.State = findingStatePROpen
		finding.PRNumber = proposal.PRNumber
		finding.PRURL = proposal.PRURL
		return r.SecurityStore.UpsertFinding(ctx, finding)
	}

	previousStatus := proposal.Status
	previousReason := proposal.Reason
	proposal.Status = taskPhaseToSecurityPhase(task.Status.Phase)
	requestedBranch := ""
	if task.Spec.Workspace != nil {
		requestedBranch = strings.TrimSpace(task.Spec.Workspace.PushBranch)
	}
	if requestedBranch != "" && strings.TrimSpace(proposal.Branch) == "" {
		proposal.Branch = requestedBranch
	}

	if task.Status.Phase == corev1alpha1.TaskPhaseSucceeded {
		if err := r.updatePatchProposalFromSucceededTask(ctx, scan, task, finding, proposal, previousStatus, previousReason); err != nil {
			return err
		}
	}

	if r.ArtifactStore != nil && proposal.Status != scanRunPhaseSucceeded && proposal.Status != patchProposalStatusPROpened {
		artifacts, err := r.ArtifactStore.ListArtifacts(ctx, store.ArtifactOwner{Namespace: task.Namespace, TaskName: task.Name, TaskUID: string(task.UID)})
		if err == nil {
			for _, artifact := range artifacts {
				if strings.HasSuffix(artifact.Filename, ".diff") && strings.HasPrefix(artifact.Filename, "security-patch-") {
					proposal.DiffArtifact = artifact.Filename
				}
				if strings.HasSuffix(artifact.Filename, ".json") && strings.HasPrefix(artifact.Filename, "security-patch-") {
					proposal.SummaryArtifact = artifact.Filename
				}
			}
		}
	}

	if proposal.Status == patchProposalStatusPROpened && proposal.PublicationEvidence != nil {
		if err := r.SecurityStore.BindPatchProposalPublicationEvidence(ctx, proposal); err != nil {
			return err
		}
	} else {
		proposal.PublicationEvidence = nil
		if err := r.SecurityStore.UpdatePatchProposal(ctx, proposal); err != nil {
			return err
		}
	}

	finding.PatchProposalID = proposal.ID
	switch proposal.Status {
	case patchProposalStatusPROpened:
		finding.State = findingStatePROpen
		finding.PRNumber = proposal.PRNumber
		finding.PRURL = proposal.PRURL
	case scanRunPhaseSucceeded:
		finding.State = findingStatePatchReady
	case scanRunPhasePending:
		finding.State = findingStatePatchPending
	default:
		finding.State = findingStateOpen
	}
	return r.SecurityStore.UpsertFinding(ctx, finding)
}

func patchTaskMatchesCurrentFindingOccurrence(task *corev1alpha1.Task, proposal *store.PatchProposal, finding *store.Finding) bool {
	if task == nil || proposal == nil || finding == nil {
		return false
	}
	taskScanRunID := strings.TrimSpace(task.Labels[labels.LabelSecurityScanID])
	if findingScanRunID := strings.TrimSpace(finding.ScanRunID); findingScanRunID != "" && taskScanRunID != findingScanRunID {
		return false
	}
	if currentProposalID := strings.TrimSpace(finding.PatchProposalID); currentProposalID != "" {
		return currentProposalID == proposal.ID
	}
	return taskScanRunID != "" && taskScanRunID == strings.TrimSpace(finding.ScanRunID)
}

func (r *RepositoryScanReconciler) updateStatusWithRetry(ctx context.Context, scan *corev1alpha1.RepositoryScan, mutate func(*corev1alpha1.RepositoryScan)) error {
	reader := uncachedReader(r.APIReader, r.Client)
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		current := &corev1alpha1.RepositoryScan{}
		if err := reader.Get(ctx, types.NamespacedName{Name: scan.Name, Namespace: scan.Namespace}, current); err != nil {
			return err
		}
		if current.UID != scan.UID || current.Generation != scan.Generation || !current.DeletionTimestamp.IsZero() {
			return fmt.Errorf("%w: repository scan changed before status update", store.ErrConflict)
		}
		if current.Status.LastScanID != scan.Status.LastScanID {
			return fmt.Errorf("%w: a newer scan run already owns repository scan status", store.ErrConflict)
		}
		mutate(current)
		return r.Status().Update(ctx, current)
	})
}

func (r *RepositoryScanReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.reviewTaskLedger()
	r.validationRejectionLog()
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1alpha1.RepositoryScan{}).
		Owns(&corev1alpha1.Task{}).
		Named("repositoryscan").
		Complete(r)
}

func (r *RepositoryScanReconciler) reconcileAnalysisAgentPresence(ctx context.Context, scan *corev1alpha1.RepositoryScan) (string, error) {
	ref := scan.Spec.AnalysisAgentRef
	namespace := ref.Namespace
	if namespace == "" {
		namespace = scan.Namespace
	}
	err := r.agentRuntimePolicyReader().Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: namespace}, &corev1alpha1.Agent{})
	if apierrors.IsNotFound(err) {
		return fmt.Sprintf("analysis agent %q not found in namespace %q", ref.Name, namespace), nil
	}
	if err != nil {
		return "", err
	}
	ready := meta.FindStatusCondition(scan.Status.Conditions, readyConditionType)
	if scan.Status.Phase == repositoryScanPhaseError && ready != nil && ready.Reason == repositoryScanReasonAgentNotFound {
		if updateErr := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
			s.Status.Phase = repositoryScanPhasePending
			if s.Status.LastSuccessfulScanAt != nil {
				s.Status.Phase = repositoryScanPhaseReady
			}
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionUnknown, repositoryScanReasonAgentFound, "analysis agent found; waiting for the next scan run"))
		}); updateErr != nil {
			return "", updateErr
		}
	}
	return "", nil
}

func (r *RepositoryScanReconciler) reportMissingAnalysisAgent(ctx context.Context, scan *corev1alpha1.RepositoryScan, message string) (ctrl.Result, error) {
	ready := meta.FindStatusCondition(scan.Status.Conditions, readyConditionType)
	if scan.Status.Phase != repositoryScanPhaseError || ready == nil || ready.Reason != repositoryScanReasonAgentNotFound ||
		ready.ObservedGeneration != scan.Generation || ready.Message != message {
		if err := r.updateStatusWithRetry(ctx, scan, func(s *corev1alpha1.RepositoryScan) {
			s.Status.Phase = repositoryScanPhaseError
			meta.SetStatusCondition(&s.Status.Conditions, readyCondition(s.Generation, metav1.ConditionFalse, repositoryScanReasonAgentNotFound, message))
		}); err != nil {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{RequeueAfter: repositoryScanAgentRecheckInterval}, nil
}
