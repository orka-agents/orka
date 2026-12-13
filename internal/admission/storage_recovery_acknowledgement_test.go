package admission

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func TestTaskWebhooksAllowStorageRecoveryAcknowledgementOnDeletingTask(t *testing.T) {
	oldTask := newAdmissionTestTask()
	oldTask.Spec.Type = corev1alpha1.TaskTypeAgent
	oldTask.Spec.Image = ""
	oldTask.Finalizers = []string{labels.TaskFinalizer}
	deletedAt := metav1.Now()
	oldTask.DeletionTimestamp = &deletedAt
	oldTask.Status.Phase = corev1alpha1.TaskPhaseSucceeded
	oldTask.Status.AgentExecutionBinding = &corev1alpha1.AgentExecutionBinding{
		ContractVersion: corev1alpha1.AgentRuntimeContractHarnessV2, Backend: corev1alpha1.AgentExecutionBackendRuntimePool,
	}
	acknowledged := oldTask.DeepCopy()
	acknowledged.Annotations = map[string]string{corev1alpha1.StorageRecoveryAcknowledgedAnnotation: "record-0123456789abcdef"}

	authority := newTestTaskExecutionAuthorityValidator(t).Handle(context.Background(), admissionRequest(
		t, admissionv1.Update, untrustedUsername, acknowledged, oldTask, "",
	))
	require.True(t, authority.Allowed, authority.Result.Message)

	provenance := newTestTaskProvenanceValidator(t).Handle(context.Background(), admissionRequest(
		t, admissionv1.Update, untrustedUsername, acknowledged, oldTask, "",
	))
	require.True(t, provenance.Allowed, provenance.Result.Message)

	finalizerRemoved := acknowledged.DeepCopy()
	finalizerRemoved.Finalizers = nil
	denied := newTestTaskExecutionAuthorityValidator(t).Handle(context.Background(), admissionRequest(
		t, admissionv1.Update, untrustedUsername, finalizerRemoved, acknowledged, "",
	))
	require.False(t, denied.Allowed)
}
