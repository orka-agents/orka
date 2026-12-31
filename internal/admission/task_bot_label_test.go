package admission

import (
	"testing"

	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
)

func withBotLabel(task *corev1alpha1.Task, value string) *corev1alpha1.Task {
	if task.Labels == nil {
		task.Labels = map[string]string{}
	}
	task.Labels[labels.LabelBot] = value
	return task
}

func TestTaskProvenanceValidator_BotLabel(t *testing.T) {
	validator := newTestTaskProvenanceValidator(t)
	plain := newAdmissionTestTask()
	labelled := withBotLabel(newAdmissionTestTask(), "monitor")
	for name, test := range map[string]struct {
		operation admissionv1.Operation
		old, new  *corev1alpha1.Task
	}{
		"create":            {admissionv1.Create, nil, labelled},
		"create with empty": {admissionv1.Create, nil, withBotLabel(newAdmissionTestTask(), "")},
		"add":               {admissionv1.Update, plain, labelled},
		"change":            {admissionv1.Update, labelled, withBotLabel(newAdmissionTestTask(), "other")},
		"remove":            {admissionv1.Update, labelled, plain},
	} {
		t.Run(name, func(t *testing.T) {
			for _, user := range []string{untrustedUsername, trustedWorkerUser} {
				denied := validator.Handle(t.Context(), admissionRequest(t, test.operation, user, test.new, test.old, ""))
				require.False(t, denied.Allowed, user)
				require.Contains(t, denied.Result.Message, "metadata.labels["+labels.LabelBot+"]")
			}
			allowed := validator.Handle(t.Context(), admissionRequest(t, test.operation, trustedControllerUser, test.new, test.old, ""))
			require.True(t, allowed.Allowed)
		})
	}
}

func TestTaskProvenanceValidator_UnchangedBotLabel(t *testing.T) {
	validator := newTestTaskProvenanceValidator(t)
	labelled := withBotLabel(newAdmissionTestTask(), "monitor")
	running := labelled.DeepCopy()
	running.Status.Phase = corev1alpha1.TaskPhaseRunning
	for _, user := range []string{untrustedUsername, trustedWorkerUser} {
		update := validator.Handle(t.Context(), admissionRequest(t, admissionv1.Update, user, withImage(labelled.DeepCopy(), "alpine"), labelled, ""))
		require.True(t, update.Allowed, user)
		status := validator.Handle(t.Context(), admissionRequest(t, admissionv1.Update, user, running, labelled, statusSubresource))
		require.True(t, status.Allowed, user)
	}
}

func TestTaskProvenanceValidator_AskAnnotations(t *testing.T) {
	validator := newTestTaskProvenanceValidator(t)
	for _, key := range []string{labels.AnnotationMonitorAskCommandID, labels.AnnotationMonitorAskReplyPolicy} {
		t.Run(key, func(t *testing.T) {
			plain := newAdmissionTestTask()
			annotated := plain.DeepCopy()
			annotated.Annotations = map[string]string{key: "value"}
			changed := annotated.DeepCopy()
			changed.Annotations[key] = "other"
			for name, tc := range map[string]struct {
				op       admissionv1.Operation
				old, new *corev1alpha1.Task
			}{
				"create": {admissionv1.Create, nil, annotated},
				"add":    {admissionv1.Update, plain, annotated},
				"change": {admissionv1.Update, annotated, changed},
				"remove": {admissionv1.Update, annotated, plain},
			} {
				t.Run(name, func(t *testing.T) {
					for _, user := range []string{untrustedUsername, trustedWorkerUser} {
						denied := validator.Handle(t.Context(), admissionRequest(t, tc.op, user, tc.new, tc.old, ""))
						require.False(t, denied.Allowed, user)
						require.Contains(t, denied.Result.Message, "metadata.annotations["+key+"]")
					}
					allowed := validator.Handle(t.Context(), admissionRequest(t, tc.op, trustedControllerUser, tc.new, tc.old, ""))
					require.True(t, allowed.Allowed)
				})
			}
		})
	}
}
