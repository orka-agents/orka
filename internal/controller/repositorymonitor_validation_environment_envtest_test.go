package controller

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

var _ = Describe("Validation environment failure schema", func() {
	DescribeTable("admits only bounded environment exit codes with an image",
		func(image string, codes []int32, wantField string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			monitor := &corev1alpha1.RepositoryMonitor{
				ObjectMeta: metav1.ObjectMeta{Namespace: defaultNS, GenerateName: "validation-env-"},
				Spec: corev1alpha1.RepositoryMonitorSpec{
					RepoURL:    "https://github.com/example/repository",
					Validation: corev1alpha1.RepositoryMonitorValidationSpec{Image: image, UnavailableExitCodes: codes},
				},
			}
			err := k8sClient.Create(ctx, monitor)
			if wantField == "" {
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Delete(ctx, monitor)).To(Succeed())
				return
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "error: %v", err)
			Expect(err.Error()).To(ContainSubstring(wantField))
		},
		Entry("declared codes with an image", repositoryMonitorValidationTestImage, []int32{3, 10, 127}, ""),
		Entry("exit 1 is reserved for ordinary failures", repositoryMonitorValidationTestImage, []int32{1}, "spec.validation.unavailableExitCodes[0]"),
		Entry("signal exits are refused", repositoryMonitorValidationTestImage, []int32{128}, "spec.validation.unavailableExitCodes[0]"),
		Entry("more than sixteen codes are refused", repositoryMonitorValidationTestImage,
			[]int32{3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19}, "spec.validation.unavailableExitCodes"),
		Entry("codes without an image are refused", "", []int32{10}, "unavailableExitCodes requires image"),
		Entry("the wrapper-reserved exit 125 is refused", repositoryMonitorValidationTestImage, []int32{10, 125}, "unavailableExitCodes cannot include 125"),
		Entry("126 and 127 are accepted", repositoryMonitorValidationTestImage, []int32{126, 127}, ""),
	)

	DescribeTable("bounds the recorded worker termination",
		func(exitCode int32, reason string, wantField string) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			task := &corev1alpha1.Task{
				ObjectMeta: metav1.ObjectMeta{Namespace: defaultNS, GenerateName: "validation-env-outcome-"},
				Spec: corev1alpha1.TaskSpec{
					Type: corev1alpha1.TaskTypeContainer, Image: "busybox:latest",
					Command: []string{"/bin/sh", "-c"}, Args: []string{"exit 1"},
				},
			}
			Expect(k8sClient.Create(ctx, task)).To(Succeed())
			key := client.ObjectKeyFromObject(task)
			defer cleanupTask(context.Background(), key)
			Expect(k8sClient.Get(ctx, key, task)).To(Succeed())
			task.Status.Phase = corev1alpha1.TaskPhaseFailed
			task.Status.ExecutionOutcome = &corev1alpha1.TaskWorkloadExecutionOutcome{
				Phase: corev1alpha1.TaskPhaseFailed, Attempt: 1, RecordedAt: metav1.Now(),
				ExitCode: new(exitCode), TerminationReason: reason,
			}
			err := k8sClient.Status().Update(ctx, task)
			if wantField == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "error: %v", err)
			Expect(err.Error()).To(ContainSubstring(wantField))
		},
		Entry("OOMKilled exit 137", int32(137), "OOMKilled", ""),
		Entry("exit codes above 255", int32(256), "Error", "status.executionOutcome.exitCode"),
		Entry("reasons with spaces", int32(1), "Out of memory", "status.executionOutcome.terminationReason"),
		Entry("reasons longer than 64 characters", int32(1), strings.Repeat("A", 65), "status.executionOutcome.terminationReason"),
	)
})
