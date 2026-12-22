/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/tools"
)

func repositoryMonitorValidationSettingsSpec(cpu, memory string, timeout time.Duration) corev1alpha1.RepositoryMonitorValidationSpec {
	limits := &corev1alpha1.RepositoryMonitorValidationResourceList{}
	if cpu != "" {
		quantity := resource.MustParse(cpu)
		limits.CPU = &quantity
	}
	if memory != "" {
		quantity := resource.MustParse(memory)
		limits.Memory = &quantity
	}
	return corev1alpha1.RepositoryMonitorValidationSpec{
		Image:     repositoryMonitorValidationTestImage,
		Resources: &corev1alpha1.RepositoryMonitorValidationResources{Limits: limits},
		Timeout:   &metav1.Duration{Duration: timeout},
	}
}

func applyRepositoryMonitorValidationSettings(t *testing.T, reviewTask, validationTask *corev1alpha1.Task, spec corev1alpha1.RepositoryMonitorValidationSpec) {
	t.Helper()
	encoded, err := tools.EncodeRepositoryValidationSettings(spec)
	if err != nil {
		t.Fatal(err)
	}
	reviewTask.Annotations[labels.AnnotationRepositoryValidationSettings] = encoded
	settings, err := tools.DecodeRepositoryValidationSettings(encoded)
	if err != nil {
		t.Fatal(err)
	}
	validationTask.Spec.Resources = settings.Resources
	validationTask.Spec.Timeout = &metav1.Duration{Duration: settings.Timeout}
}

func TestRepositoryMonitorValidationRejectsSettingsChangedAfterReviewBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	bindingStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorValidationRuntimeScheme(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("validation-settings-runtime")
	monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("2", "4Gi", 30*time.Minute)
	reviewTask := repositoryMonitorReviewIngestTestTask("validation-settings-runtime-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(reviewTask)
	validationTask := repositoryMonitorValidationTaskForTest(monitor, reviewTask, corev1alpha1.TaskPhasePending, repositoryMonitorTestHeadSHA)
	applyRepositoryMonitorValidationSettings(t, reviewTask, validationTask, monitor.Spec.Validation)
	seedRepositoryMonitorValidationBindingForTest(t, ctx, bindingStore, monitor, reviewTask, validationTask, repositoryMonitorValidationTestCommand)
	commandSecret := repositoryMonitorValidationCommandSecretForTest(reviewTask, validationTask, repositoryMonitorValidationTestCommand)

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, reviewTask, validationTask, commandSecret).Build()
	reconciler := &TaskReconciler{Client: k8sClient, APIReader: k8sClient, RepositoryValidationBindings: bindingStore}
	if validation, err := reconciler.repositoryMonitorValidationTask(ctx, validationTask); !validation || err != nil {
		t.Fatalf("repositoryMonitorValidationTask() = (%v, %v), want the bound validation Task accepted", validation, err)
	}

	raised := repositoryMonitorValidationSettingsSpec("32", "128Gi", 90*time.Minute)
	tamperedReview := reviewTask.DeepCopy()
	tamperedValidation := validationTask.DeepCopy()
	applyRepositoryMonitorValidationSettings(t, tamperedReview, tamperedValidation, raised)
	if err := k8sClient.Update(ctx, tamperedReview); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Update(ctx, tamperedValidation); err != nil {
		t.Fatal(err)
	}
	validation, err := reconciler.repositoryMonitorValidationTask(ctx, tamperedValidation)
	if !validation || !errors.Is(err, errRepositoryMonitorValidationConfinement) {
		t.Fatalf("repositoryMonitorValidationTask() = (%v, %v), want confinement failure after both Tasks were raised together", validation, err)
	}
}

func TestRepositoryMonitorReviewValidationRejectsSettingsChangedAfterReviewBinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorValidationTestScheme(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("validation-settings-ingest")
	monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("2", "4Gi", 30*time.Minute)
	reviewTask := repositoryMonitorReviewIngestTestTask("validation-settings-ingest-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(reviewTask)
	validationTask := repositoryMonitorValidationTaskForTest(monitor, reviewTask, corev1alpha1.TaskPhaseSucceeded, repositoryMonitorTestHeadSHA)
	applyRepositoryMonitorValidationSettings(t, reviewTask, validationTask, monitor.Spec.Validation)
	seedRepositoryMonitorValidationBindingForTest(t, ctx, monitorStore, monitor, reviewTask, validationTask, repositoryMonitorValidationTestCommand)
	commandSecret := repositoryMonitorValidationCommandSecretForTest(reviewTask, validationTask, repositoryMonitorValidationTestCommand)

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, reviewTask, validationTask, commandSecret).Build()
	reconciler := &RepositoryMonitorReconciler{Client: k8sClient, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore}
	result, _, err := reconciler.repositoryMonitorReviewValidation(ctx, monitor, reviewTask)
	if err != nil || result.Status != repositoryMonitorValidationStatusPassed {
		t.Fatalf("repositoryMonitorReviewValidation() = (%#v, %v), want the bound validation to pass", result, err)
	}

	raised := repositoryMonitorValidationSettingsSpec("32", "128Gi", 90*time.Minute)
	tamperedReview := reviewTask.DeepCopy()
	tamperedValidation := validationTask.DeepCopy()
	applyRepositoryMonitorValidationSettings(t, tamperedReview, tamperedValidation, raised)
	if err := k8sClient.Update(ctx, tamperedReview); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Update(ctx, tamperedValidation); err != nil {
		t.Fatal(err)
	}
	result, pending, err := reconciler.repositoryMonitorReviewValidation(ctx, monitor, tamperedReview)
	if err != nil || pending || result.Status != repositoryMonitorValidationStatusFailed {
		t.Fatalf("repositoryMonitorReviewValidation() = (%#v, %v, %v), want failed after both Tasks were raised together", result, pending, err)
	}
}

func TestRepositoryMonitorReviewValidationBindingStoreOutageStaysRetryable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorValidationTestScheme(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("validation-settings-outage")
	monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("2", "4Gi", 30*time.Minute)
	reviewTask := repositoryMonitorReviewIngestTestTask("validation-settings-outage-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(reviewTask)
	validationTask := repositoryMonitorValidationTaskForTest(monitor, reviewTask, corev1alpha1.TaskPhaseSucceeded, repositoryMonitorTestHeadSHA)
	applyRepositoryMonitorValidationSettings(t, reviewTask, validationTask, monitor.Spec.Validation)
	seedRepositoryMonitorValidationBindingForTest(t, ctx, monitorStore, monitor, reviewTask, validationTask, repositoryMonitorValidationTestCommand)

	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, reviewTask, validationTask).Build()
	outage := errors.New("temporary binding store outage")
	reconciler := &RepositoryMonitorReconciler{
		Client: k8sClient,
		Scheme: scheme,
		Store:  repositoryMonitorValidationBindingErrorStore{RepositoryMonitorStore: monitorStore, err: outage},
	}
	result, _, err := reconciler.repositoryMonitorReviewValidation(ctx, monitor, reviewTask)
	if !errors.Is(err, outage) {
		t.Fatalf("repositoryMonitorReviewValidation() = (%#v, %v), want the retryable store error", result, err)
	}
	if result.Status == repositoryMonitorValidationStatusPassed || result.Status == repositoryMonitorValidationStatusFailed {
		t.Fatalf("status = %q during a store outage, want no verdict", result.Status)
	}
}
