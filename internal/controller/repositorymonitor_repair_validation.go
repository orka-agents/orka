/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/tools"
)

const (
	repositoryMonitorRepairValidationFailedDeliveryReason      = "RepairValidationFailed"
	repositoryMonitorRepairValidationUnavailableDeliveryReason = "RepairValidationUnavailable"

	repairValidationDeltaOperationPrefix = "repair-validation-patch-"
	repairValidationDeltaBindTimeout     = artifactcap.MaxCapabilityTTL
)

var repairValidationDeltaAnnotationKeys = []string{
	labels.AnnotationValidationDeltaDigest,
	labels.AnnotationValidationDeltaSize,
	labels.AnnotationValidationDeltaRelativeRoot,
	labels.AnnotationValidationDeltaRequestDigest,
	labels.AnnotationValidationDeltaCapabilitySecret,
}

func isRepositoryMonitorRepairValidationTask(task *corev1alpha1.Task) bool {
	return isRepositoryMonitorValidationTask(task) &&
		task.Annotations[labels.AnnotationRepositoryValidationKind] == tools.RepositoryValidationKindRepair &&
		strings.TrimSpace(task.Annotations[labels.AnnotationRepositoryValidationPatchDigest]) != ""
}

func repairValidationDeltaRequest(validationTask *corev1alpha1.Task, sizeBytes int64) artifactcap.OperationRequest {
	return artifactcap.OperationRequest{
		Operation:     artifactcap.OperationDownload,
		ObjectDigest:  strings.TrimSpace(validationTask.Annotations[labels.AnnotationRepositoryValidationPatchDigest]),
		Identity:      artifactcap.Identity{Namespace: validationTask.Namespace, TaskID: string(validationTask.UID)},
		ContentLength: sizeBytes,
		MediaType:     artifactcap.MediaTypeWorkspaceDelta,
		OperationID:   repairValidationDeltaOperationPrefix + string(validationTask.UID),
	}
}

func repairValidationDeltaAnnotations(validationTask *corev1alpha1.Task, sizeBytes int64) (map[string]string, error) {
	if validationTask == nil || validationTask.UID == "" || validationTask.Spec.Workspace == nil || sizeBytes <= 0 {
		return nil, fmt.Errorf("repair validation delta binding is incomplete")
	}
	requestDigest, err := artifactcap.RequestDigest(repairValidationDeltaRequest(validationTask, sizeBytes))
	if err != nil {
		return nil, fmt.Errorf("repair validation delta request is invalid: %w", err)
	}
	return map[string]string{
		labels.AnnotationValidationDeltaDigest:           strings.TrimSpace(validationTask.Annotations[labels.AnnotationRepositoryValidationPatchDigest]),
		labels.AnnotationValidationDeltaSize:             strconv.FormatInt(sizeBytes, 10),
		labels.AnnotationValidationDeltaRelativeRoot:     strings.TrimSpace(validationTask.Spec.Workspace.SubPath),
		labels.AnnotationValidationDeltaRequestDigest:    requestDigest,
		labels.AnnotationValidationDeltaCapabilitySecret: tools.RepositoryRepairValidationCapabilitySecretName(validationTask.Name),
	}, nil
}

func repairValidationDeltaBound(task *corev1alpha1.Task) (bool, error) {
	if !isRepositoryMonitorRepairValidationTask(task) {
		return true, nil
	}
	present := 0
	for _, key := range repairValidationDeltaAnnotationKeys {
		if task.Annotations[key] != "" {
			present++
		}
	}
	if present == 0 {
		return false, nil
	}
	sizeBytes, err := strconv.ParseInt(task.Annotations[labels.AnnotationValidationDeltaSize], 10, 64)
	if err != nil || sizeBytes <= 0 {
		return false, repositoryMonitorValidationConfinementErrorf("repair validation delta size is invalid")
	}
	expected, err := repairValidationDeltaAnnotations(task, sizeBytes)
	if err != nil {
		return false, repositoryMonitorValidationConfinementErrorf("%v", err)
	}
	for _, key := range repairValidationDeltaAnnotationKeys {
		if task.Annotations[key] != expected[key] {
			return false, repositoryMonitorValidationConfinementErrorf("repair validation delta binding does not match the validation Task")
		}
	}
	return true, nil
}

func repairValidationDeltaReadyForJob(task *corev1alpha1.Task, now time.Time) (bool, error) {
	bound, err := repairValidationDeltaBound(task)
	if err != nil || bound {
		return bound, err
	}
	if !task.CreationTimestamp.IsZero() && now.Sub(task.CreationTimestamp.Time) > repairValidationDeltaBindTimeout {
		return false, repositoryMonitorValidationConfinementErrorf("repair validation delta was not bound within %s", repairValidationDeltaBindTimeout)
	}
	return false, nil
}

func (r *TaskReconciler) retireRepositoryMonitorRepairValidationIdentity(ctx context.Context, task *corev1alpha1.Task) error {
	if r.ACPArtifactRetirer == nil || task == nil || task.UID == "" {
		return nil
	}
	if !isRepositoryMonitorRepairValidationTask(task) {
		repair, err := r.repairValidationBindingRecorded(ctx, task)
		if err != nil || !repair {
			return err
		}
	}
	if err := r.ACPArtifactRetirer.Retire(ctx, artifactcap.Identity{Namespace: task.Namespace, TaskID: string(task.UID)}); err != nil {
		return fmt.Errorf("retire repair validation patch identity: %w", err)
	}
	return nil
}

func (r *TaskReconciler) repairValidationBindingRecorded(ctx context.Context, task *corev1alpha1.Task) (bool, error) {
	if r.RepositoryValidationBindings == nil || task.Spec.Type != corev1alpha1.TaskTypeContainer || metav1.GetControllerOf(task) == nil {
		return false, nil
	}
	binding, err := tools.FindRepositoryValidationCommandBinding(ctx, r.RepositoryValidationBindings, task.Namespace, task.Name)
	if err != nil {
		if tools.IsRepositoryValidationCommandBindingInvalid(err) {
			return false, nil
		}
		return false, fmt.Errorf("load repair validation binding for patch identity retirement: %w", err)
	}
	return binding != nil && binding.Kind == tools.RepositoryValidationKindRepair, nil
}

func (r *TaskReconciler) verifyRepositoryMonitorRepairValidationTask(ctx context.Context, task *corev1alpha1.Task, binding *tools.RepositoryValidationCommandBinding) error {
	if binding == nil || binding.Kind != tools.RepositoryValidationKindRepair || !isRepositoryMonitorRepairValidationTask(task) {
		return repositoryMonitorValidationConfinementErrorf("repair validation provenance kind does not match the Task")
	}
	reader := r.validationResourceReader()
	monitor := &corev1alpha1.RepositoryMonitor{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: binding.MonitorNamespace, Name: binding.MonitorName}, monitor); err != nil {
		if apierrors.IsNotFound(err) {
			return repositoryMonitorValidationConfinementErrorf("bound RepositoryMonitor is missing")
		}
		return fmt.Errorf("load bound RepositoryMonitor: %w", err)
	}
	if string(monitor.UID) != binding.MonitorUID {
		return repositoryMonitorValidationConfinementErrorf("bound RepositoryMonitor identity changed")
	}
	repair := &corev1alpha1.Task{}
	if err := reader.Get(ctx, types.NamespacedName{Namespace: binding.MonitorNamespace, Name: binding.ReviewTaskName}, repair); err != nil {
		if apierrors.IsNotFound(err) {
			return repositoryMonitorValidationConfinementErrorf("bound repair Task is missing")
		}
		return fmt.Errorf("load bound repair Task: %w", err)
	}
	if string(repair.UID) != binding.ReviewTaskUID || !metav1.IsControlledBy(repair, monitor) ||
		!binding.MatchesRepair(repair, monitor, binding.Image) ||
		strings.TrimSpace(monitor.Spec.Validation.Image) != binding.Image ||
		!binding.MatchesCommand(monitor.Spec.Validation.RepairCommand) ||
		task.Annotations[labels.AnnotationRepositoryValidationPatchDigest] != binding.PatchDigest {
		return repositoryMonitorValidationConfinementErrorf("immutable repair validation provenance does not match its repair Task")
	}
	commandSecret := &corev1.Secret{}
	if err := reader.Get(ctx, types.NamespacedName{
		Namespace: task.Namespace, Name: tools.RepositoryValidationCommandSecretName(task.Name),
	}, commandSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return repositoryMonitorValidationConfinementErrorf("immutable validation command Secret is missing")
		}
		return fmt.Errorf("load immutable validation command Secret: %w", err)
	}
	if err := tools.ValidateRepositoryValidationCommandSecret(repair, task, commandSecret, binding); err != nil {
		return repositoryMonitorValidationConfinementErrorf("immutable validation command Secret does not match its binding")
	}
	input := tools.RepositoryRepairValidationInput{
		Monitor: monitor, RepairTask: repair, Image: binding.Image,
		Command:     string(commandSecret.Data[tools.RepositoryValidationCommandSecretKey]),
		DeltaDigest: binding.PatchDigest, RelativeRoot: repair.Spec.Workspace.SubPath,
	}
	if !tools.RepositoryRepairValidationTaskMatches(task, input) {
		return repositoryMonitorValidationConfinementErrorf("repair validation Task no longer matches immutable provenance")
	}
	if _, err := repairValidationDeltaBound(task); err != nil {
		return err
	}
	return nil
}
