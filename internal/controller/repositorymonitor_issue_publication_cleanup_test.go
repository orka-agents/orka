package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestRepositoryMonitorIssuePublicationSessionHandoff(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	state := setupControllerSQLiteStore(t)
	kubeClient := withControllerEpochLeaseUIDs(t, fake.NewClientBuilder().WithScheme(newTestScheme()).
		WithStatusSubresource(&corev1alpha1.ControllerEpoch{}, &corev1alpha1.RuntimeSessionControl{}, &corev1alpha1.BranchClaim{}, &corev1alpha1.ExternalEffect{}).
		WithObjects(task).Build())
	controls, err := storekube.NewComposite(kubeClient, "orka-system", state)
	require.NoError(t, err)
	epochs, stop := startACPRecoveryEpochManager(t, ctx, controls, "publication-cleanup", state)
	defer stop()
	fence, err := epochs.CurrentFence(ctx)
	require.NoError(t, err)
	manager := NewSessionManager(state)
	manager.SetACPSessionCleanup(controls, epochs)

	sessionName := task.Spec.SessionRef.Name
	seedIssuePublicationSession(t, ctx, state, controls, fence, task.Namespace, sessionName, publication.SessionUID)
	require.NoError(t, state.CreateImplementationJob(ctx, &job))
	controlled := &issuePublicationCleanupControls{DurableControlStore: controls, publication: publication}
	reconciler := &RepositoryMonitorReconciler{Client: kubeClient, Store: state, DurableControlStore: controlled,
		SessionDeleter: manager, SessionCleanupCompletions: state}
	dispatcher := &ACPDispatcher{Store: controls}
	target := publisher.Repository{ID: publication.TargetRepositoryID, Provider: "github", URL: monitor.Spec.RepoURL}
	head := store.RemoteRefState{SHA: task.Status.Delivery.VerifiedRemoteSHA}
	claim, created, err := dispatcher.ensureBranchClaim(ctx, fence, target, publication.TargetRef, store.BranchClaimOwnerSession, publication.SessionUID, head, publication.ID)
	require.NoError(t, err)
	require.True(t, created)

	sessions := &corev1alpha1.RuntimeSessionControlList{}
	require.NoError(t, kubeClient.List(ctx, sessions, client.InNamespace(task.Namespace)))
	require.Len(t, sessions.Items, 1)
	implementationSession := &sessions.Items[0]
	implementationSession.Status.Availability = corev1alpha1.RuntimeSessionControlAvailability(store.SessionReconciliationBlocked)
	require.NoError(t, kubeClient.Status().Update(ctx, implementationSession))
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	blocked, err := controls.GetSessionControl(ctx, task.Namespace, sessionName)
	require.NoError(t, err)
	require.Equal(t, store.SessionReconciliationBlocked, blocked.Availability)
	retained, err := controls.GetBranchClaim(ctx, claim.ID)
	require.NoError(t, err)
	require.Equal(t, claim, retained)

	repairMonitor := monitor.DeepCopy()
	repairMonitor.Name, repairMonitor.UID = "repairs", "repairs-uid"
	repairMonitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	repairSession := repositoryMonitorPublicationSessionName(repairMonitor, job.Branch)
	const repairUID = "repair-session-uid"
	seedIssuePublicationSession(t, ctx, state, controls, fence, task.Namespace, repairSession, repairUID)
	_, _, err = dispatcher.ensureBranchClaim(ctx, fence, target, publication.TargetRef, store.BranchClaimOwnerSession, repairUID, head, "repair-publication")
	require.ErrorContains(t, err, "publication branch is already claimed by a different owner")

	implementationSession.Status.Availability = corev1alpha1.RuntimeSessionControlAvailability(store.SessionAvailable)
	require.NoError(t, kubeClient.Status().Update(ctx, implementationSession))
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	_, err = controls.GetSessionControl(ctx, task.Namespace, sessionName)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = state.GetSession(ctx, task.Namespace, sessionName)
	require.ErrorIs(t, err, store.ErrNotFound)
	_, err = controls.GetBranchClaim(ctx, claim.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(task), &corev1alpha1.Task{}))
	require.NoError(t, reconciler.cleanupBoundIssuePublicationSession(ctx, task.Namespace, sessionName, publication.SessionUID))
	require.ErrorIs(t, reconciler.cleanupBoundIssuePublicationSession(ctx, task.Namespace, sessionName, repairUID), store.ErrNotReady)

	observed := store.RemoteRefState{SHA: strings.Repeat("b", 40)}
	repairClaim, created, err := dispatcher.ensureBranchClaim(ctx, fence, target, publication.TargetRef, store.BranchClaimOwnerSession, repairUID, observed, "repair-publication")
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, repairUID, repairClaim.OwnerUID)
	require.Equal(t, observed, repairClaim.LastVerified)
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	retained, err = controls.GetBranchClaim(ctx, repairClaim.ID)
	require.NoError(t, err)
	require.Equal(t, repairClaim, retained)
	assertIssueRepairRejectsMovedHead(t, ctx, dispatcher, fence, task, repairMonitor.Spec.Agents.Repairer, repairSession, repairUID, observed)
}

func seedIssuePublicationSession(t *testing.T, ctx context.Context, sessions store.SessionStore, controls store.SessionControlStore, fence store.ControllerEpochFence, namespace, name, uid string) {
	t.Helper()
	require.NoError(t, sessions.CreateSession(ctx, &store.SessionRecord{Namespace: namespace, Name: name, SessionType: "task"}))
	_, err := controls.CreateSessionControl(ctx, &store.SessionControl{
		Namespace: namespace, SessionName: name, SessionUID: uid, RequestDigest: store.CanonicalBytesDigest([]byte(name)), Availability: store.SessionAvailable, LeaseGeneration: 1,
	}, fence)
	require.NoError(t, err)
}

func assertIssueRepairRejectsMovedHead(t *testing.T, ctx context.Context, dispatcher *ACPDispatcher, fence store.ControllerEpochFence, implementation *corev1alpha1.Task, agent *corev1alpha1.AgentReference, sessionName, sessionUID string, observed store.RemoteRefState) {
	t.Helper()
	var err error
	dispatcher.Publisher, err = publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: "https://publisher.example.com", BearerToken: []byte("<your-test-bearer>"), CapabilitySecret: make([]byte, publisherservice.MinSecretBytes),
		HTTPClient: &http.Client{Transport: controlReadinessHTTPTransport(func(request *http.Request) (*http.Response, error) {
			require.Equal(t, publisherservice.OperationPublicationPreflight.Path(), request.URL.Path)
			var preflight publisherservice.PublicationPreflightRequest
			require.NoError(t, json.NewDecoder(request.Body).Decode(&preflight))
			require.Equal(t, observed.SHA, preflight.Request.Claim.LastVerified.OID)
			require.Equal(t, sessionUID, preflight.Request.Claim.OwnerUID)
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"result":{"observed":{"oid":"` + strings.Repeat("c", 40) + `"},"matches":false}}`))}, nil
		})},
	})
	require.NoError(t, err)
	repair := implementation.DeepCopy()
	repair.UID, repair.Name, repair.Spec.AgentRef = "repair-task-uid", "repair-task", agent
	repair.Spec.SessionRef.Name = sessionName
	repair.Spec.Workspace.ExpectedRemoteSHA = observed.SHA
	repair.Spec.Workspace.PublicationCredentialRef = &corev1alpha1.WorkspaceCredentialReference{Name: "publication-credentials"}
	_, err = dispatcher.publishWorkspaceDeltaOperation(ctx, repair, "", fence, harnessv2.WorkspaceBaseline{Revision: observed.SHA},
		harnessv2.WorkspaceDeltaDescriptor{Artifact: &harnessv2.ArtifactReference{}, PublicationSafe: true, NoFollowVerified: true},
		&acpTaskSession{Binding: ACPRuntimeSessionBinding{SessionUID: sessionUID}})
	var deliveryErr *acpDeliveryError
	require.ErrorAs(t, err, &deliveryErr)
	require.Equal(t, "BranchMoved", string(deliveryErr.reason))
}

func TestRepositoryMonitorIssuePublicationSessionSweep(t *testing.T) {
	for _, outcome := range []error{store.ErrConflict, store.ErrNotReady} {
		t.Run(outcome.Error(), func(t *testing.T) {
			monitor, task, job, publication := issuePublicationCleanupFixture()
			ctx := t.Context()
			state := setupControllerSQLiteStore(t)
			require.NoError(t, state.CreateImplementationJob(ctx, &job))
			controls := &issuePublicationCleanupControls{publication: publication, control: &store.SessionControl{
				Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID,
			}}
			attempts := 0
			reconciler := &RepositoryMonitorReconciler{Store: state, DurableControlStore: controls,
				Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(),
				SessionDeleter: issuePublicationDeleteFunc(func(_ context.Context, namespace, name string) error {
					require.Equal(t, task.Namespace, namespace)
					require.Equal(t, task.Spec.SessionRef.Name, name)
					attempts++
					return outcome
				}),
			}
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			monitor.Spec.Agents.Repairer = nil
			controls.control.SessionUID = "foreign-session-uid"
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			controls.control.SessionUID = publication.SessionUID
			publication.SessionUID = ""
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			publication.SessionUID = controls.control.SessionUID
			for range 2 {
				require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			}
			require.Equal(t, 2, attempts)
			jobs, _, err := state.ListImplementationJobs(ctx, store.ImplementationJobFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name})
			require.NoError(t, err)
			require.Len(t, jobs, 1)
			require.Equal(t, repositoryMonitorIssuePhasePROpened, jobs[0].Phase)
		})
	}
}

func TestRepositoryMonitorIssuePublicationSessionTaskCleanup(t *testing.T) {
	task, controls := deletedSessionTaskFixture(t)
	task.Spec.Workspace.Intent = corev1alpha1.WorkspaceIntentWrite
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "implementations", Namespace: task.Namespace}}
	task.Spec.SessionRef.Name = repositoryMonitorPublicationSessionName(monitor, "orka/issue-42")
	controls.receipt.SessionName = task.Spec.SessionRef.Name
	reconciler := newUnitReconciler(newTestScheme(), task)
	reconciler.DurableControlStore = controls
	reconciler.ControllerEpochManager = readyPromptAttemptReclaimEpochManager()
	_, err := reconciler.handleDeletion(t.Context(), task)
	require.NoError(t, err)
	require.Len(t, controls.reclaimRequests, 1)
	require.True(t, apierrors.IsNotFound(reconciler.Get(t.Context(), client.ObjectKeyFromObject(task), &corev1alpha1.Task{})))
}

func issuePublicationCleanupFixture() (*corev1alpha1.RepositoryMonitor, *corev1alpha1.Task, store.ImplementationJob, *store.Publication) {
	const branch = "orka/issue-42"
	const repository = "github.com/example/project"
	before, head := "", strings.Repeat("a", 40)
	monitor := &corev1alpha1.RepositoryMonitor{ObjectMeta: metav1.ObjectMeta{Name: "implementations", Namespace: "default", UID: "implementation-monitor-uid"}}
	monitor.Spec.RepoURL = "https://" + repository
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "publish-implementation", Namespace: monitor.Namespace, UID: "implementation-task-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(monitor, corev1alpha1.GroupVersion.WithKind("RepositoryMonitor"))}},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, AgentRef: &corev1alpha1.AgentReference{Name: "implementer"},
			SessionRef: &corev1alpha1.SessionReference{Name: repositoryMonitorPublicationSessionName(monitor, branch)},
			Workspace: &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: monitor.Spec.RepoURL,
				PublicationGitRepo: monitor.Spec.RepoURL, Branch: "main", PushBranch: branch},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "implementation-prompt"}},
	}
	publication := &store.Publication{ID: publicationID(task), Namespace: task.Namespace, TaskUID: string(task.UID), SessionUID: "implementation-session-uid",
		State: store.PublicationVerifiedExact, TargetRepositoryID: repository, TargetRef: "refs/heads/" + branch}
	task.Status.Delivery = &corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateVerifiedExact, Outcome: corev1alpha1.TaskDeliveryOutcomeVerifiedExact,
		PublicationID: publication.ID, Branch: branch, RemoteBeforeSHA: &before, ExpectedCommitSHA: head, VerifiedRemoteSHA: head,
		PublicationRepository: &corev1alpha1.RepositoryIdentity{Provider: "github", ID: repository}, ArtifactDigest: store.CanonicalBytesDigest([]byte("delta")),
	}
	job := store.ImplementationJob{ID: "opened-job", MonitorName: monitor.Name, MonitorNamespace: monitor.Namespace, Repo: "example/project",
		IssueNumber: 42, Phase: repositoryMonitorIssuePhasePROpened, Branch: branch, PRNumber: 75, TaskName: task.Name}
	return monitor, task, job, publication
}

type issuePublicationCleanupControls struct {
	store.DurableControlStore
	publication *store.Publication
	control     *store.SessionControl
}

func (s *issuePublicationCleanupControls) GetPublication(_ context.Context, id string) (*store.Publication, error) {
	if s.publication.ID != id {
		return nil, store.ErrNotFound
	}
	return s.publication, nil
}

func (s *issuePublicationCleanupControls) GetSessionControl(ctx context.Context, namespace, name string) (*store.SessionControl, error) {
	if s.control != nil {
		return s.control, nil
	}
	return s.DurableControlStore.GetSessionControl(ctx, namespace, name)
}

type issuePublicationDeleteFunc func(context.Context, string, string) error

func (fn issuePublicationDeleteFunc) DeleteSession(ctx context.Context, namespace, name string) error {
	return fn(ctx, namespace, name)
}
