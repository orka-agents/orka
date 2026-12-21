package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
)

func TestRepositoryMonitorEnvironmentFailedValidationSettlesAtNeedsHuman(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name            string
		reviewerVerdict string
		exitCode        int32
		reason          string
		codes           []int32
		wantVerdict     string
		wantRepairable  bool
		wantStatus      string
		wantEvent       bool
	}{
		{name: "passed with declared exit", reviewerVerdict: repositoryMonitorReviewVerdictPassed, exitCode: 10, reason: "Error", codes: []int32{10},
			wantVerdict: repositoryMonitorReviewVerdictNeedsHuman, wantStatus: repositoryMonitorValidationStatusEnvFailed, wantEvent: true},
		{name: "passed with OOMKilled", reviewerVerdict: repositoryMonitorReviewVerdictPassed, exitCode: 137, reason: repositoryMonitorValidationOOMKilledReason,
			wantVerdict: repositoryMonitorReviewVerdictNeedsHuman, wantStatus: repositoryMonitorValidationStatusEnvFailed, wantEvent: true},
		{name: "needs_changes with real failure stays repairable", reviewerVerdict: repositoryMonitorReviewVerdictNeedsChanges, exitCode: 1, reason: "Error", codes: []int32{10},
			wantVerdict: repositoryMonitorReviewVerdictNeedsChanges, wantRepairable: true, wantStatus: repositoryMonitorValidationStatusFailed},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := repositoryMonitorValidationTestScheme(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("envfail-" + repositoryMonitorShortHash(tt.name))
			monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
			monitor.Spec.Validation.UnavailableExitCodes = tt.codes
			reviewTask := repositoryMonitorReviewIngestTestTask("review-"+repositoryMonitorShortHash(tt.name), monitor.Name, 1, repositoryMonitorTestHeadSHA)
			repositoryMonitorBindValidationForTest(reviewTask)
			validationTask := repositoryMonitorExecutedValidationTaskForTest(tt.exitCode, tt.reason)(monitor, reviewTask)
			if tt.reason == repositoryMonitorValidationOOMKilledReason {
				monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("", "3Gi", tools.RepositoryValidationTimeout)
				applyRepositoryMonitorValidationSettings(t, reviewTask, validationTask, monitor.Spec.Validation)
			}
			validationTask.Annotations[labels.AnnotationRepositoryValidationCommandDigest] = tools.RepositoryValidationCommandDigest(repositoryMonitorValidationTestCommand)
			seedRepositoryMonitorValidationBindingForTest(t, ctx, monitorStore, monitor, reviewTask, validationTask, repositoryMonitorValidationTestCommand)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				monitor, reviewTask, validationTask,
				repositoryMonitorValidationCommandSecretForTest(reviewTask, validationTask, repositoryMonitorValidationTestCommand),
			).Build()
			reconciler := &RepositoryMonitorReconciler{Client: k8sClient, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore}
			item := &store.MonitorItem{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
				Kind: repositoryMonitorPullRequestKind, ItemKey: "1", Number: 1,
				State: repositoryMonitorItemStateOpen, HeadSHA: repositoryMonitorTestHeadSHA,
				LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: reviewTask.Name,
			}
			if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			if err := monitorStore.SaveResult(ctx, reviewTask.Namespace, reviewTask.Name, repositoryMonitorReviewResultEnvelope(t, 1, repositoryMonitorTestHeadSHA, tt.reviewerVerdict)); err != nil {
				t.Fatal(err)
			}
			handled, err := reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, reviewTask)
			if err != nil || !handled {
				t.Fatalf("ingest handled=%v err=%v", handled, err)
			}
			records, _, err := monitorStore.ListReviewRecords(ctx, store.ReviewRecordFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, Number: 1, Limit: 5})
			if err != nil || len(records) != 1 {
				t.Fatalf("records = %#v err=%v, want one", records, err)
			}
			record := records[0]
			if record.Verdict != tt.wantVerdict || record.Repairable != tt.wantRepairable || record.ValidationStatus != tt.wantStatus {
				t.Fatalf("record verdict/repairable/status = %q/%v/%q, want %q/%v/%q", record.Verdict, record.Repairable, record.ValidationStatus, tt.wantVerdict, tt.wantRepairable, tt.wantStatus)
			}
			if tt.wantEvent && !strings.Contains(record.Summary, repositoryMonitorValidationEnvFailedSummary) {
				t.Fatalf("summary = %q, want the environment failure explanation", record.Summary)
			}
			events, _, err := monitorStore.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: "review_verdict_downgraded", Limit: 5})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, event := range events {
				found = found || strings.Contains(event.MetadataJSON, "validation_environment_failed")
			}
			if found != tt.wantEvent {
				t.Fatalf("validation_environment_failed downgrade event = %v, want %v (events %#v)", found, tt.wantEvent, events)
			}
			updated, err := monitorStore.GetMonitorItem(ctx, monitor.Namespace, monitor.Name, repositoryMonitorPullRequestKind, "1")
			if err != nil {
				t.Fatal(err)
			}
			fresh, err := reconciler.repositoryMonitorReviewedHeadFresh(ctx, monitor, updated, repositoryMonitorTestHeadSHA)
			if err != nil || !fresh {
				t.Fatalf("fresh = %v err=%v, want the reviewed head to stay fresh", fresh, err)
			}
			if !tt.wantEvent {
				return
			}
			state, description, err := reconciler.repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: 1, State: "open", HeadSHA: repositoryMonitorTestHeadSHA, MergeableState: "clean"}, updated)
			if err != nil || state != repositoryMonitorStatusFailure || description != repositoryMonitorReadinessValidationEnvFailed {
				t.Fatalf("readiness = %s %q err=%v, want failure %q", state, description, err, repositoryMonitorReadinessValidationEnvFailed)
			}
			changed := monitor.DeepCopy()
			changed.Spec.Validation.Image = "ghcr.io/example/rebuilt-validation@sha256:" + strings.Repeat("c", 64)
			fresh, err = reconciler.repositoryMonitorReviewedHeadFresh(ctx, changed, updated, repositoryMonitorTestHeadSHA)
			if err != nil || fresh {
				t.Fatalf("fresh after image change = %v err=%v, want the head eligible again", fresh, err)
			}
			if tt.reason == repositoryMonitorValidationOOMKilledReason {
				assertRepositoryMonitorOOMReviewRetriesAfterMemoryIncrease(t, reconciler, changed, updated, &record)
			}
		})
	}
}

func TestRepositoryMonitorBlockingFindingSurvivesValidationInfrastructureFailure(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name       string
		status     string
		verdict    string
		repairable bool
		reported   string
	}{
		{"environment failure", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictNeedsChanges, true, ""},
		{"unavailable", repositoryMonitorValidationStatusUnavailable, repositoryMonitorReviewVerdictNeedsChanges, true, ""},
		{"unsupported escalation with environment failure", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictNeedsChanges, true, repositoryMonitorReviewVerdictNeedsHuman},
		{"unsupported escalation with unavailable validation", repositoryMonitorValidationStatusUnavailable, repositoryMonitorReviewVerdictNeedsChanges, true, repositoryMonitorReviewVerdictNeedsHuman},
		{"non-repairable", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictNeedsChanges, false, ""},
		{"security-sensitive", repositoryMonitorValidationStatusEnvFailed, repositoryMonitorReviewVerdictSecuritySensitive, false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			monitorStore := setupControllerSQLiteStore(t)
			scheme := repositoryMonitorValidationTestScheme(t)
			monitor := repositoryMonitorReviewIngestTestMonitor("blocking-validation")
			monitor.Spec.Review.BlockingPriority = "P1"
			monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
			monitor.Spec.Validation.UnavailableExitCodes = []int32{10}
			reviewTask := repositoryMonitorReviewIngestTestTask("review-blocking", monitor.Name, 1, repositoryMonitorTestHeadSHA)
			if test.reported != "" {
				reviewTask.Spec.Prompt = repositoryMonitorReviewerConcernContract + reviewTask.Spec.Prompt
			}
			repositoryMonitorBindValidationForTest(reviewTask)
			validationTask := repositoryMonitorExecutedValidationTaskForTest(10, "Error")(monitor, reviewTask)
			if test.status == repositoryMonitorValidationStatusUnavailable {
				validationTask.Status.ExecutionOutcome = nil
				validationTask.Status.Message = "Validation task stopped before executing the command."
			}
			seedRepositoryMonitorValidationBindingForTest(t, ctx, monitorStore, monitor, reviewTask, validationTask, repositoryMonitorValidationTestCommand)
			k8sClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				monitor, reviewTask, validationTask,
				repositoryMonitorValidationCommandSecretForTest(reviewTask, validationTask, repositoryMonitorValidationTestCommand),
			).Build()
			reconciler := &RepositoryMonitorReconciler{Client: k8sClient, Scheme: scheme, Store: monitorStore, ResultStore: monitorStore}
			item := &store.MonitorItem{
				MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
				ItemKey: "1", Number: 1, State: repositoryMonitorItemStateOpen, HeadSHA: repositoryMonitorTestHeadSHA,
				LastVerdict: repositoryMonitorRunPhaseQueued, LastReviewID: reviewTask.Name,
			}
			if err := monitorStore.UpsertMonitorItem(ctx, item); err != nil {
				t.Fatal(err)
			}
			result := repositoryMonitorReviewResultEnvelopeWith(t, 1, item.HeadSHA, test.verdict, func(payload map[string]any) {
				payload["repairable"] = test.repairable
				if test.reported != "" {
					payload["verdict"] = test.reported
					payload["repairable"] = false
				}
				if test.verdict == repositoryMonitorReviewVerdictSecuritySensitive {
					payload["security"] = map[string]any{"status": test.verdict, "notes": "Security finding."}
				}
			})
			if err := monitorStore.SaveResult(ctx, reviewTask.Namespace, reviewTask.Name, result); err != nil {
				t.Fatal(err)
			}
			if handled, err := reconciler.ingestCompletedRepositoryMonitorReviewTask(ctx, monitor, item, reviewTask); err != nil || !handled {
				t.Fatalf("ingest handled=%v err=%v", handled, err)
			}
			assertRepositoryMonitorBlockingValidationRecord(t, reconciler, monitor, item, test.verdict, test.repairable, test.status, validationTask.Status.Message)
		})
	}
}

func assertRepositoryMonitorBlockingValidationRecord(t *testing.T, reconciler *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, verdict string, repairable bool, status, evidence string) {
	t.Helper()
	ctx := t.Context()
	record, err := reconciler.Store.GetReviewRecord(ctx, monitor.Namespace, item.LastReviewID)
	if err != nil {
		t.Fatal(err)
	}
	if record.Verdict != verdict || record.Repairable != repairable || record.ValidationStatus != status || !strings.Contains(record.ValidationEvidence, evidence) {
		t.Fatalf("review verdict/repairable/validation/evidence = %s/%v/%s/%q, want %s/%v/%s containing %q", record.Verdict, record.Repairable, record.ValidationStatus, record.ValidationEvidence, verdict, repairable, status, evidence)
	}
	if verdict == repositoryMonitorReviewVerdictNeedsChanges {
		want := "Required validation was unavailable"
		if status == repositoryMonitorValidationStatusEnvFailed {
			want = repositoryMonitorValidationEnvFailedSummary
		}
		if !strings.Contains(record.Summary, want) {
			t.Fatalf("summary %q missing %q", record.Summary, want)
		}
	}
	if verdict == repositoryMonitorReviewVerdictSecuritySensitive && record.SecurityStatus != verdict {
		t.Fatalf("security status = %q, want %q", record.SecurityStatus, verdict)
	}
	findings, err := repositoryMonitorReviewFindingsFromRecord(record)
	if err != nil || len(findings) != 1 || findings[0].Priority != "P1" || !repositoryMonitorFindingBlocks(monitor.Spec, findings[0]) {
		t.Fatalf("findings = %+v err=%v, want one open blocking P1 finding", findings, err)
	}
	state, description, err := reconciler.repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: item.Number, State: "open", HeadSHA: item.HeadSHA, MergeableState: "clean"}, item)
	allowsAutomerge, checkErr := reconciler.repositoryMonitorReviewRecordAllowsAutomerge(ctx, monitor, record)
	if checkErr != nil {
		t.Fatal(checkErr)
	}
	if err != nil || (state != repositoryMonitorStatusFailure && state != repositoryMonitorStatusPending) || allowsAutomerge {
		t.Fatalf("readiness = %s %q err=%v, want an unready head with validation still blocking automerge", state, description, err)
	}
	events, _, err := reconciler.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, EventType: "review_verdict_downgraded"})
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if strings.Contains(event.MetadataJSON, "validation_"+status) {
			t.Fatalf("unexpected validation downgrade: %+v", event)
		}
	}
}

func assertRepositoryMonitorOOMReviewRetriesAfterMemoryIncrease(t *testing.T, reconciler *RepositoryMonitorReconciler, monitor *corev1alpha1.RepositoryMonitor, item *store.MonitorItem, record *store.ReviewRecord) {
	t.Helper()
	monitor.Spec.Validation = repositoryMonitorValidationSettingsSpec("", "4Gi", tools.RepositoryValidationTimeout)
	fresh, err := reconciler.repositoryMonitorReviewedHeadFresh(t.Context(), monitor, item, repositoryMonitorTestHeadSHA)
	if err != nil || fresh {
		t.Fatalf("fresh after memory increase = %v err=%v, want the same head eligible again", fresh, err)
	}
	if err := reconciler.applyRepositoryMonitorReviewRecordToItem(t.Context(), monitor, item, record, ""); err != nil {
		t.Fatal(err)
	}
	if item.LastReviewedHeadSHA != "" {
		t.Fatalf("ingest with new memory limit marked the old review fresh: %s", item.LastReviewedHeadSHA)
	}
}

func TestRepositoryMonitorReadinessKeepsGenericMessageForOtherNeedsHumanReviews(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	monitor := repositoryMonitorReviewIngestTestMonitor("envfail-readiness-generic")
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
	downgraded := "Verdict downgraded from passed to needs_human. " + repositoryMonitorValidationEnvFailedSummary
	needsHuman := repositoryMonitorReviewOutcomeDescription(repositoryMonitorReviewVerdictNeedsHuman)
	securitySensitive := repositoryMonitorReviewOutcomeDescription(repositoryMonitorReviewVerdictSecuritySensitive)
	for _, tt := range []struct {
		status  string
		headSHA string
		verdict string
		summary string
		want    string
	}{
		{status: repositoryMonitorValidationStatusUnavailable, headSHA: repositoryMonitorTestHeadSHA, verdict: repositoryMonitorReviewVerdictNeedsHuman, want: needsHuman},
		{status: repositoryMonitorValidationStatusEnvFailed, headSHA: "older-head", verdict: repositoryMonitorReviewVerdictNeedsHuman, summary: downgraded, want: needsHuman},
		{status: repositoryMonitorValidationStatusEnvFailed, headSHA: repositoryMonitorTestHeadSHA, verdict: repositoryMonitorReviewVerdictSecuritySensitive, summary: "Security finding.", want: securitySensitive},
		{status: repositoryMonitorValidationStatusEnvFailed, headSHA: repositoryMonitorTestHeadSHA, verdict: repositoryMonitorReviewVerdictNeedsHuman, summary: "Reviewer asked for a human.", want: needsHuman},
		{status: repositoryMonitorValidationStatusEnvFailed, headSHA: repositoryMonitorTestHeadSHA, verdict: repositoryMonitorReviewVerdictNeedsHuman, summary: downgraded, want: repositoryMonitorReadinessValidationEnvFailed},
	} {
		record := &store.ReviewRecord{
			ID: "review-" + repositoryMonitorShortHash(tt.status+tt.headSHA+tt.verdict+tt.summary), MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
			Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: tt.headSHA, TaskName: "review",
			Verdict: tt.verdict, Summary: tt.summary, ValidationImage: repositoryMonitorValidationTestImage,
			ValidationStatus: tt.status, CreatedAt: time.Now(),
		}
		if err := monitorStore.CreateReviewRecord(ctx, record); err != nil {
			t.Fatal(err)
		}
		item := &store.MonitorItem{
			MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
			ItemKey: "1", Number: 1, HeadSHA: repositoryMonitorTestHeadSHA, LastReviewID: record.ID,
			LastVerdict: tt.verdict, LastReviewedHeadSHA: repositoryMonitorTestHeadSHA,
		}
		state, description, err := reconciler.repositoryMonitorReadyOutcome(ctx, monitor, repositoryMonitorPullRequest{Number: 1, State: "open", HeadSHA: repositoryMonitorTestHeadSHA, MergeableState: "clean"}, item)
		if err != nil || state != repositoryMonitorStatusFailure || description != tt.want {
			t.Fatalf("%s/%s/%q on %s: readiness = %s %q err=%v, want failure %q", tt.status, tt.verdict, tt.summary, tt.headSHA, state, description, err, tt.want)
		}
	}
}

func TestRepositoryMonitorEnvironmentFailedRepairValidationDoesNotCountAsAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	monitorStore := setupControllerSQLiteStore(t)
	maxRetries := int32(0)
	monitor := repositoryMonitorReviewIngestTestMonitor("envfail-repair-attempts")
	monitor.Spec.Validation.Image = repositoryMonitorValidationTestImage
	monitor.Spec.Repair.MaxValidationRetries = &maxRetries
	completedAt := time.Now().Add(-3 * time.Minute)
	job := &store.RepairJob{
		ID: "repair-envfail", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		PRNumber: 1, Phase: repositoryMonitorRepairPhaseSucceeded, PushedSHA: repositoryMonitorTestHeadSHA,
		CompletedAt: &completedAt,
	}
	if err := monitorStore.CreateRepairJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	item := &store.MonitorItem{
		MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorPullRequestKind,
		ItemKey: "1", Number: 1, State: repositoryMonitorItemStateOpen, HeadSHA: repositoryMonitorTestHeadSHA,
	}
	reconciler := &RepositoryMonitorReconciler{Store: monitorStore}
	reviewTask := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "envfail-review", UID: types.UID("envfail-review-uid")}}
	record := &store.ReviewRecord{
		ID: "review-envfail", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Kind: repositoryMonitorPullRequestKind, Number: 1, HeadSHA: repositoryMonitorTestHeadSHA,
		TaskName: reviewTask.Name, Verdict: repositoryMonitorReviewVerdictNeedsHuman,
		ValidationTask: tools.RepositoryValidationTaskName(reviewTask), ValidationImage: repositoryMonitorValidationTestImage,
		ValidationStatus: repositoryMonitorValidationStatusEnvFailed, CreatedAt: time.Now().Add(-2 * time.Minute),
	}
	if err := monitorStore.CreateReviewRecord(ctx, record); err != nil {
		t.Fatal(err)
	}
	if err := reconciler.applyRepositoryMonitorReviewRecordToItem(ctx, monitor, item, record, ""); err != nil {
		t.Fatal(err)
	}
	job, err := monitorStore.GetRepairJob(ctx, monitor.Namespace, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if job.ValidationAttempts != 0 || job.LastError != "" {
		t.Fatalf("repair job attempts %d error %q, want an environment failure not to count", job.ValidationAttempts, job.LastError)
	}
	if item.LastReviewedHeadSHA != repositoryMonitorTestHeadSHA {
		t.Fatalf("fresh head = %q, want the environment-failed head settled", item.LastReviewedHeadSHA)
	}
}
