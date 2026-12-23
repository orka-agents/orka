/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

func TestRepositoryMonitorReviewValidationRecordsBrokerRefusalSeparately(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorValidationTestScheme(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("validation-refused")
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	reviewTask := repositoryMonitorReviewIngestTestTask("validation-refused-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(reviewTask)
	settings, err := tools.EncodeRepositoryValidationSettings(monitor.Spec.Validation)
	if err != nil {
		t.Fatal(err)
	}
	reviewTask.Annotations[labels.AnnotationRepositoryValidationSettings] = settings
	bindRepositoryMonitorValidationReviewForTest(t, ctx, monitorStore, monitor, reviewTask)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, reviewTask).Build()
	if err := tools.RecordRepositoryValidationRefusal(ctx, monitorStore, k8sClient, reviewTask.Namespace, reviewTask.Name, string(reviewTask.UID),
		"broker_task_identity_changed", "The Task's execution identity changed. token=ghp_abcdefghijklmnopqrstuvwxyz0123456789"); err != nil {
		t.Fatal(err)
	}
	reconciler := &RepositoryMonitorReconciler{Client: k8sClient, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore}
	tampered := reviewTask.DeepCopy()
	tampered.Annotations[labels.AnnotationRepositoryValidationSettings], err = tools.EncodeRepositoryValidationSettings(repositoryMonitorValidationSettingsSpec("2", "4Gi", 30*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	result, pending, err := reconciler.repositoryMonitorReviewValidation(ctx, monitor, tampered)
	if err != nil || pending || result.Status != repositoryMonitorValidationStatusFailed || !strings.Contains(result.Evidence, "stored binding") {
		t.Fatalf("validation = %#v pending=%v err=%v, want binding failure after changing frozen settings", result, pending, err)
	}

	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1,
		State: repositoryMonitorItemStateOpen, HeadSHA: repositoryMonitorTestHeadSHA,
		LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: reviewTask.Name,
	}
	if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
		t.Fatal(err)
	}
	if err := monitorStore.SaveResult(ctx, reviewTask.Namespace, reviewTask.Name, repositoryMonitorReviewResultEnvelope(t, 1, repositoryMonitorTestHeadSHA, repositoryMonitorReviewVerdictPassed)); err != nil {
		t.Fatal(err)
	}

	handled, err := reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, reviewTask)
	if err != nil || !handled {
		t.Fatalf("ingest = (%v, %v), want handled", handled, err)
	}
	records, _, err := monitorStore.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Number: 1, Limit: 1})
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %#v, err = %v", records, err)
	}
	record := records[0]
	if record.ValidationStatus != repositoryMonitorValidationStatusRefused || record.Verdict != repositoryMonitorReviewVerdictNeedsHuman ||
		!strings.Contains(record.ValidationEvidence, "(broker_task_identity_changed)") ||
		!strings.Contains(record.ValidationEvidence, "execution identity changed") ||
		!strings.Contains(record.Summary, "required validation was refused") {
		t.Fatalf("record = %#v, want a refused validation with its typed reason", record)
	}
	if strings.Contains(record.ValidationEvidence, "ghp_abcdefghijklmnopqrstuvwxyz0123456789") {
		t.Fatalf("refusal evidence leaked a credential: %q", record.ValidationEvidence)
	}
	if repositoryMonitorValidationRetryableAfterRepair(record.ValidationStatus) {
		t.Fatal("a refused validation must not be treated as a code failure for repair")
	}
}

func TestRepositoryMonitorReviewValidationIgnoresRefusalForAnotherReviewTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	scheme := repositoryMonitorValidationTestScheme(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("validation-refused-replaced")
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	reviewTask := repositoryMonitorReviewIngestTestTask("validation-refused-replaced-review", monitor.Name, 1, repositoryMonitorTestHeadSHA)
	repositoryMonitorBindValidationForTest(reviewTask)
	freezeRepositoryMonitorValidationReviewForTest(t, ctx, monitorStore, monitor, reviewTask)
	k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, reviewTask).Build()
	if err := tools.RecordRepositoryValidationRefusal(ctx, monitorStore, k8sClient, reviewTask.Namespace, reviewTask.Name, string(reviewTask.UID),
		"broker_prompt_inactive", "The prompt is no longer active."); err != nil {
		t.Fatal(err)
	}
	found, err := tools.FindRepositoryValidationRefusal(ctx, monitorStore, reviewTask.Namespace, tools.RepositoryValidationTaskName(reviewTask), "uid-replacement")
	if err != nil || found != nil {
		t.Fatalf("refusal for another review task UID = %#v err=%v, want none", found, err)
	}
	reconciler := &RepositoryMonitorReconciler{Client: k8sClient, Scheme: scheme, Store: monitorStore}
	replaced := reviewTask.DeepCopy()
	replaced.UID = "uid-replacement"
	bindRepositoryMonitorValidationReviewForTest(t, ctx, monitorStore, monitor, replaced)
	result, pending, err := reconciler.repositoryMonitorReviewValidation(ctx, monitor, replaced)
	if err != nil || pending || result.Status != repositoryMonitorValidationStatusNotRun {
		t.Fatalf("validation = %#v pending=%v err=%v, want not_run for a refusal recorded by another review task", result, pending, err)
	}
}
