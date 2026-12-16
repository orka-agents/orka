/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/workers/common"
)

func (r *TaskReconciler) collectRepositoryMonitorValidationOutputTail(ctx context.Context, task *corev1alpha1.Task) error {
	if r.ResultStore == nil || taskJobIdentityRejected(task) {
		return nil
	}
	intent, err := r.loadDeferredTaskFinalization(ctx, task)
	if err != nil {
		logf.FromContext(ctx).Info("skipping validation output tail", "reason", "deferred finalization unavailable")
		return nil
	}
	var result []byte
	var available bool
	if intent != nil {
		result, available, err = r.deferredTaskResult(ctx, task, intent)
	} else {
		result, available, err = r.repositoryMonitorValidationOutputTailResult(ctx, task)
	}
	if errors.Is(err, errRepositoryMonitorValidationConfinement) {
		return err
	}
	if err != nil {
		logf.FromContext(ctx).Info("skipping validation output tail", "reason", "output tail unavailable")
		return nil
	}
	if !available {
		return nil
	}
	if err := r.ResultStore.SaveResult(ctx, task.Namespace, task.Name, result); err != nil {
		return fmt.Errorf("saving validation output tail: %w", err)
	}
	task.Status.ResultRef = &corev1alpha1.ResultReference{Available: true}
	return nil
}

func (r *TaskReconciler) repositoryMonitorValidationOutputTailResult(ctx context.Context, task *corev1alpha1.Task) ([]byte, bool, error) {
	if !isRepositoryMonitorValidationTask(task) || strings.TrimSpace(task.Status.JobName) == "" || r.RepositoryValidationBindings == nil {
		return nil, false, nil
	}
	binding, err := tools.FindRepositoryValidationCommandBinding(ctx, r.RepositoryValidationBindings, task.Namespace, task.Name)
	if err != nil {
		if tools.IsRepositoryValidationCommandBindingInvalid(err) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("%w: %v", errRepositoryMonitorValidationClassificationUnavailable, err)
	}
	if binding == nil || binding.ValidationTaskName != task.Name || binding.OutputTailBytes <= 0 {
		return nil, false, nil
	}
	job := &batchv1.Job{}
	if err := r.validationResourceReader().Get(ctx, types.NamespacedName{Namespace: task.Namespace, Name: task.Status.JobName}, job); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if !metav1.IsControlledBy(job, task) || (task.Status.JobUID != "" && string(job.UID) != task.Status.JobUID) {
		return nil, false, repositoryMonitorValidationConfinementErrorf("validation Job identity does not match the Task")
	}
	pod, err := r.repositoryMonitorValidationPod(ctx, task, job)
	if err != nil || pod == nil {
		return nil, false, err
	}
	confined, err := r.repositoryMonitorValidationOutputTailConfined(ctx, task, job)
	if err != nil || !confined || repositoryMonitorValidationPodDisrupted(pod) {
		return nil, false, err
	}
	for i := range pod.Status.ContainerStatuses {
		status := &pod.Status.ContainerStatuses[i]
		if status.Name != repositoryMonitorValidationWorkerContainer {
			continue
		}
		terminated := status.State.Terminated
		if terminated == nil {
			terminated = status.LastTerminationState.Terminated
		}
		if !repositoryMonitorValidationTerminationExecuted(terminated) || terminated.Reason == repositoryMonitorValidationOOMKilledReason {
			return nil, false, nil
		}
		label := repositoryMonitorValidationOutputTailLabel(binding.OutputTailBytes)
		limit := min(int(binding.OutputTailBytes), repositoryMonitorValidationOutputTailResultLimit-len(label)-1)
		output := boundRepositoryMonitorValidationOutputTail(terminated.Message, limit)
		if strings.TrimSpace(output) == "" {
			return nil, false, nil
		}
		result, err := common.FormatStructuredResult(&common.StructuredResult{Summary: label + "\n" + output})
		if err != nil {
			return nil, false, err
		}
		return result, true, nil
	}
	return nil, false, nil
}

func (r *TaskReconciler) repositoryMonitorValidationOutputTailConfined(ctx context.Context, task *corev1alpha1.Task, job *batchv1.Job) (bool, error) {
	if err := r.validateConfinedVerificationJob(ctx, task, job, true); err != nil {
		if errors.Is(err, errRepositoryMonitorValidationConfinement) {
			return false, nil
		}
		return false, err
	}
	key := types.NamespacedName{Namespace: task.Namespace, Name: task.Name}
	gate := &corev1.ConfigMap{}
	if err := r.validationResourceReader().Get(ctx, key, gate); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if validateRepositoryMonitorValidationGateConfigMap(task, gate) != nil ||
		gate.Data[repositoryMonitorValidationNetworkGateKey] != repositoryMonitorValidationNetworkGateReady {
		return false, nil
	}
	policy := &networkingv1.NetworkPolicy{}
	if err := r.validationResourceReader().Get(ctx, key, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return validateRepositoryMonitorValidationNetworkPolicy(task, policy) == nil, nil
}

const repositoryMonitorValidationOutputTailResultLimit = 4096

func repositoryMonitorValidationOutputTailLabel(outputTailBytes int32) string {
	return fmt.Sprintf("Last %d bytes of validation output (untrusted, redacted):", outputTailBytes)
}

func repositoryMonitorValidationOutputTailFromResult(raw []byte, outputTailBytes int32) string {
	var result common.StructuredResult
	if outputTailBytes <= 0 || json.Unmarshal(raw, &result) != nil || result.Version != 1 {
		return ""
	}
	label := repositoryMonitorValidationOutputTailLabel(outputTailBytes)
	output, ok := strings.CutPrefix(result.Summary, label+"\n")
	if !ok {
		return ""
	}
	output = strings.TrimRight(boundRepositoryMonitorValidationOutputTail(output, int(outputTailBytes)), " \t\r\n")
	if strings.TrimSpace(output) == "" {
		return ""
	}
	return label + "\n" + output
}

func boundRepositoryMonitorValidationOutputTail(message string, limit int) string {
	if limit <= 0 {
		return ""
	}
	limit = min(limit, workerenv.RepositoryValidationMaxOutputTailBytes)
	if len(message) > 4*workerenv.RepositoryValidationMaxOutputTailBytes {
		return ""
	}
	message = redact.SensitiveText(strings.ToValidUTF8(message, ""))
	if len(message) > limit {
		start := len(message) - limit
		if message[start-1] != '\n' {
			newline := strings.IndexByte(message[start:], '\n')
			if newline < 0 {
				return ""
			}
			start += newline + 1
		}
		message = message[start:]
	}
	return strings.ToValidUTF8(message, "")
}
