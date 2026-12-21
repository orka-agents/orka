package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/storageclient"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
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
	done, err := reconciler.cleanupBoundIssuePublicationSession(ctx, task.Namespace, sessionName, publication.SessionUID)
	require.NoError(t, err)
	require.Equal(t, issuePublicationCleanupCompleted, done)
	done, err = reconciler.cleanupBoundIssuePublicationSession(ctx, task.Namespace, sessionName, repairUID)
	require.ErrorIs(t, err, store.ErrNotReady)
	require.Equal(t, issuePublicationCleanupPending, done)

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
			kubeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build()
			newReconciler := func() *RepositoryMonitorReconciler {
				return &RepositoryMonitorReconciler{Store: state, DurableControlStore: controls, Client: kubeClient,
					SessionDeleter: issuePublicationDeleteFunc(func(_ context.Context, namespace, name string) error {
						require.Equal(t, task.Namespace, namespace)
						require.Equal(t, task.Spec.SessionRef.Name, name)
						attempts++
						return outcome
					}),
				}
			}
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			require.NoError(t, newReconciler().sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			monitor.Spec.Agents.Repairer = nil
			controls.control.SessionUID = "foreign-session-uid"
			require.NoError(t, newReconciler().sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			controls.control.SessionUID = publication.SessionUID
			publication.SessionUID = ""
			require.NoError(t, newReconciler().sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, attempts)
			publication.SessionUID = controls.control.SessionUID
			reconciler := newReconciler()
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
	publication  *store.Publication
	control      *store.SessionControl
	lookups      int
	claimLookups error
	claim        *store.BranchClaim
	beforeClaim  func()
}

func (s *issuePublicationCleanupControls) GetBranchClaim(ctx context.Context, id string) (*store.BranchClaim, error) {
	if s.beforeClaim != nil {
		s.beforeClaim()
	}
	if s.claimLookups != nil {
		return nil, s.claimLookups
	}
	if s.claim != nil {
		return s.claim, nil
	}
	if s.DurableControlStore == nil {
		return nil, store.ErrNotFound
	}
	return s.DurableControlStore.GetBranchClaim(ctx, id)
}

func (s *issuePublicationCleanupControls) GetPublication(_ context.Context, id string) (*store.Publication, error) {
	s.lookups++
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

type issuePublicationHandoffEnv struct {
	state      *storageclient.Client
	kubeClient client.WithWatch
	controls   store.DurableControlStore
	fence      store.ControllerEpochFence
	manager    *SessionManager
	dispatcher *ACPDispatcher
}

func newIssuePublicationHandoffEnv(t *testing.T, ctx context.Context, objects ...client.Object) *issuePublicationHandoffEnv {
	t.Helper()
	state := setupControllerSQLiteStore(t)
	kubeClient := withControllerEpochLeaseUIDs(t, fake.NewClientBuilder().WithScheme(newTestScheme()).
		WithStatusSubresource(&corev1alpha1.ControllerEpoch{}, &corev1alpha1.RuntimeSessionControl{}, &corev1alpha1.BranchClaim{}, &corev1alpha1.ExternalEffect{}, &corev1alpha1.RepositoryMonitor{}).
		WithIndex(&corev1alpha1.Task{}, acpTaskSessionNameField, acpTaskSessionNameIndex).
		WithObjects(objects...).Build())
	controls, err := storekube.NewComposite(kubeClient, "orka-system", state)
	require.NoError(t, err)
	epochs, stop := startACPRecoveryEpochManager(t, ctx, controls, "publication-cleanup", state)
	t.Cleanup(stop)
	fence, err := epochs.CurrentFence(ctx)
	require.NoError(t, err)
	manager := NewSessionManager(state)
	manager.SetACPSessionCleanup(controls, epochs)
	return &issuePublicationHandoffEnv{state: state, kubeClient: kubeClient, controls: controls, fence: fence, manager: manager, dispatcher: &ACPDispatcher{Store: controls}}
}

func TestRepositoryMonitorTerminalImplementationSessionHandoff(t *testing.T) {
	for _, test := range []struct {
		name      string
		jobPhase  string
		taskPhase corev1alpha1.TaskPhase
		receipt   bool
	}{
		{"published exactly", repositoryMonitorIssuePhasePROpened, corev1alpha1.TaskPhaseSucceeded, true},
		{"published without exact receipt", repositoryMonitorIssuePhasePROpened, corev1alpha1.TaskPhaseSucceeded, false},
		{"failed", repositoryMonitorIssuePhaseBlocked, corev1alpha1.TaskPhaseFailed, false},
		{"abandoned", repositoryMonitorIssuePhaseBlocked, corev1alpha1.TaskPhaseCancelled, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			monitor, task, job, publication := issuePublicationCleanupFixture()
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			task.Spec.SessionRef.Name = repositoryMonitorImplementationSessionName(monitor, job.Branch)
			task.Status.Phase = test.taskPhase
			if !test.receipt {
				task.Status.Delivery = nil
				publication.State = store.PublicationPreparationFailed
				if test.taskPhase != corev1alpha1.TaskPhaseCancelled {
					task.Status.Execution.RuntimeSessionUID = publication.SessionUID
				}
			}
			now := time.Now()
			job.Phase, job.CompletedAt = test.jobPhase, &now
			env := newIssuePublicationHandoffEnv(t, ctx, task)
			reconciler := &RepositoryMonitorReconciler{Client: env.kubeClient, Store: env.state,
				DurableControlStore: &issuePublicationCleanupControls{DurableControlStore: env.controls, publication: publication},
				SessionDeleter:      env.manager, SessionCleanupCompletions: env.state}
			seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, task.Namespace, task.Spec.SessionRef.Name, publication.SessionUID)
			require.NoError(t, env.state.CreateImplementationJob(ctx, &job))
			target := publisher.Repository{ID: publication.TargetRepositoryID, Provider: "github", URL: monitor.Spec.RepoURL}
			head := store.RemoteRefState{SHA: strings.Repeat("a", 40)}
			claim, _, err := env.dispatcher.ensureBranchClaim(ctx, env.fence, target, publication.TargetRef, store.BranchClaimOwnerSession, publication.SessionUID, head, publication.ID)
			require.NoError(t, err)
			repairSession := repositoryMonitorPublicationSessionName(monitor, job.Branch)
			require.ErrorIs(t, reconciler.repositoryMonitorRepairBranchClaimReleased(ctx, monitor.Namespace, task.Spec.Workspace, repairSession), errRepositoryMonitorBranchClaimHandoffPending)
			if test.taskPhase == corev1alpha1.TaskPhaseCancelled {
				require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
				_, err := env.controls.GetBranchClaim(ctx, claim.ID)
				require.NoError(t, err, "a matching Session name does not identify the claim holder")
				publication.BranchClaimID, publication.BranchClaimGeneration = claim.ID, claim.Generation
			}
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			_, err = env.controls.GetBranchClaim(ctx, claim.ID)
			require.ErrorIs(t, err, store.ErrNotFound)
			require.NoError(t, reconciler.repositoryMonitorRepairBranchClaimReleased(ctx, monitor.Namespace, task.Spec.Workspace, repairSession))
		})
	}
}

func TestRepositoryMonitorImplementationSweepKeepsLiveSession(t *testing.T) {
	for _, blocker := range []string{"in-flight job", "own Task running", "newer active attempt", "live Task", "sessionless Task pushing the branch"} {
		t.Run(blocker, func(t *testing.T) {
			ctx := t.Context()
			monitor, task, job, publication := issuePublicationCleanupFixture()
			state := setupControllerSQLiteStore(t)
			live := task.DeepCopy()
			live.Name, live.UID, live.Status.Phase = "unrelated-task", "unrelated-task-uid", corev1alpha1.TaskPhaseRunning
			live.OwnerReferences = nil
			switch blocker {
			case "in-flight job":
				job.Phase = repositoryMonitorIssuePhaseImplementing
			case "own Task running":
				now := time.Now()
				job.Phase, job.CompletedAt = repositoryMonitorIssuePhaseBlocked, &now
				task.Status.Phase = corev1alpha1.TaskPhaseRunning
			case "sessionless Task pushing the branch":
				now := time.Now()
				job.Phase, job.CompletedAt = repositoryMonitorIssuePhaseBlocked, &now
				live.Spec.SessionRef = nil
			}
			newer := job
			newer.ID, newer.TaskName, newer.Phase = "newer-job", "newer-task", repositoryMonitorIssuePhaseImplementationQueued
			newer.Attempt++
			newer.CreatedAt = time.Now().Add(time.Minute)
			require.NoError(t, state.CreateImplementationJob(ctx, &job))
			if blocker == "newer active attempt" {
				require.NoError(t, state.CreateImplementationJob(ctx, &newer))
			}
			kubeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build()
			if blocker == "live Task" || blocker == "sessionless Task pushing the branch" {
				require.NoError(t, kubeClient.Create(ctx, live))
			}
			controls := &issuePublicationCleanupControls{publication: publication, control: &store.SessionControl{
				Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID,
			}}
			deletes := 0
			reconciler := &RepositoryMonitorReconciler{Client: kubeClient, Store: state, DurableControlStore: controls,
				SessionDeleter: issuePublicationDeleteFunc(func(context.Context, string, string) error {
					deletes++
					return nil
				}),
			}
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			require.Zero(t, deletes)
			switch blocker {
			case "newer active attempt":
				newer.Phase = repositoryMonitorIssuePhaseBlocked
				require.NoError(t, state.UpdateImplementationJob(ctx, &newer))
			case "live Task", "sessionless Task pushing the branch":
				require.NoError(t, kubeClient.Delete(ctx, live))
			case "own Task running":
				finished := &corev1alpha1.Task{}
				require.NoError(t, kubeClient.Get(ctx, client.ObjectKeyFromObject(task), finished))
				finished.Status.Phase = corev1alpha1.TaskPhaseCancelled
				require.NoError(t, kubeClient.Update(ctx, finished))
			default:
				now := time.Now()
				job.Phase, job.CompletedAt = repositoryMonitorIssuePhaseBlocked, &now
				require.NoError(t, state.UpdateImplementationJob(ctx, &job))
			}
			require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			require.Equal(t, 1, deletes)
		})
	}
}

func (env *issuePublicationHandoffEnv) setAvailability(t *testing.T, ctx context.Context, namespace string, uid string, availability store.SessionAvailability) {
	t.Helper()
	sessions := &corev1alpha1.RuntimeSessionControlList{}
	require.NoError(t, env.kubeClient.List(ctx, sessions, client.InNamespace(namespace)))
	for i := range sessions.Items {
		if sessions.Items[i].Spec.SessionUID != uid {
			continue
		}
		sessions.Items[i].Status.Availability = corev1alpha1.RuntimeSessionControlAvailability(availability)
		require.NoError(t, env.kubeClient.Status().Update(ctx, &sessions.Items[i]))
		return
	}
	t.Fatalf("no RuntimeSessionControl with Session UID %q", uid)
}

func TestRepositoryMonitorImplementationSweepRetiresSessionsWithoutClaim(t *testing.T) {
	for _, test := range []struct {
		name        string
		completedAt bool
		sessionUID  string
		deletes     int
	}{
		{"failed Task with a Session", true, "implementation-session-uid", 1},
		{"legacy blocked job without completion time", false, "implementation-session-uid", 1},
		{"failed Task that never bound a Session", true, "", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			monitor, task, job, publication := issuePublicationCleanupFixture()
			task.Spec.SessionRef.Name = repositoryMonitorImplementationSessionName(monitor, job.Branch)
			task.Status.Phase = corev1alpha1.TaskPhaseFailed
			task.Status.Delivery = nil
			task.Status.Execution.RuntimeSessionUID = test.sessionUID
			job.Phase = repositoryMonitorIssuePhaseBlocked
			if test.completedAt {
				now := time.Now()
				job.CompletedAt = &now
			}
			state := setupControllerSQLiteStore(t)
			require.NoError(t, state.CreateImplementationJob(ctx, &job))
			controls := &issuePublicationCleanupControls{publication: publication, control: &store.SessionControl{
				Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID,
			}}
			deletes := 0
			reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(),
				Store: state, DurableControlStore: controls,
				SessionDeleter: issuePublicationDeleteFunc(func(context.Context, string, string) error {
					deletes++
					return nil
				}),
				SessionCleanupCompletions: issuePublicationCompletionFunc(func(_ context.Context, namespace, name string) (*store.SessionCleanupCompletion, error) {
					return &store.SessionCleanupCompletion{Namespace: namespace, SessionName: name, SessionUID: publication.SessionUID}, nil
				}),
			}
			for range 2 {
				require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
			}
			require.Equal(t, test.deletes, deletes)
			progress := reconciler.issuePublicationCleanup.forMonitor(monitor.UID)
			if test.deletes > 0 {
				require.Contains(t, progress.completed, job.ID)
			} else {
				require.Contains(t, progress.skipped, job.ID)
			}
		})
	}
}

func TestRepositoryMonitorRepairSessionAfterImplementationRetirement(t *testing.T) {
	ctx := t.Context()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	env := newIssuePublicationHandoffEnv(t, ctx, task)
	legacyName := task.Spec.SessionRef.Name
	require.Equal(t, repositoryMonitorPublicationSessionName(monitor, job.Branch), legacyName)
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, task.Namespace, legacyName, publication.SessionUID)
	require.NoError(t, env.state.CreateImplementationJob(ctx, &job))
	reconciler := &RepositoryMonitorReconciler{Client: env.kubeClient, Store: env.state,
		DurableControlStore: &issuePublicationCleanupControls{DurableControlStore: env.controls, publication: publication},
		SessionDeleter:      env.manager, SessionCleanupCompletions: env.state}
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	_, err := env.controls.GetSessionControl(ctx, task.Namespace, legacyName)
	require.ErrorIs(t, err, store.ErrNotFound)

	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	repairName, err := reconciler.repositoryMonitorRepairSessionName(ctx, monitor, job.Branch)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRetiredRepairSessionName(monitor, job.Branch), repairName)
	require.NotEqual(t, legacyName, repairName)
	require.ErrorIs(t, env.state.CreateSession(ctx, &store.SessionRecord{Namespace: task.Namespace, Name: legacyName, SessionType: "task"}), store.ErrConflict)
	require.NoError(t, env.state.CreateSession(ctx, &store.SessionRecord{Namespace: task.Namespace, Name: repairName, SessionType: "task"}))
	again, err := reconciler.repositoryMonitorRepairSessionName(ctx, monitor, job.Branch)
	require.NoError(t, err)
	require.Equal(t, repairName, again)

	untouched, err := reconciler.repositoryMonitorRepairSessionName(ctx, monitor, "orka/issue-43")
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorPublicationSessionName(monitor, "orka/issue-43"), untouched)
	require.NotEqual(t, repositoryMonitorPublicationSessionName(monitor, job.Branch), repositoryMonitorImplementationSessionName(monitor, job.Branch))
}

func TestRepositoryMonitorRepairDispatchWaitsForImplementationClaimRelease(t *testing.T) {
	ctx := t.Context()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	task.Spec.SessionRef.Name = repositoryMonitorImplementationSessionName(monitor, job.Branch)
	env := newIssuePublicationHandoffEnv(t, ctx, task)
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, task.Namespace, task.Spec.SessionRef.Name, publication.SessionUID)
	require.NoError(t, env.state.CreateImplementationJob(ctx, &job))
	target := publisher.Repository{ID: publication.TargetRepositoryID, Provider: "github", URL: monitor.Spec.RepoURL}
	head := store.RemoteRefState{SHA: task.Status.Delivery.VerifiedRemoteSHA}
	_, created, err := env.dispatcher.ensureBranchClaim(ctx, env.fence, target, publication.TargetRef, store.BranchClaimOwnerSession, publication.SessionUID, head, publication.ID)
	require.NoError(t, err)
	require.True(t, created)
	env.setAvailability(t, ctx, task.Namespace, publication.SessionUID, store.SessionReconciliationBlocked)

	controls := &issuePublicationCleanupControls{DurableControlStore: env.controls, publication: publication}
	implementations := &RepositoryMonitorReconciler{Client: env.kubeClient, Store: env.state, DurableControlStore: controls,
		SessionDeleter: env.manager, SessionCleanupCompletions: env.state}
	repairMonitor := monitor.DeepCopy()
	repairMonitor.Name, repairMonitor.UID = "repairs", "repairs-uid"
	repairMonitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	repairs := &RepositoryMonitorReconciler{Client: env.kubeClient, Store: env.state, DurableControlStore: controls, SessionCleanupCompletions: env.state}
	repairSession, err := repairs.repositoryMonitorRepairSessionName(ctx, repairMonitor, job.Branch)
	require.NoError(t, err)
	workspace := &corev1alpha1.WorkspaceConfig{GitRepo: monitor.Spec.RepoURL, PublicationGitRepo: monitor.Spec.RepoURL, PushBranch: job.Branch}
	await := func(session string) error {
		if session != repairSession {
			return repairs.repositoryMonitorRepairBranchClaimReleased(ctx, repairMonitor.Namespace, workspace, session)
		}
		name, err := repairs.awaitRepositoryMonitorRepairBranchClaim(ctx, repairMonitor, "repair-task", "example", "project", job.Branch, job.Branch)
		require.Equal(t, repairSession, name)
		return err
	}

	err = await(repairSession)
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	require.NoError(t, implementations.sweepIssuePublicationSessions(ctx, monitor))
	require.ErrorIs(t, await(repairSession), errRepositoryMonitorBranchClaimHandoffPending)

	controls.claimLookups = errors.New("branch claim lookup unavailable")
	err = await(repairSession)
	require.ErrorContains(t, err, "branch claim lookup unavailable")
	require.NotErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
	controls.claimLookups = nil

	env.setAvailability(t, ctx, task.Namespace, publication.SessionUID, store.SessionAvailable)
	require.NoError(t, implementations.sweepIssuePublicationSessions(ctx, monitor))
	require.NoError(t, await(repairSession))

	const repairUID = "repair-session-uid"
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, task.Namespace, repairSession, repairUID)
	observed := store.RemoteRefState{SHA: strings.Repeat("b", 40)}
	_, created, err = env.dispatcher.ensureBranchClaim(ctx, env.fence, target, publication.TargetRef, store.BranchClaimOwnerSession, repairUID, observed, "repair-publication")
	require.NoError(t, err)
	require.True(t, created)
	require.NoError(t, await(repairSession))
	require.ErrorIs(t, await("another-session"), errRepositoryMonitorBranchClaimHandoffPending)

	env.setAvailability(t, ctx, task.Namespace, repairUID, store.SessionReconciliationBlocked)
	recovered := &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Name: "repair-task", Namespace: task.Namespace},
		Spec: corev1alpha1.TaskSpec{SessionRef: &corev1alpha1.SessionReference{Name: repairSession}}}
	require.NoError(t, env.kubeClient.Create(ctx, recovered))
	require.NoError(t, await(repairSession))
}

type jobListCountingStore struct {
	store.RepositoryMonitorStore
	lists int
}

func (s *jobListCountingStore) ListImplementationJobs(ctx context.Context, filter store.ImplementationJobFilter) ([]store.ImplementationJob, string, error) {
	s.lists++
	return s.RepositoryMonitorStore.ListImplementationJobs(ctx, filter)
}

func TestRepositoryMonitorIssuePublicationSweepIsBounded(t *testing.T) {
	ctx := t.Context()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	state := setupControllerSQLiteStore(t)
	const pageSize = repositoryMonitorIssuePublicationCleanupPageSize
	const jobs = 2*pageSize + 10
	for i := range jobs {
		opened := job
		opened.ID = fmt.Sprintf("opened-job-%03d", i)
		opened.IssueNumber = int64(100 + i)
		require.NoError(t, state.CreateImplementationJob(ctx, &opened))
	}
	controls := &issuePublicationCleanupControls{publication: publication, control: &store.SessionControl{
		Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID,
	}}
	deletes, taskLists := 0, 0
	counted := &jobListCountingStore{RepositoryMonitorStore: state}
	reconciler := &RepositoryMonitorReconciler{Store: counted, DurableControlStore: controls,
		Client: interceptor.NewClient(fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(), interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				taskLists++
				return c.List(ctx, list, opts...)
			},
		}),
		SessionDeleter: issuePublicationDeleteFunc(func(context.Context, string, string) error {
			deletes++
			return nil
		}),
		SessionCleanupCompletions: issuePublicationCompletionFunc(func(_ context.Context, namespace, name string) (*store.SessionCleanupCompletion, error) {
			return &store.SessionCleanupCompletion{Namespace: namespace, SessionName: name, SessionUID: publication.SessionUID}, nil
		}),
	}
	sweep := func() {
		listsBefore, tasksBefore := counted.lists, taskLists
		require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
		require.LessOrEqual(t, counted.lists-listsBefore, 3, "candidate pages plus one active-job snapshot")
		require.LessOrEqual(t, taskLists-tasksBefore, 1, "one Task snapshot per sweep")
	}
	sweep()
	require.Equal(t, pageSize, controls.lookups)

	opened := job
	opened.ID, opened.IssueNumber = "opened-job-new", 999
	require.NoError(t, state.CreateImplementationJob(ctx, &opened))
	sweep()
	_, cleaned := reconciler.issuePublicationCleanup.forMonitor(monitor.UID).completed[opened.ID]
	require.True(t, cleaned)
	require.LessOrEqual(t, controls.lookups, 2*pageSize+1)

	for range 2 {
		sweep()
		require.LessOrEqual(t, controls.lookups, jobs+1)
	}
	require.Equal(t, jobs+1, controls.lookups)
	for range 3 {
		sweep()
	}
	require.Equal(t, jobs+1, controls.lookups)
	require.Equal(t, jobs+1, deletes)
}

func TestRepositoryMonitorRepairDispatchWaitsForForeignClaims(t *testing.T) {
	monitor, _, job, _ := issuePublicationCleanupFixture()
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	sessionName := repositoryMonitorPublicationSessionName(monitor, job.Branch)
	control := &store.SessionControl{Namespace: monitor.Namespace, SessionName: sessionName, SessionUID: "repair-session-uid"}
	controls := &issuePublicationCleanupControls{control: control}
	reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).Build(), DurableControlStore: controls}
	for name, claim := range map[string]store.BranchClaim{
		"task owned":          {OwnerKind: store.BranchClaimOwnerTask, OwnerUID: "implementation-task-uid", Availability: store.BranchClaimAvailable},
		"blocked own session": {OwnerKind: store.BranchClaimOwnerSession, OwnerUID: control.SessionUID, Availability: store.BranchClaimReconciliationBlocked},
		"other session":       {OwnerKind: store.BranchClaimOwnerSession, OwnerUID: "implementation-session-uid", Availability: store.BranchClaimAvailable},
	} {
		t.Run(name, func(t *testing.T) {
			controls.claim = &claim
			_, err := reconciler.awaitRepositoryMonitorRepairBranchClaim(t.Context(), monitor, "repair-task", "example", "project", job.Branch, job.Branch)
			require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
		})
	}
	controls.claim = &store.BranchClaim{OwnerKind: store.BranchClaimOwnerSession, OwnerUID: control.SessionUID, Availability: store.BranchClaimAvailable}
	name, err := reconciler.awaitRepositoryMonitorRepairBranchClaim(t.Context(), monitor, "repair-task", "example", "project", job.Branch, job.Branch)
	require.NoError(t, err)
	require.Equal(t, sessionName, name)
}

type issuePublicationCompletionFunc func(context.Context, string, string) (*store.SessionCleanupCompletion, error)

func (fn issuePublicationCompletionFunc) GetSessionCleanupCompletion(ctx context.Context, namespace, name string) (*store.SessionCleanupCompletion, error) {
	return fn(ctx, namespace, name)
}

func (issuePublicationCompletionFunc) HasSessionCleanupIntent(context.Context, string, string) (bool, error) {
	return false, nil
}

const handoffRepairTestBranch = "orka/issue-31-handoff"

type handoffRepairFixture struct {
	monitor             *corev1alpha1.RepositoryMonitor
	implementation      *corev1alpha1.Task
	publication         *store.Publication
	env                 *issuePublicationHandoffEnv
	reconciler          *RepositoryMonitorReconciler
	run                 *store.MonitorRun
	request             ctrl.Request
	target              publisher.Repository
	implementationClaim *store.BranchClaim
	head                string
}

func newHandoffRepairFixture(t *testing.T, ctx context.Context) *handoffRepairFixture {
	t.Helper()
	const branch = handoffRepairTestBranch
	const repositoryID = "github.com/orka-agents/orka"
	server := newRepositoryMonitorSinglePullRequestServerWithBodyAndAuth(t, 31, `{"number":31,"title":"Implement #31","state":"open","draft":false,"mergeable_state":"clean","user":{"login":"orka-agents[bot]"},"base":{"ref":"main","sha":"base31","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"head":{"ref":"`+branch+`","sha":"head31","repo":{"full_name":"orka-agents/orka","clone_url":"https://github.com/orka-agents/orka.git"}},"labels":[]}`, "Bearer forge-token")
	t.Cleanup(server.Close)
	monitor, secret := repositoryMonitorInventoryTestObjects("handoff")
	monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	monitor.Spec.Repair.Enabled = true
	configureRepositoryMonitorTestWriteCredentials(monitor)

	head := strings.Repeat("a", 40)
	before := ""
	implementation := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: "handoff-implementation", Namespace: monitor.Namespace, UID: "handoff-implementation-uid",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(monitor, corev1alpha1.GroupVersion.WithKind("RepositoryMonitor"))}},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, AgentRef: monitor.Spec.Agents.Implementer,
			SessionRef: &corev1alpha1.SessionReference{Name: repositoryMonitorImplementationSessionName(monitor, branch), Create: true},
			Workspace: &corev1alpha1.WorkspaceConfig{Intent: corev1alpha1.WorkspaceIntentWrite, GitRepo: monitor.Spec.RepoURL,
				PublicationGitRepo: monitor.Spec.RepoURL, Branch: "main", PushBranch: branch},
		},
		Status: corev1alpha1.TaskStatus{Phase: corev1alpha1.TaskPhaseSucceeded, Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "handoff-prompt"}},
	}
	publication := &store.Publication{ID: publicationID(implementation), Namespace: monitor.Namespace, TaskUID: string(implementation.UID),
		SessionUID: "handoff-implementation-session-uid", State: store.PublicationVerifiedExact, TargetRepositoryID: repositoryID, TargetRef: "refs/heads/" + branch}
	implementation.Status.Delivery = &corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateVerifiedExact, Outcome: corev1alpha1.TaskDeliveryOutcomeVerifiedExact,
		PublicationID: publication.ID, Branch: branch, RemoteBeforeSHA: &before, ExpectedCommitSHA: head, VerifiedRemoteSHA: head,
		PublicationRepository: &corev1alpha1.RepositoryIdentity{Provider: "github", ID: repositoryID}, ArtifactDigest: store.CanonicalBytesDigest([]byte("delta")),
	}
	env := newIssuePublicationHandoffEnv(t, ctx, repositoryMonitorControllerObjects(monitor, secret, implementation)...)
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, monitor.Namespace, implementation.Spec.SessionRef.Name, publication.SessionUID)
	require.NoError(t, env.state.CreateImplementationJob(ctx, &store.ImplementationJob{ID: "handoff-job", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Repo: "orka-agents/orka", IssueNumber: 30, Phase: repositoryMonitorIssuePhasePROpened, Branch: branch, PRNumber: 31, TaskName: implementation.Name}))
	target := publisher.Repository{ID: repositoryID, Provider: "github", URL: monitor.Spec.RepoURL}
	implementationClaim, created, err := env.dispatcher.ensureBranchClaim(ctx, env.fence, target, publication.TargetRef, store.BranchClaimOwnerSession, publication.SessionUID, store.RemoteRefState{SHA: head}, publication.ID)
	require.NoError(t, err)
	require.True(t, created)
	env.setAvailability(t, ctx, monitor.Namespace, publication.SessionUID, store.SessionReconciliationBlocked)

	reconciler := &RepositoryMonitorReconciler{Client: env.kubeClient, Scheme: env.kubeClient.Scheme(), Store: env.state, ResultStore: env.state, GitHubAPIBaseURL: server.URL,
		DurableControlStore: &issuePublicationCleanupControls{DurableControlStore: env.controls, publication: publication},
		SessionDeleter:      env.manager, SessionCleanupCompletions: env.state}
	processedAt := time.Now()
	command := &store.CommandEvent{ID: "cmd-handoff-31", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Repo: "orka-agents/orka", Kind: repositoryMonitorPullRequestKind, Number: 31, Intent: "fix", Status: "accepted", CreatedAt: processedAt, ProcessedAt: &processedAt}
	require.NoError(t, env.state.CreateCommandEvent(ctx, command))
	run := &store.MonitorRun{ID: "run-handoff-31", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Trigger: "github_label_command", TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 31, TargetSHA: "head31", CommandEventID: command.ID, Phase: repositoryMonitorRunPhaseQueued, StartedAt: time.Now().Add(-time.Minute)}
	require.NoError(t, env.state.CreateMonitorRun(ctx, run))
	request := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(monitor)}
	return &handoffRepairFixture{monitor: monitor, implementation: implementation, publication: publication, env: env, reconciler: reconciler, run: run,
		request: request, target: target, implementationClaim: implementationClaim, head: head}
}

func TestRepositoryMonitorImplementationPullRequestHandsOffToSameMonitorRepair(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	const branch = handoffRepairTestBranch
	f := newHandoffRepairFixture(t, ctx)
	monitor, implementation, publication, env, reconciler, run, request, target, implementationClaim :=
		f.monitor, f.implementation, f.publication, f.env, f.reconciler, f.run, f.request, f.target, f.implementationClaim

	reconciler.claimHandoffRetryDelay = time.Nanosecond
	var repairJobs []store.RepairJob
	listRepairJobs := func() []store.RepairJob {
		jobs, _, err := env.state.ListRepairJobs(ctx, store.RepairJobFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, PRNumber: 31, Limit: 10})
		require.NoError(t, err)
		return jobs
	}
	for range repositoryMonitorCommandMaxRetries + 3 {
		_, _ = reconciler.Reconcile(ctx, request)
		require.Empty(t, listRepairJobs())
		waiting, err := env.state.GetMonitorRun(ctx, monitor.Namespace, run.ID)
		require.NoError(t, err)
		require.Equal(t, repositoryMonitorRunPhaseQueued, waiting.Phase)
		require.Empty(t, waiting.Error)
		observed := &corev1alpha1.RepositoryMonitor{}
		require.NoError(t, env.kubeClient.Get(ctx, client.ObjectKeyFromObject(monitor), observed))
		ready := meta.FindStatusCondition(observed.Status.Conditions, conditionReasonReady)
		require.NotNil(t, ready)
		require.Equal(t, repositoryMonitorReasonRepairClaimHandoffPending, ready.Reason)
		require.Equal(t, metav1.ConditionTrue, ready.Status)
		require.Equal(t, run.ID, observed.Status.LastRunID)
	}
	retained, err := env.controls.GetBranchClaim(ctx, implementationClaim.ID)
	require.NoError(t, err)
	require.Equal(t, publication.SessionUID, retained.OwnerUID)
	waits, _, err := env.state.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorClaimHandoffEvent, Limit: 100})
	require.NoError(t, err)
	require.Len(t, waits, repositoryMonitorCommandMaxRetries+3)
	failures, _, err := env.state.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunFailurePermanent, Limit: 100})
	require.NoError(t, err)
	require.Empty(t, failures)

	env.setAvailability(t, ctx, monitor.Namespace, publication.SessionUID, store.SessionAvailable)
	for range 3 {
		_, _ = reconciler.Reconcile(ctx, request)
		if repairJobs = listRepairJobs(); len(repairJobs) > 0 {
			break
		}
	}
	require.Len(t, repairJobs, 1)
	_, err = env.controls.GetBranchClaim(ctx, implementationClaim.ID)
	require.ErrorIs(t, err, store.ErrNotFound)
	repair := &corev1alpha1.Task{}
	require.NoError(t, env.kubeClient.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: repairJobs[0].TaskName}, repair))
	require.Equal(t, repositoryMonitorPublicationSessionName(monitor, branch), repair.Spec.SessionRef.Name)
	require.NotEqual(t, implementation.Spec.SessionRef.Name, repair.Spec.SessionRef.Name)

	const repairUID = "handoff-repair-session-uid"
	seedIssuePublicationSession(t, ctx, env.state, env.controls, env.fence, monitor.Namespace, repair.Spec.SessionRef.Name, repairUID)
	repair.Status.Execution = &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "handoff-repair-prompt"}
	observed := store.RemoteRefState{SHA: strings.Repeat("b", 40)}
	repairClaim, created, err := env.dispatcher.ensureBranchClaim(ctx, env.fence, target, publication.TargetRef, store.BranchClaimOwnerSession, repairUID, observed, publicationID(repair))
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, implementationClaim.ID, repairClaim.ID)
	require.Equal(t, repairUID, repairClaim.OwnerUID)
	assertIssueRepairRejectsMovedHead(t, ctx, env.dispatcher, env.fence, repair, monitor.Spec.Agents.Repairer, repair.Spec.SessionRef.Name, repairUID, observed)
}

func TestRepositoryMonitorExpiredClaimHandoffNamesTheHoldingSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	f := newHandoffRepairFixture(t, ctx)
	f.env.setAvailability(t, ctx, f.monitor.Namespace, f.publication.SessionUID, store.SessionReconciliationBlocked)
	for i := range repositoryMonitorClaimHandoffMaxWaits {
		require.NoError(t, f.reconciler.createMonitorEvent(ctx, f.monitor, f.run.ID, "", 0, "", repositoryMonitorClaimHandoffEvent, "repair is waiting for the implementation branch claim", map[string]any{repositoryMonitorEventOccurredAtField: fmt.Sprintf("wait-%d", i)}))
	}
	_, _ = f.reconciler.Reconcile(ctx, f.request)
	failed, err := f.env.state.GetMonitorRun(ctx, f.monitor.Namespace, f.run.ID)
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRunPhaseFailed, failed.Phase)
	require.Contains(t, failed.Error, "["+repositoryMonitorRunFailurePermanent+"] claim_handoff_expired")
	holder := repositoryMonitorImplementationSessionName(f.monitor, handoffRepairTestBranch)
	require.Contains(t, failed.Error, "holding Session "+f.monitor.Namespace+"/"+holder+" (implementation job phase "+repositoryMonitorIssuePhasePROpened+")")
}

type issuePublicationCleanupFences struct {
	intents     map[string]bool
	completions map[string]*store.SessionCleanupCompletion
}

func (f *issuePublicationCleanupFences) HasSessionCleanupIntent(_ context.Context, _, name string) (bool, error) {
	return f.intents[name], nil
}

func (f *issuePublicationCleanupFences) GetSessionCleanupCompletion(_ context.Context, _, name string) (*store.SessionCleanupCompletion, error) {
	if completion := f.completions[name]; completion != nil {
		return completion, nil
	}
	return nil, store.ErrNotFound
}

func TestRepositoryMonitorRepairWaitsForInProgressSessionCleanup(t *testing.T) {
	ctx := t.Context()
	monitor, _, job, _ := issuePublicationCleanupFixture()
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	legacy := repositoryMonitorPublicationSessionName(monitor, job.Branch)
	fallback := repositoryMonitorRetiredRepairSessionName(monitor, job.Branch)
	fences := &issuePublicationCleanupFences{intents: map[string]bool{legacy: true}, completions: map[string]*store.SessionCleanupCompletion{}}
	controls := &issuePublicationCleanupControls{claimLookups: store.ErrNotFound}
	reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).Build(), DurableControlStore: controls, SessionCleanupCompletions: fences}
	await := func() (string, error) {
		return reconciler.awaitRepositoryMonitorRepairBranchClaim(ctx, monitor, "repair-task", "example", "project", job.Branch, job.Branch)
	}

	_, err := await()
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)

	fences.intents[legacy] = false
	fences.completions[legacy] = &store.SessionCleanupCompletion{Namespace: monitor.Namespace, SessionName: legacy, SessionUID: "implementation-session-uid"}
	fences.intents[fallback] = true
	_, err = await()
	require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)

	fences.intents[fallback] = false
	name, err := await()
	require.NoError(t, err)
	require.Equal(t, fallback, name)

	fences.completions[fallback] = &store.SessionCleanupCompletion{Namespace: monitor.Namespace, SessionName: fallback, SessionUID: "repair-session-uid"}
	next, err := await()
	require.NoError(t, err)
	require.Equal(t, repositoryMonitorRepairSessionNames(monitor, job.Branch)[2], next)
}

func TestRepositoryMonitorRepairDefersWhenCleanupFencesNameDuringClaimLookup(t *testing.T) {
	for _, completed := range []bool{false, true} {
		t.Run(fmt.Sprintf("completed=%t", completed), func(t *testing.T) {
			ctx := t.Context()
			monitor, _ := repositoryMonitorInventoryTestObjects("handoff-race")
			monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
			configureRepositoryMonitorTestWriteCredentials(monitor)
			const branch = "feature"
			name := repositoryMonitorPublicationSessionName(monitor, branch)
			fences := &issuePublicationCleanupFences{intents: map[string]bool{}, completions: map[string]*store.SessionCleanupCompletion{}}
			controls := &issuePublicationCleanupControls{claimLookups: store.ErrNotFound, beforeClaim: func() {
				if completed {
					fences.completions[name] = &store.SessionCleanupCompletion{Namespace: monitor.Namespace, SessionName: name, SessionUID: "implementation-session"}
				} else {
					fences.intents[name] = true
				}
			}}
			kubeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).Build()
			reconciler := &RepositoryMonitorReconciler{Client: kubeClient, Store: setupControllerSQLiteStore(t), DurableControlStore: controls, SessionCleanupCompletions: fences}
			pr := repositoryMonitorPullRequest{Number: 31, HeadRepo: "orka-agents/orka", HeadBranch: branch, HeadSHA: "head31"}
			command := &store.CommandEvent{ID: "fix-31", Intent: repositoryMonitorCommandIntentFix}
			created, _, err := reconciler.createRepositoryMonitorRepairTaskWithEvidence(ctx, monitor, &store.MonitorRun{ID: "repair-31"}, command, "orka-agents", "orka", pr, &store.MonitorItem{}, 0, 0)
			require.ErrorIs(t, err, errRepositoryMonitorBranchClaimHandoffPending)
			require.Zero(t, created)
			tasks := &corev1alpha1.TaskList{}
			require.NoError(t, kubeClient.List(ctx, tasks))
			require.Empty(t, tasks.Items)
		})
	}
}

func TestRepositoryMonitorClaimHandoffWaitDoesNotBlockScheduledReview(t *testing.T) {
	ctx := t.Context()
	monitor, secret := repositoryMonitorInventoryTestObjects("handoff-scheduled-review")
	monitor.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	monitor.Spec.Schedule = "* * * * *"
	schedule, err := ParseRepositoryMonitorSchedule(monitor)
	require.NoError(t, err)
	state := setupControllerSQLiteStore(t)
	kubeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(monitor, secret).Build()
	reconciler := &RepositoryMonitorReconciler{Client: kubeClient, Store: state}
	repair := &store.MonitorRun{
		ID: "repair-wait", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name,
		Phase: repositoryMonitorRunPhaseRunning, StartedAt: time.Now(),
		Trigger: repositoryMonitorTriggerLabelCommand, CommandEventID: "fix-31",
		TargetKind: repositoryMonitorPullRequestKind, TargetNumber: 31, TargetSHA: "head31",
	}
	require.NoError(t, state.CreateMonitorRun(ctx, repair))
	delay, deferred, err := reconciler.deferRepositoryMonitorClaimHandoff(ctx, monitor, repair, errRepositoryMonitorBranchClaimHandoffPending)
	require.NoError(t, err)
	require.True(t, deferred)
	require.Equal(t, repositoryMonitorClaimHandoffRetryDelay, delay)

	listedPullRequests := false
	restarted := &RepositoryMonitorReconciler{Client: kubeClient, Store: state, HTTPClient: &http.Client{
		Transport: controlReadinessHTTPTransport(func(req *http.Request) (*http.Response, error) {
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "/repos/orka-agents/orka/pulls", req.URL.Path)
			listedPullRequests = true
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[]`))}, nil
		}),
	}}
	scheduled, _, err := restarted.enqueueScheduledRunIfDue(ctx, monitor, schedule, 0)
	require.NoError(t, err)
	require.NotNil(t, scheduled)
	remaining, _, err := restarted.repositoryMonitorWakeupRequeue(ctx, monitor, false)
	require.NoError(t, err)
	require.Positive(t, remaining)
	require.LessOrEqual(t, remaining, delay)
	processed, _, err := restarted.processNextQueuedMonitorRun(ctx, monitor, "orka-agents", "orka")
	require.NoError(t, err)
	require.NotNil(t, processed)
	require.Equal(t, scheduled.ID, processed.ID)
	require.Equal(t, repositoryMonitorRunPhaseSucceeded, processed.Phase, processed.Error)
	require.True(t, listedPullRequests)

	waiting, err := state.GetMonitorRun(ctx, monitor.Namespace, repair.ID)
	require.NoError(t, err)
	require.Equal(t, repair.Trigger, waiting.Trigger)
	require.Equal(t, repair.CommandEventID, waiting.CommandEventID)
	require.Equal(t, repositoryMonitorRunPhaseQueued, waiting.Phase)
	require.True(t, repair.StartedAt.Equal(waiting.StartedAt))
	waiting.StartedAt = time.Now().Add(-time.Second)
	require.NoError(t, state.UpdateMonitorRun(ctx, waiting))
	next, found, err := restarted.firstLiveRepositoryMonitorRun(ctx, monitor, repositoryMonitorRunPhaseQueued, true)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, repair.ID, next.ID)
}

func TestRepositoryMonitorClaimHandoffWaitIsBounded(t *testing.T) {
	ctx := t.Context()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	job.Phase = repositoryMonitorIssuePhaseBlocked
	claimID, err := store.CanonicalBranchClaimID(publication.TargetRepositoryID, publication.TargetRef)
	require.NoError(t, err)
	controls := &issuePublicationCleanupControls{publication: publication,
		control: &store.SessionControl{Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID},
		claim: &store.BranchClaim{ID: claimID, RepositoryID: publication.TargetRepositoryID, Ref: publication.TargetRef,
			OwnerKind: store.BranchClaimOwnerSession, OwnerUID: publication.SessionUID, Availability: store.BranchClaimAvailable},
	}
	state := setupControllerSQLiteStore(t)
	require.NoError(t, state.CreateImplementationJob(ctx, &job))
	reconciler := &RepositoryMonitorReconciler{Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(),
		Store: state, DurableControlStore: controls}
	run := &store.MonitorRun{ID: "run-handoff-ceiling", MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorRunPhaseRunning, StartedAt: time.Now()}
	require.NoError(t, state.CreateMonitorRun(ctx, run))
	cause := reconciler.repositoryMonitorRepairBranchClaimReleased(ctx, monitor.Namespace, task.Spec.Workspace, "repair-session")
	require.ErrorIs(t, cause, errRepositoryMonitorBranchClaimHandoffPending)
	for range repositoryMonitorClaimHandoffMaxWaits {
		delay, deferred, err := reconciler.deferRepositoryMonitorClaimHandoff(ctx, monitor, run, cause)
		require.NoError(t, err)
		require.True(t, deferred)
		require.Equal(t, repositoryMonitorClaimHandoffRetryDelay, delay)
		require.Equal(t, repositoryMonitorRunPhaseQueued, run.Phase)
	}
	_, deferred, err := reconciler.deferRepositoryMonitorClaimHandoff(ctx, monitor, run, cause)
	require.NoError(t, err)
	require.False(t, deferred)
	for _, test := range []struct {
		kind store.BranchClaimOwnerKind
		uid  string
		want string
	}{
		{store.BranchClaimOwnerSession, publication.SessionUID, "holding Session " + task.Namespace + "/" + task.Spec.SessionRef.Name + " (implementation job phase blocked)"},
		{store.BranchClaimOwnerSession, "different-session-uid", `claim holder unresolved (owner kind "Session", UID "different-session-uid")`},
		{store.BranchClaimOwnerTask, "task-owner-uid", `claim holder unresolved (owner kind "Task", UID "task-owner-uid")`},
	} {
		controls.claim.OwnerKind, controls.claim.OwnerUID = test.kind, test.uid
		cause := reconciler.repositoryMonitorRepairBranchClaimReleased(ctx, monitor.Namespace, task.Spec.Workspace, "repair-session")
		expired := reconciler.repositoryMonitorClaimHandoffExpired(ctx, monitor, cause)
		require.ErrorIs(t, expired, errRepositoryMonitorClaimHandoffExpired)
		require.ErrorIs(t, expired, errRepositoryMonitorBranchClaimHandoffPending)
		completedAt := time.Now()
		run.CompletedAt = &completedAt
		require.NoError(t, reconciler.persistRepositoryMonitorRunFailure(ctx, monitor, run, repositoryMonitorRunFailureState(expired), expired))
		persisted, err := state.GetMonitorRun(ctx, monitor.Namespace, run.ID)
		require.NoError(t, err)
		require.Equal(t, repositoryMonitorRunPhaseFailed, persisted.Phase)
		require.Contains(t, persisted.Error, "["+repositoryMonitorRunFailurePermanent+"] claim_handoff_expired")
		require.Contains(t, persisted.Error, test.want)
	}
	for _, branch := range []string{"feature", "fix-timeout", "orka/connection refused"} {
		expired := reconciler.repositoryMonitorClaimHandoffExpired(ctx, monitor, fmt.Errorf("%w: branch %s", errRepositoryMonitorBranchClaimHandoffPending, branch))
		require.ErrorIs(t, expired, errRepositoryMonitorBranchClaimHandoffPending)
		require.Equal(t, repositoryMonitorRunFailurePermanent, repositoryMonitorRunFailureState(expired))
		require.False(t, repositoryMonitorFailedCommandRunRetryable("["+repositoryMonitorRunFailureState(expired)+"]"))
	}
}

func TestRepositoryMonitorIssuePublicationSweepRechecksSkipsAfterMonitorChange(t *testing.T) {
	ctx := t.Context()
	monitor, task, job, publication := issuePublicationCleanupFixture()
	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	monitor.Generation = 1
	state := setupControllerSQLiteStore(t)
	require.NoError(t, state.CreateImplementationJob(ctx, &job))
	controls := &issuePublicationCleanupControls{publication: publication, control: &store.SessionControl{
		Namespace: task.Namespace, SessionName: task.Spec.SessionRef.Name, SessionUID: publication.SessionUID,
	}}
	deletes := 0
	reconciler := &RepositoryMonitorReconciler{Store: state, DurableControlStore: controls,
		Client: fake.NewClientBuilder().WithScheme(newTestScheme()).WithObjects(task).Build(),
		SessionDeleter: issuePublicationDeleteFunc(func(context.Context, string, string) error {
			deletes++
			return nil
		}),
		SessionCleanupCompletions: issuePublicationCompletionFunc(func(_ context.Context, namespace, name string) (*store.SessionCleanupCompletion, error) {
			return &store.SessionCleanupCompletion{Namespace: namespace, SessionName: name, SessionUID: publication.SessionUID}, nil
		}),
	}
	for range 2 {
		require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	}
	require.Zero(t, deletes)
	progress := reconciler.issuePublicationCleanup.forMonitor(monitor.UID)
	require.Contains(t, progress.skipped, job.ID)
	require.NotContains(t, progress.completed, job.ID)

	monitor.Spec.Agents.Repairer = nil
	monitor.Generation = 2
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	require.Equal(t, 1, deletes)
	require.Contains(t, progress.completed, job.ID)

	monitor.Spec.Agents.Repairer = &corev1alpha1.AgentReference{Name: "repairer"}
	monitor.Generation = 3
	require.NoError(t, reconciler.sweepIssuePublicationSessions(ctx, monitor))
	require.Equal(t, 1, deletes)
}

func TestRepositoryMonitorImplementationTaskRecoversLegacySessionRef(t *testing.T) {
	for name, persistErr := range map[string]func(*corev1alpha1.Task) error{
		"already exists": func(task *corev1alpha1.Task) error {
			return apierrors.NewAlreadyExists(corev1alpha1.GroupVersion.WithResource("tasks").GroupResource(), task.Name)
		},
		"ambiguous create": func(*corev1alpha1.Task) error { return errors.New("timeout after task persisted") },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			monitor, secret := repositoryMonitorInventoryTestObjects("legacy-recovery")
			monitor.Spec.Agents.Implementer = &corev1alpha1.AgentReference{Name: "implementer"}
			configureRepositoryMonitorTestWriteCredentials(monitor)
			legacyName := ""
			mutate := func(*corev1alpha1.Task) {}
			kubeClient := fake.NewClientBuilder().WithScheme(newTestScheme()).
				WithObjects(repositoryMonitorControllerObjects(monitor, secret)...).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						task, ok := obj.(*corev1alpha1.Task)
						if !ok {
							return c.Create(ctx, obj, opts...)
						}
						legacy := task.DeepCopy()
						legacyName = repositoryMonitorPublicationSessionName(monitor, legacy.Spec.Workspace.PushBranch)
						legacy.Spec.SessionRef.Name = legacyName
						mutate(legacy)
						if err := c.Create(ctx, legacy, opts...); err != nil {
							return err
						}
						return persistErr(task)
					},
				}).Build()
			reconciler := &RepositoryMonitorReconciler{Client: kubeClient, Scheme: kubeClient.Scheme(), Store: setupControllerSQLiteStore(t)}
			item := &store.MonitorItem{MonitorNamespace: monitor.Namespace, MonitorName: monitor.Name, Kind: repositoryMonitorIssueKind, ItemKey: "78", Number: 78, SnapshotDigest: "sha256:legacy"}
			run := &store.MonitorRun{ID: "run-legacy"}
			command := &store.CommandEvent{ID: "cmd-legacy", Intent: repositoryMonitorCommandIntentImplement}
			create := func() (string, error) {
				name, _, err := reconciler.createRepositoryMonitorIssueActionTask(ctx, monitor, run, command, item, "orka-agents", "orka",
					repositoryMonitorIssueActionImplementation, repositoryMonitorIssuePhaseImplementationQueued, monitor.Spec.Agents.Implementer)
				return name, err
			}
			taskName, err := create()
			require.NoError(t, err)
			recovered := &corev1alpha1.Task{}
			require.NoError(t, kubeClient.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: taskName}, recovered))
			require.Equal(t, legacyName, recovered.Spec.SessionRef.Name)

			require.NoError(t, kubeClient.Delete(ctx, recovered))
			mutate = func(task *corev1alpha1.Task) { task.Spec.SessionRef.Name = "monbranch-legacy-recovery-other" }
			_, err = create()
			require.ErrorContains(t, err, "spec does not match")

			require.NoError(t, kubeClient.Delete(ctx, &corev1alpha1.Task{ObjectMeta: metav1.ObjectMeta{Namespace: monitor.Namespace, Name: taskName}}))
			mutate = func(task *corev1alpha1.Task) { task.Spec.Prompt += " changed" }
			_, err = create()
			require.ErrorContains(t, err, "spec does not match")
		})
	}
}
