/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorRepairValidationAttemptAnnotation      = labels.AnnotationRepairValidationAttempt
	repositoryMonitorRepairValidationOriginalTaskAnnotation = labels.AnnotationRepairValidationOriginalTask

	repositoryMonitorRepairValidationFailedError      = "repair_validation_failed"
	repositoryMonitorRepairValidationUnavailableError = "repair_validation_unavailable"
	repositoryMonitorRepairValidationRetryEvent       = "repair_validation_retry"

	repositoryMonitorRepairValidationRetryNameSuffix = "-rv"
	repositoryMonitorRepairValidationFeedbackStart   = "\n\n[Orka pre-push validation feedback]\n"
	repositoryMonitorRepairValidationFeedbackEnd     = "\n[end of Orka pre-push validation feedback]"
)

var repositoryMonitorRepairValidationRetryNamePattern = regexp.MustCompile(`-rv([1-9][0-9]*)$`)

func repositoryMonitorMaxValidationRetries(monitor *corev1alpha1.RepositoryMonitor) int {
	if monitor != nil && monitor.Spec.Repair.MaxValidationRetries != nil {
		return int(*monitor.Spec.Repair.MaxValidationRetries)
	}
	return 2
}

func repositoryMonitorRepairValidationDeliveryReason(task *corev1alpha1.Task) string {
	if task == nil || task.Status.Phase != corev1alpha1.TaskPhaseFailed || task.Status.Delivery == nil {
		return ""
	}
	switch reason := string(task.Status.Delivery.Reason); reason {
	case repositoryMonitorRepairValidationFailedDeliveryReason, repositoryMonitorRepairValidationUnavailableDeliveryReason:
		return reason
	default:
		return ""
	}
}

func repositoryMonitorRepairTaskPriorValidationFailures(task *corev1alpha1.Task) int {
	if task == nil {
		return 0
	}
	value, err := strconv.Atoi(strings.TrimSpace(task.Annotations[repositoryMonitorRepairValidationAttemptAnnotation]))
	if err != nil || value < 0 {
		return 0
	}
	return value
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairJobPrePushValidationFailures(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob) (int, error) {
	if job == nil || strings.TrimSpace(job.TaskName) == "" {
		return 0, nil
	}
	var task corev1alpha1.Task
	err := r.Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: job.TaskName}, &task)
	switch {
	case err == nil:
		if metav1.IsControlledBy(&task, monitor) {
			return repositoryMonitorRepairTaskPriorValidationFailures(&task), nil
		}
	case !apierrors.IsNotFound(err):
		return 0, err
	}
	if match := repositoryMonitorRepairValidationRetryNamePattern.FindStringSubmatch(job.TaskName); match != nil {
		value, convErr := strconv.Atoi(match[1])
		if convErr == nil {
			return value, nil
		}
	}
	return 0, nil
}

func repositoryMonitorRepairValidationRetryTaskName(original string, failures int) string {
	suffix := repositoryMonitorRepairValidationRetryNameSuffix + strconv.Itoa(failures)
	return repositoryMonitorBoundedDNSName(original, 63-len(suffix)) + suffix
}

func repositoryMonitorRepairPromptWithValidationFeedback(prompt, command, evidence string, failures, maxRetries int) string {
	prompt = repositoryMonitorRepairPromptWithoutValidationFeedback(prompt)
	var section strings.Builder
	section.WriteString(repositoryMonitorRepairValidationFeedbackStart)
	fmt.Fprintf(&section, "Your previous repair attempt did not pass Orka's pre-push validation (failed attempt %d; at most %d retries). Nothing was pushed to the pull request.\n", failures, maxRetries)
	if command = strings.TrimSpace(command); command != "" {
		fmt.Fprintf(&section, "Orka ran the operator's validation command offline against the pull request head with your patch applied:\n%s\n", command)
	} else {
		section.WriteString("Orka ran the operator's validation command offline against the pull request head with your patch applied.\n")
	}
	if evidence = boundRepositoryMonitorValidationEvidence(evidence); evidence != "" {
		fmt.Fprintf(&section, "Validation evidence (command output is not shared):\n%s\n", evidence)
	}
	section.WriteString("Redo the repair from the current pull request head. Before you finish, make sure that command passes; the next attempt is validated the same way.")
	section.WriteString(repositoryMonitorRepairValidationFeedbackEnd)
	if preamble, payload, ok := strings.Cut(prompt, repositoryMonitorRepairPromptInputMarker); ok {
		return preamble + section.String() + repositoryMonitorRepairPromptInputMarker + payload
	}
	return prompt + section.String()
}

func repositoryMonitorRepairPromptWithoutValidationFeedback(prompt string) string {
	before, rest, ok := strings.Cut(prompt, repositoryMonitorRepairValidationFeedbackStart)
	if !ok {
		return prompt
	}
	_, after, ok := strings.Cut(rest, repositoryMonitorRepairValidationFeedbackEnd)
	if !ok {
		return before
	}
	return before + after
}

var (
	repositoryMonitorRepairTaskLabelKeys = []string{
		labels.LabelManaged, labels.LabelCreatedBy, labels.LabelRepositoryMonitor, labels.LabelMonitorRun,
		labels.LabelGitHubRepository, labels.LabelGitHubTarget, labels.LabelGitHubNumber,
	}
	repositoryMonitorRepairTaskAnnotationKeys = []string{
		labels.AnnotationRepositoryMonitorName, labels.AnnotationMonitorRunID, labels.AnnotationMonitorItemKind,
		labels.AnnotationMonitorItemNumber, labels.AnnotationMonitorHeadSHA, labels.AnnotationGitHubRepository,
		repositoryMonitorIssueAnnotationCommandID, labels.AnnotationAgentRuntimeAuthOnly,
	}
)

func repositoryMonitorRepairRetryMetadata(previous map[string]string, keys []string) map[string]string {
	out := make(map[string]string, len(keys)+2)
	for _, key := range keys {
		if value, ok := previous[key]; ok {
			out[key] = value
		}
	}
	return out
}

func (r *RepositoryMonitorReconciler) retryRepositoryMonitorRepairAfterValidation(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, previous *corev1alpha1.Task) (bool, error) {
	failures := repositoryMonitorRepairTaskPriorValidationFailures(previous) + 1
	job.ValidationAttempts = failures
	maxRetries := repositoryMonitorMaxValidationRetries(monitor)
	original := strings.TrimSpace(previous.Annotations[repositoryMonitorRepairValidationOriginalTaskAnnotation])
	if original == "" {
		original = previous.Name
	}
	successorExists := false
	var successor corev1alpha1.Task
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: previous.Namespace, Name: repositoryMonitorRepairValidationRetryTaskName(original, failures)}, &successor); err == nil {
		successorExists = metav1.IsControlledBy(&successor, monitor)
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	if !successorExists {
		if _, cancelled := previous.Annotations[labels.AnnotationCancelRequested]; cancelled || !previous.DeletionTimestamp.IsZero() ||
			previous.Status.Phase == corev1alpha1.TaskPhaseCancelled {
			return false, nil
		}
		if failures > maxRetries {
			return false, nil
		}
	}
	evidence := ""
	if previous.Status.Delivery != nil {
		evidence = previous.Status.Delivery.Message
	}
	annotations := repositoryMonitorRepairRetryMetadata(previous.Annotations, repositoryMonitorRepairTaskAnnotationKeys)
	annotations[repositoryMonitorRepairValidationAttemptAnnotation] = strconv.Itoa(failures)
	annotations[repositoryMonitorRepairValidationOriginalTaskAnnotation] = original
	retry := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Name:        repositoryMonitorRepairValidationRetryTaskName(original, failures),
			Namespace:   previous.Namespace,
			Labels:      repositoryMonitorRepairRetryMetadata(previous.Labels, repositoryMonitorRepairTaskLabelKeys),
			Annotations: annotations,
		},
		Spec: *previous.Spec.DeepCopy(),
	}
	retry.Spec.Prompt = repositoryMonitorRepairPromptWithValidationFeedback(
		previous.Spec.Prompt, monitor.Spec.Validation.RepairCommand, evidence, failures, maxRetries,
	)
	if err := controllerutil.SetControllerReference(monitor, retry, r.Scheme); err != nil {
		return false, err
	}
	usageWorkID, err := r.prepareMonitorUsageWork(ctx, monitor, job.Repo, repositoryMonitorPullRequestKind, job.PRNumber)
	if err != nil {
		return false, err
	}
	if err := r.Create(ctx, retry); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return false, err
		}
		var existing corev1alpha1.Task
		if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: retry.Namespace, Name: retry.Name}, &existing); err != nil {
			return false, err
		}
		if err := validateRepositoryMonitorRecoveredRepairRetry(monitor, retry, &existing); err != nil {
			logf.FromContext(ctx).Error(err, "refusing to adopt a mismatched repair retry", "namespace", existing.Namespace, "task", existing.Name)
			if !metav1.IsControlledBy(&existing, monitor) {
				return false, nil
			}
			return false, r.cancelUnadoptedRepairRetry(ctx, &existing)
		}
		retry = &existing
	}
	if err := r.bindRepositoryMonitorRepairRetryMutation(ctx, job, previous, retry); err != nil {
		return false, err
	}
	return r.switchRepositoryMonitorRepairJobToRetry(ctx, monitor, job, previous.Name, retry, failures, maxRetries, evidence, usageWorkID)
}

func (r *RepositoryMonitorReconciler) switchRepositoryMonitorRepairJobToRetry(
	ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, previousName string, retry *corev1alpha1.Task,
	failures, maxRetries int, evidence, usageWorkID string,
) (bool, error) {
	if err := r.retainMonitorUsageTask(ctx, retry, usageWorkID, "repair", job.PRNumber); err != nil {
		return false, err
	}
	job.ValidationAttempts = failures
	job.TaskName = retry.Name
	job.Phase = repositoryMonitorRepairPhaseQueued
	job.LastError = ""
	job.CompletedAt = nil
	if err := r.Store.UpdateRepairJob(ctx, job); err != nil {
		return false, err
	}
	item, err := r.Store.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, strconv.FormatInt(job.PRNumber, 10))
	switch {
	case err == nil:
		if item.HeadSHA == job.HeadSHA {
			item.RepairState = repositoryMonitorRepairPhaseQueued
			if err := r.Store.UpsertMonitorItem(ctx, item); err != nil {
				return false, err
			}
		}
	case !errorsIsStoreNotFound(err):
		return false, err
	}
	metadata := map[string]any{
		eventTaskNameField:     retry.Name,
		"previousTaskName":     previousName,
		"validationFailures":   failures,
		"maxValidationRetries": maxRetries,
		"evidence":             boundRepositoryMonitorValidationEvidence(evidence),
	}
	return true, r.createMonitorEvent(ctx, monitor, retry.Annotations[labels.AnnotationMonitorRunID], repositoryMonitorPullRequestKind, job.PRNumber, job.HeadSHA,
		repositoryMonitorRepairValidationRetryEvent,
		fmt.Sprintf("Pull request #%d repair failed pre-push validation; retry %d of %d queued", job.PRNumber, failures, maxRetries), metadata)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairValidationReadinessDescription(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, number int64, head string) (string, error) {
	if r == nil || r.Store == nil || monitor == nil {
		return "", nil
	}
	var latest *store.RepairJob
	cursor := ""
	for {
		jobs, next, err := r.Store.ListRepairJobs(ctx, store.RepairJobFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: number, Limit: 200, Cursor: cursor})
		if err != nil {
			return "", err
		}
		for i := range jobs {
			job := jobs[i]
			if job.HeadSHA != head || job.Phase != repositoryMonitorRepairPhaseFailed {
				continue
			}
			if latest == nil || job.CreatedAt.After(latest.CreatedAt) {
				latest = &job
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	if latest == nil {
		return "", nil
	}
	switch latest.LastError {
	case repositoryMonitorRepairValidationFailedError:
		attempts := max(latest.ValidationAttempts, 1)
		noun := "attempts"
		if attempts == 1 {
			noun = "attempt"
		}
		return fmt.Sprintf("Repair did not pass spec.validation.repairCommand after %d %s; nothing was pushed.", attempts, noun), nil
	case repositoryMonitorRepairValidationUnavailableError:
		return "Repair validation could not run; nothing was pushed.", nil
	default:
		return "", nil
	}
}

func (r *RepositoryMonitorReconciler) bindRepositoryMonitorRepairRetryMutation(ctx context.Context, job *store.RepairJob, previous, retry *corev1alpha1.Task) error {
	mutation, err := r.Store.GetGitHubMutationRecord(ctx, retry.Namespace, repositoryMonitorRepairPushMutationID(job.ID))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if retry.UID == "" || mutation.RequestDigest == "" || repositoryMonitorRepairTaskIsOriginal(mutation, retry) {
		return nil
	}
	if !repositoryMonitorRepairTaskIsOriginal(mutation, previous) {
		return fmt.Errorf("%w: repair job %s is not bound to Task %s", store.ErrConflict, job.ID, previous.Name)
	}
	mutation.RequestDigest = repositoryMonitorRepairTaskDigest(retry)
	return r.Store.UpdateGitHubMutationRecord(ctx, mutation)
}

func (r *RepositoryMonitorReconciler) resumeRepositoryMonitorRepairValidationRetry(
	ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, job *store.RepairJob, previous *corev1alpha1.Task, mutation *store.GitHubMutationRecord,
) (bool, error) {
	if mutation == nil || mutation.RequestDigest == "" || strings.TrimSpace(job.TaskName) == "" {
		return false, nil
	}
	var tasks corev1alpha1.TaskList
	if err := uncachedReader(r.APIReader, r.Client).List(ctx, &tasks, client.InNamespace(monitor.Namespace)); err != nil {
		return false, err
	}
	var successor *corev1alpha1.Task
	for i := range tasks.Items {
		candidate := &tasks.Items[i]
		if candidate.Name != job.TaskName && metav1.IsControlledBy(candidate, monitor) && repositoryMonitorRepairTaskIsOriginal(mutation, candidate) {
			successor = candidate
			break
		}
	}
	if successor == nil {
		return false, nil
	}
	original := strings.TrimSpace(successor.Annotations[repositoryMonitorRepairValidationOriginalTaskAnnotation])
	failures := repositoryMonitorRepairTaskPriorValidationFailures(successor)
	if original == "" || failures < 1 || successor.Name != repositoryMonitorRepairValidationRetryTaskName(original, failures) {
		return false, nil
	}
	expectedPrevious := original
	if failures > 1 {
		expectedPrevious = repositoryMonitorRepairValidationRetryTaskName(original, failures-1)
	}
	if job.TaskName != expectedPrevious {
		return false, nil
	}
	usageWorkID, err := r.prepareMonitorUsageWork(ctx, monitor, job.Repo, repositoryMonitorPullRequestKind, job.PRNumber)
	if err != nil {
		return false, err
	}
	evidence := ""
	if previous != nil && previous.Status.Delivery != nil {
		evidence = previous.Status.Delivery.Message
	}
	return r.switchRepositoryMonitorRepairJobToRetry(ctx, monitor, job, job.TaskName, successor, failures,
		repositoryMonitorMaxValidationRetries(monitor), evidence, usageWorkID)
}

func validateRepositoryMonitorRecoveredRepairRetry(monitor *corev1alpha1.RepositoryMonitor, expected, actual *corev1alpha1.Task) error {
	if monitor == nil || expected == nil || actual == nil {
		return fmt.Errorf("repository monitor, expected retry Task, and actual Task are required")
	}
	if actual.Namespace != expected.Namespace || actual.Name != expected.Name || !metav1.IsControlledBy(actual, monitor) {
		return fmt.Errorf("existing repair retry Task %s/%s is not owned by monitor %q", actual.Namespace, actual.Name, monitor.Name)
	}
	if !repositoryMonitorValidationMetadataContains(actual.Labels, expected.Labels) ||
		!repositoryMonitorValidationMetadataContains(actual.Annotations, expected.Annotations) {
		return fmt.Errorf("existing repair retry Task %s/%s metadata does not match its repair lineage", actual.Namespace, actual.Name)
	}
	want := expected.DeepCopy()
	got := actual.DeepCopy()
	want.Spec.Prompt, got.Spec.Prompt = "", ""
	want.Labels, got.Labels = nil, nil
	want.Annotations, got.Annotations = nil, nil
	return validateRepositoryMonitorRecoveredIssueActionTask(monitor, want, got)
}

func (r *RepositoryMonitorReconciler) cancelUnadoptedRepairRetry(ctx context.Context, task *corev1alpha1.Task) error {
	if _, requested := task.Annotations[labels.AnnotationCancelRequested]; requested || task.Status.Phase.IsTerminal() {
		return nil
	}
	patched := task.DeepCopy()
	if patched.Annotations == nil {
		patched.Annotations = map[string]string{}
	}
	patched.Annotations[labels.AnnotationCancelRequested] = "the repair retry does not match the Task the monitor would create"
	if err := r.Patch(ctx, patched, client.MergeFrom(task)); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("cancel unadopted repair retry %s/%s: %w", task.Namespace, task.Name, err)
	}
	return nil
}
