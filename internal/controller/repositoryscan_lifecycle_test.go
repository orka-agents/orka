package controller

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
)

type scanLifecycleFixture struct {
	r    *RepositoryScanReconciler
	db   store.SecurityStore
	scan *corev1alpha1.RepositoryScan
	run  *store.ScanRun
	task *corev1alpha1.Task
}

func newScanLifecycleFixture(t *testing.T, taskPhase corev1alpha1.TaskPhase, edit func(*corev1alpha1.RepositoryScanSpec)) *scanLifecycleFixture {
	t.Helper()
	scan := &corev1alpha1.RepositoryScan{
		ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: defaultNS, UID: "scan-uid", Generation: 1},
		Spec: corev1alpha1.RepositoryScanSpec{RepoURL: "https://github.com/example/repo", Schedule: "0 0 * * *",
			AnalysisAgentRef: corev1alpha1.AgentReference{Name: "analysis"}},
		Status: corev1alpha1.RepositoryScanStatus{Phase: repositoryScanPhaseScanning, LastScanID: "scan_a", LastProcessedCommit: "abc"},
	}
	db := setupControllerSQLiteStore(t)
	run := &store.ScanRun{ID: "scan_a", Namespace: scan.Namespace, RepositoryScan: scan.Name, RepositoryScanUID: string(scan.UID),
		RepositoryScanGeneration: scan.Generation, RepositoryScanSpecDigest: security.ScanRunSpecDigest(scan),
		TaskName: "threat-model", Mode: "manual", Phase: scanRunPhaseRunning}
	require.NoError(t, db.CreateScanRun(t.Context(), run))
	if taskPhase == corev1alpha1.TaskPhaseSucceeded {
		run.Phase, run.CompletedAt = scanRunPhaseSucceeded, new(time.Now().UTC().Truncate(time.Second).Add(123*time.Millisecond))
		require.NoError(t, db.UpdateScanRun(t.Context(), run))
	}
	edit(&scan.Spec)
	scan.Generation++
	task := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: run.TaskName, Namespace: scan.Namespace, Labels: map[string]string{
		labels.LabelSecurityTarget: scan.Name, labels.LabelSecurityScanID: run.ID, labels.LabelSecurityStage: security.StageThreatModel,
	}}, Status: corev1alpha1.TaskStatus{Phase: taskPhase}}
	cl := repositoryScanRunTestClient(t, repositoryScanTestObjects(scan, task, repositoryScanTestAgent("analysis"))...)
	return &scanLifecycleFixture{r: &RepositoryScanReconciler{Client: cl, Scheme: cl.Scheme(), SecurityStore: db, ResultStore: db},
		db: db, scan: scan, run: run, task: task}
}

func (f *scanLifecycleFixture) reconcile(t *testing.T) *corev1alpha1.RepositoryScan {
	t.Helper()
	_, err := f.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.scan)})
	require.NoError(t, err)
	current := &corev1alpha1.RepositoryScan{}
	require.NoError(t, f.r.Get(t.Context(), client.ObjectKeyFromObject(f.scan), current))
	return current
}

func TestScanRunSurvivesEditsThatDoNotChangeWhatItScans(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*corev1alpha1.RepositoryScanSpec)
		kept bool
	}{
		{name: "suspend", edit: func(s *corev1alpha1.RepositoryScanSpec) { s.Suspend = new(true) }, kept: true},
		{name: "schedule", edit: func(s *corev1alpha1.RepositoryScanSpec) { s.Schedule = "0 6 * * *" }, kept: true},
		{name: "time zone", edit: func(s *corev1alpha1.RepositoryScanSpec) { s.TimeZone = new("Europe/Berlin") }, kept: true},
		{name: "branch", edit: func(s *corev1alpha1.RepositoryScanSpec) { s.Branch = "release" }},
		{name: "read credential", edit: func(s *corev1alpha1.RepositoryScanSpec) {
			s.ReadCredentialRef = &corev1.LocalObjectReference{Name: "other"}
		}},
		{name: "suspend and branch", edit: func(s *corev1alpha1.RepositoryScanSpec) { s.Suspend, s.Branch = new(true), "release" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newScanLifecycleFixture(t, corev1alpha1.TaskPhaseRunning, tt.edit)
			for range 4 {
				f.reconcile(t)
			}
			run, err := f.db.GetScanRun(t.Context(), f.scan.Namespace, f.run.ID)
			require.NoError(t, err)
			require.Equal(t, tt.kept, activeScanRunPhase(run.Phase), run.Phase)
			taskErr := f.r.Get(t.Context(), client.ObjectKeyFromObject(f.task), &corev1alpha1.Task{})
			require.Equal(t, tt.kept, taskErr == nil)
			if !tt.kept {
				require.True(t, apierrors.IsNotFound(taskErr))
			}
		})
	}
}

func TestScanRunWithoutSpecDigestStillBindsToItsGeneration(t *testing.T) {
	scan := &corev1alpha1.RepositoryScan{ObjectMeta: metav1.ObjectMeta{Name: "nightly", Namespace: defaultNS, UID: "scan-uid", Generation: 2}}
	run := &store.ScanRun{Namespace: defaultNS, RepositoryScan: scan.Name, RepositoryScanUID: "scan-uid", RepositoryScanGeneration: 1}
	require.False(t, security.ScanRunMatchesRepositoryScan(run, scan))
	run.RepositoryScanGeneration = 2
	require.True(t, security.ScanRunMatchesRepositoryScan(run, scan))
	run.RepositoryScanSpecDigest, run.RepositoryScanGeneration = security.ScanRunSpecDigest(scan), 3
	require.False(t, security.ScanRunMatchesRepositoryScan(run, scan))
}

func TestSuspendedScanStatusSettlesAndResumes(t *testing.T) {
	f := newScanLifecycleFixture(t, corev1alpha1.TaskPhaseSucceeded, func(s *corev1alpha1.RepositoryScanSpec) { s.Suspend = new(true) })
	f.reconcile(t)
	settled := f.reconcile(t)
	statusWrites := countScanStatusWrites(t, f)
	require.Equal(t, repositoryScanPhaseSuspended, settled.Status.Phase)
	require.Equal(t, f.run.ID, settled.Status.LastScanID)
	for range 3 {
		require.Equal(t, settled.ResourceVersion, f.reconcile(t).ResourceVersion, "an unchanged suspended scan must not rewrite its status")
	}
	require.Zero(t, *statusWrites)

	settled.Spec.Suspend = new(false)
	settled.Spec.Schedule = ""
	settled.Generation++
	require.NoError(t, f.r.Update(t.Context(), settled))
	require.NoError(t, f.r.Delete(t.Context(), f.task))
	resumed := f.reconcile(t)
	require.Equal(t, repositoryScanPhaseReady, resumed.Status.Phase)
	require.Equal(t, f.run.ID, resumed.Status.LastScanID)
}

func TestSuspendedScanStaysSuspendedWhenItsRunHasNothingToReview(t *testing.T) {
	for _, skipped := range []int{0, 2} {
		f := newScanLifecycleFixture(t, corev1alpha1.TaskPhaseRunning, func(s *corev1alpha1.RepositoryScanSpec) { s.Suspend = new(true) })
		f.run.Mode, f.run.SliceCount, f.run.SkippedSliceCount = scanModeIncremental, skipped, skipped
		scan := f.reconcile(t)
		progressed, err := f.r.progressScanRunAfterMapper(t.Context(), scan, f.run)
		require.NoError(t, err)
		require.True(t, progressed)
		require.Equal(t, scanRunPhaseSucceeded, f.run.Phase)
		current := &corev1alpha1.RepositoryScan{}
		require.NoError(t, f.r.Get(t.Context(), client.ObjectKeyFromObject(scan), current))
		require.Equal(t, repositoryScanPhaseSuspended, current.Status.Phase)
		require.True(t, meta.IsStatusConditionFalse(current.Status.Conditions, readyConditionType))
		require.NotNil(t, current.Status.LastSuccessfulScanAt)
	}
}

func TestPatchTaskSettlesItsFindingAfterARescan(t *testing.T) {
	for _, phase := range []corev1alpha1.TaskPhase{corev1alpha1.TaskPhaseFailed, corev1alpha1.TaskPhaseCancelled} {
		t.Run(string(phase), func(t *testing.T) {
			f := newPatchIngestFixture(t, "rescan")
			task := patchTaskForFixture(f, true)
			task.Status.Phase = phase
			finding, err := f.store.GetFinding(t.Context(), f.finding.Namespace, f.finding.ID)
			require.NoError(t, err)
			finding.State, finding.PatchProposalID = findingStatePatchPending, f.proposal.ID
			require.NoError(t, f.store.UpsertFinding(t.Context(), finding))
			again := *finding
			again.ScanRunID, again.State, again.PatchProposalID = "scan_next", findingStateOpen, ""
			require.NoError(t, f.reconciler.mergeExistingFinding(t.Context(), f.scan, &again))
			require.NoError(t, f.store.UpsertObservedFinding(t.Context(), &again))

			require.NoError(t, f.reconciler.ingestPatchTask(t.Context(), f.scan, task))
			assertPatchIngestState(t, f, scanRunPhaseFailed, findingStateOpen)
		})
	}
}

type findingWriteCounter struct {
	store.SecurityStore
	writes int
}

func (s *findingWriteCounter) ProjectFindingPatchIfCurrent(ctx context.Context, namespace, id string, projection store.FindingPatchProjection) (bool, error) {
	s.writes++
	return s.SecurityStore.ProjectFindingPatchIfCurrent(ctx, namespace, id, projection)
}

func TestSettledPatchTaskDoesNotRewriteItsFinding(t *testing.T) {
	for _, status := range []string{scanRunPhaseFailed, patchProposalStatusPROpened} {
		t.Run(status, func(t *testing.T) {
			f := newPatchIngestFixture(t, "settled")
			task := patchTaskForFixture(f, true)
			task.Status.Phase = corev1alpha1.TaskPhaseFailed
			finding, err := f.store.GetFinding(t.Context(), f.finding.Namespace, f.finding.ID)
			require.NoError(t, err)
			finding.State, finding.PatchProposalID = findingStatePatchPending, f.proposal.ID
			require.NoError(t, f.store.UpsertFinding(t.Context(), finding))
			counter := &findingWriteCounter{SecurityStore: f.reconciler.SecurityStore}
			f.reconciler.SecurityStore = counter
			state := findingStateOpen
			if status == patchProposalStatusPROpened {
				state = findingStatePROpen
			}
			for range 3 {
				current, err := f.store.GetFinding(t.Context(), finding.Namespace, finding.ID)
				require.NoError(t, err)
				proposal := *f.proposal
				proposal.Status, proposal.PRNumber, proposal.PRURL = status, new(7), "https://github.com/example/repo/pull/7"
				require.NoError(t, f.reconciler.projectPatchProposal(t.Context(), current, &proposal, state))
			}
			require.Equal(t, 1, counter.writes, "a repeated reconcile must not write a finding that a newer patch may have claimed")
		})
	}
}

func TestSupersededPatchTaskSettlesOnlyItsProposal(t *testing.T) {
	for phase, want := range map[corev1alpha1.TaskPhase]string{
		corev1alpha1.TaskPhaseRunning: scanRunPhasePending, corev1alpha1.TaskPhaseFailed: scanRunPhaseFailed,
		corev1alpha1.TaskPhaseCancelled: scanRunPhaseFailed, corev1alpha1.TaskPhaseSucceeded: scanRunPhaseFailed,
	} {
		t.Run(string(phase), func(t *testing.T) {
			f := newPatchIngestFixture(t, "superseded")
			task := patchTaskForFixture(f, true)
			task.Status.Phase = phase
			claimFindingForPatch(t, f, "newer-proposal")
			require.NoError(t, f.reconciler.ingestPatchTask(t.Context(), f.scan, task))
			assertPatchIngestState(t, f, want, findingStatePatchPending)
		})
	}
}

func claimFindingForPatch(t *testing.T, f patchIngestFixture, proposalID string) {
	t.Helper()
	finding, err := f.store.GetFinding(t.Context(), f.finding.Namespace, f.finding.ID)
	require.NoError(t, err)
	finding.State, finding.PatchProposalID = findingStatePatchPending, proposalID
	require.NoError(t, f.store.UpsertFinding(t.Context(), finding))
}

type afterProposalUpdateStore struct {
	store.SecurityStore
	after func()
}

func (s *afterProposalUpdateStore) UpdatePatchProposal(ctx context.Context, proposal *store.PatchProposal) error {
	err := s.SecurityStore.UpdatePatchProposal(ctx, proposal)
	s.after()
	return err
}

func TestLatePatchResultLeavesANewerProposalInPlace(t *testing.T) {
	f := newPatchIngestFixture(t, "race")
	task := patchTaskForFixture(f, true)
	task.Status.Phase = corev1alpha1.TaskPhaseCancelled
	claimFindingForPatch(t, f, f.proposal.ID)
	f.reconciler.SecurityStore = &afterProposalUpdateStore{SecurityStore: f.reconciler.SecurityStore,
		after: func() { claimFindingForPatch(t, f, "newer-proposal") }}
	require.NoError(t, f.reconciler.ingestPatchTask(t.Context(), f.scan, task))
	assertPatchIngestState(t, f, scanRunPhaseFailed, findingStatePatchPending)
	finding, err := f.store.GetFinding(t.Context(), f.finding.Namespace, f.finding.ID)
	require.NoError(t, err)
	require.Equal(t, "newer-proposal", finding.PatchProposalID)
}

func TestPatchVerificationTaskKeepsItsIdentityAcrossARescan(t *testing.T) {
	f := newPatchIngestFixture(t, "verify")
	task := patchTaskForFixture(f, true)
	build := func(runID string) *corev1alpha1.Task {
		finding := *f.finding
		finding.ScanRunID = runID
		return buildDesiredPatchVerifyTask(f.scan, task, &finding, patchVerifyPhaseBase, "abc", "image", "command", 0, false)
	}
	require.Equal(t, build("scan_first"), build("scan_next"))
}

func countScanStatusWrites(t *testing.T, f *scanLifecycleFixture) *int {
	t.Helper()
	base, ok := f.r.Client.(client.WithWatch)
	require.True(t, ok)
	writes := 0
	f.r.Client = interceptor.NewClient(base, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subresource string, object client.Object, options ...client.SubResourceUpdateOption) error {
			if _, scan := object.(*corev1alpha1.RepositoryScan); scan {
				writes++
			}
			return c.SubResource(subresource).Update(ctx, object, options...)
		},
	})
	return &writes
}

func TestScanErrorAfterACompletedRunSettles(t *testing.T) {
	for reason, edit := range map[string]func(*corev1alpha1.RepositoryScanSpec){
		"InvalidSchedule":                 func(s *corev1alpha1.RepositoryScanSpec) { s.Schedule = "@every 1s" },
		repositoryScanReasonAgentNotFound: func(s *corev1alpha1.RepositoryScanSpec) { s.Schedule = "@every 1h" },
	} {
		t.Run(reason, func(t *testing.T) {
			f := newScanLifecycleFixture(t, corev1alpha1.TaskPhaseSucceeded, edit)
			if reason == repositoryScanReasonAgentNotFound {
				require.NoError(t, f.r.Delete(t.Context(), repositoryScanTestAgent("analysis")))
				f.run.CompletedAt = new(time.Now().Add(-2 * time.Hour).UTC())
				require.NoError(t, f.db.UpdateScanRun(t.Context(), f.run))
				f.r.SecurityStore = &pastScanRunStore{SecurityStore: f.db}
			}
			f.reconcile(t)
			settled := f.reconcile(t)
			writes := countScanStatusWrites(t, f)
			for range 3 {
				current := f.reconcile(t)
				require.Equal(t, repositoryScanPhaseError, current.Status.Phase)
				require.Equal(t, reason, meta.FindStatusCondition(current.Status.Conditions, readyConditionType).Reason)
				require.Equal(t, settled.ResourceVersion, current.ResourceVersion)
			}
			require.Zero(t, *writes, "a scan that cannot run again must not alternate its status")

			settled.Spec.Schedule = ""
			settled.Generation++
			require.NoError(t, f.r.Update(t.Context(), settled))
			require.Equal(t, repositoryScanPhaseReady, f.reconcile(t).Status.Phase)
		})
	}
}

type pastScanRunStore struct{ store.SecurityStore }

func (s *pastScanRunStore) ListScanRuns(ctx context.Context, namespace, scan string, limit int, cursor string) ([]store.ScanRun, string, error) {
	runs, next, err := s.SecurityStore.ListScanRuns(ctx, namespace, scan, limit, cursor)
	for i := range runs {
		runs[i].StartedAt = time.Now().Add(-3 * time.Hour)
	}
	return runs, next, err
}
