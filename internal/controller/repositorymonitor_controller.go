/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"time"

	cron "github.com/robfig/cron/v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/metrics"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/security"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/tools"
	"github.com/orka-agents/orka/internal/workerenv"
)

const (
	repositoryMonitorPhasePending   = "Pending"
	repositoryMonitorPhaseReady     = "Ready"
	repositoryMonitorPhaseError     = "Error"
	repositoryMonitorPhaseSuspended = "Suspended"

	repositoryMonitorRunTriggerSchedule        = "schedule"
	repositoryMonitorRunPhaseQueued            = "queued"
	repositoryMonitorRunPhaseRunning           = "running"
	repositoryMonitorRunPhaseWaitingForSession = "waiting_for_session"
	repositoryMonitorRunPhaseSucceeded         = "succeeded"
	repositoryMonitorRunPhaseFailed            = "failed"
	repositoryMonitorRunRetryScheduled         = "retry_scheduled"
	repositoryMonitorRunFailurePermanent       = "run_failed"
	repositoryMonitorCommandIntentReview       = "review"
	repositoryMonitorCommandIntentFixCI        = "fix_ci"
	repositoryMonitorCommandIntentUpdateBranch = "update_branch"
	repositoryMonitorCommandIntentDecompose    = "decompose"
	repositoryMonitorCommandIntentTriage       = "triage"
	repositoryMonitorCommandIntentResearch     = "research"
	repositoryMonitorCommandIntentPlan         = "plan"

	repositoryMonitorRunningRunTimeout           = 30 * time.Minute
	repositoryMonitorValidationRetry             = time.Minute
	repositoryMonitorStaleRunError               = "[retry_scheduled] repository monitor run did not complete within "
	repositoryMonitorInterruptedRunError         = "[retry_scheduled] repository monitor run was interrupted before it recorded completion"
	repositoryMonitorInterruptedRunRecordTimeout = 10 * time.Second

	repositoryMonitorRunTimeoutField = "timeout"
	repositoryMonitorRunErrorTimeout = "timeout"

	repositoryMonitorReasonReviewerCredentialsInvalid = "ReviewerCredentialsInvalid"
	repositoryMonitorReasonGitSecretInvalid           = "GitSecretInvalid"
	repositoryMonitorReasonLegacyValidationCommands   = "LegacyValidationCommandsUnsupported"
	repositoryMonitorReasonValidationImageInvalid     = "InvalidValidationImage"
	repositoryMonitorReasonValidationSettingsInvalid  = "ValidationSettingsInvalid"
	repositoryMonitorReasonInvalidSchedule            = "InvalidSchedule"
	repositoryMonitorReasonRunFailed                  = "RunFailed"
)

type RepositoryMonitorReconciler struct {
	client.Client
	APIReader                 client.Reader
	Scheme                    *runtime.Scheme
	Store                     store.RepositoryMonitorStore
	ResultStore               store.ResultStore
	ArtifactStore             store.ArtifactStore
	DurableControlStore       store.DurableControlStore
	SessionDeleter            repositoryMonitorSessionDeleter
	SessionCleanupCompletions repositoryMonitorSessionCleanupCompletions
	SessionIdentity           repositoryMonitorSessionIdentityResolver
	issuePublicationCleanup   issuePublicationCleanupProgress
	claimHandoffRetryDelay    time.Duration
	repairRunDeferred         sync.Map
	ControllerEpochManager    *ControllerEpochManager
	HTTPClient                *http.Client
	GitHubAPIBaseURL          string
	CommentAssetBaseURL       string
	EnforceNamespaceIsolation bool
	BranchRebaser             RepositoryMonitorBranchRebaser

	activeRunsMu sync.Mutex
	activeRuns   map[string]struct{}

	settlePushedMu sync.Mutex
	settlePushed   map[string]repositoryMonitorRememberedPush

	pollStateOnce sync.Once
	pollState     *repositoryMonitorPollState

	mutationRetryMu      sync.Mutex
	mutationRetryAt      map[string]time.Time
	mutationRetryGroupAt map[string]time.Time
}

// +kubebuilder:rbac:groups=core.orka.ai,resources=repositorymonitors,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core.orka.ai,resources=repositorymonitors/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core.orka.ai,resources=repositorymonitors/finalizers,verbs=update
// +kubebuilder:rbac:groups=core.orka.ai,resources=tasks,verbs=get;list;watch;create
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;create;delete

func (r *RepositoryMonitorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("repositorymonitor")

	monitor, found, err := r.getRepositoryMonitor(ctx, req)
	if err != nil {
		logger.Error(err, "failed to get repository monitor")
		return ctrl.Result{}, err
	}
	if !found {
		return ctrl.Result{}, nil
	}

	state, handled, result, err := r.prepareRepositoryMonitor(ctx, monitor)
	if err != nil || handled {
		return result, err
	}

	if err := r.Store.UpsertRepositoryMonitor(ctx, &store.RepositoryMonitorRecord{
		Namespace:  monitor.Namespace,
		Name:       monitor.Name,
		UID:        string(monitor.UID),
		RepoURL:    monitor.Spec.RepoURL,
		Owner:      state.owner,
		Repository: state.repository,
		Branch:     effectiveRepositoryMonitorBranch(monitor),
		Generation: monitor.Generation,
		CreatedAt:  monitor.CreationTimestamp.Time,
	}); err != nil {
		logger.Error(err, "failed to upsert repository monitor metadata")
		return ctrl.Result{}, err
	}

	if err := r.refreshMonitorUsageOutcomes(ctx, monitor); err != nil {
		return ctrl.Result{}, err
	}
	if err := r.queueRepositoryMonitorWorkflowPoll(ctx, monitor); err != nil {
		return ctrl.Result{}, err
	}
	result, err = r.reconcileRepositoryMonitorRuns(ctx, monitor, state)
	if err == nil && !state.suspended && repositoryMonitorPullRequestsEnabled(monitor.Spec) && repositoryMonitorManagedWorkflow(monitor) && (result.RequeueAfter == 0 || result.RequeueAfter > repositoryMonitorWorkflowPollInterval) {
		result.RequeueAfter = repositoryMonitorWorkflowPollInterval
	}
	if err == nil {
		next, due, wakeErr := r.repositoryMonitorWakeupRequeue(ctx, monitor, state.suspended)
		if wakeErr != nil {
			return result, wakeErr
		}
		if due && result.RequeueAfter != 0 {
			next = 0
		}
		if next > 0 && (result.RequeueAfter == 0 || next < result.RequeueAfter) {
			result.RequeueAfter = next
		}
	}
	if err == nil && (result.RequeueAfter == 0 || result.RequeueAfter > usageOutcomeBacklogInterval) {
		next, pollErr := r.usageOutcomeRequeueAfter(ctx, monitor)
		if pollErr != nil {
			return result, pollErr
		}
		if next > 0 && (result.RequeueAfter == 0 || next < result.RequeueAfter) {
			result.RequeueAfter = next
		}
	}
	return result, err
}

type repositoryMonitorReconcileState struct {
	owner       string
	repository  string
	schedule    cron.Schedule
	scheduleErr error
	suspended   bool
}

func (r *RepositoryMonitorReconciler) getRepositoryMonitor(ctx context.Context, req ctrl.Request) (*corev1alpha1.RepositoryMonitor, bool, error) {
	monitor := &corev1alpha1.RepositoryMonitor{}
	if err := r.Get(ctx, req.NamespacedName, monitor); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, false, err
		}
		if r.Store != nil {
			if deleteErr := r.Store.DeleteRepositoryMonitor(ctx, req.Namespace, req.Name); deleteErr != nil && !errorsIsStoreNotFound(deleteErr) {
				return nil, false, deleteErr
			}
		}
		return nil, false, nil
	}
	return monitor, true, nil
}

func (r *RepositoryMonitorReconciler) prepareRepositoryMonitor(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (repositoryMonitorReconcileState, bool, ctrl.Result, error) {
	suspended := repositoryMonitorSuspended(monitor)
	if r.Store == nil {
		if suspended {
			err := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseSuspended, "Suspended", "Repository monitor scheduled runs are suspended")
			return repositoryMonitorReconcileState{}, true, ctrl.Result{}, err
		}
		err := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "StoreUnavailable", "Repository monitor store is not configured")
		return repositoryMonitorReconcileState{}, true, ctrl.Result{RequeueAfter: time.Minute}, err
	}

	owner, repository, handled, validationRetryAfter, err := r.validateRepositoryMonitorSpec(ctx, monitor)
	if handled || err != nil {
		return repositoryMonitorReconcileState{}, handled, ctrl.Result{RequeueAfter: validationRetryAfter}, err
	}

	var schedule cron.Schedule
	var scheduleErr error
	if !suspended {
		schedule, scheduleErr = ParseRepositoryMonitorSchedule(monitor)
	}
	return repositoryMonitorReconcileState{owner: owner, repository: repository, schedule: schedule, scheduleErr: scheduleErr, suspended: suspended}, false, ctrl.Result{}, nil
}

func repositoryMonitorSuspended(monitor *corev1alpha1.RepositoryMonitor) bool {
	return monitor.Spec.Suspend != nil && *monitor.Spec.Suspend
}

func ParseRepositoryMonitorSchedule(monitor *corev1alpha1.RepositoryMonitor) (cron.Schedule, error) {
	schedule := repositoryMonitorSchedule(monitor)
	if schedule == "" {
		return nil, nil
	}
	return parseRepositorySchedule(schedule)
}

const repositoryMonitorReasonUnsupportedReviewerAgent = "UnsupportedReviewerAgent"

func repositoryMonitorValidationSpecProblem(spec corev1alpha1.RepositoryMonitorValidationSpec) (string, string) {
	if image := spec.Image; image != "" && !tools.ValidRepositoryValidationImage(image) {
		return repositoryMonitorReasonValidationImageInvalid, "spec.validation.image must be a valid digest-pinned OCI image reference with sha256"
	}
	if err := tools.ValidateRepositoryValidationSettings(spec); err != nil {
		return repositoryMonitorReasonValidationSettingsInvalid, err.Error()
	}
	return "", ""
}

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorSpec(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (string, string, bool, time.Duration, error) {
	owner, repository, err := security.ParseGitHubRepositoryURL(monitor.Spec.RepoURL)
	if err != nil {
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "InvalidRepositoryURL", repositoryScanConditionMessage(err.Error(), "invalid repository URL"))
		return "", "", true, 0, updateErr
	}
	if err := validateRepositoryMonitorSupportedTargets(monitor.Spec); err != nil {
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "UnsupportedTarget", repositoryScanConditionMessage(err.Error(), "unsupported repository monitor target"))
		return "", "", true, 0, updateErr
	}
	if strings.TrimSpace(monitor.Spec.Validation.Mode) != "" || len(monitor.Spec.Validation.Commands) > 0 {
		message := "spec.validation.mode and spec.validation.commands are no longer supported; replace them with a digest-pinned spec.validation.image"
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, repositoryMonitorReasonLegacyValidationCommands, message)
		return "", "", true, 0, updateErr
	}
	if reason, message := repositoryMonitorValidationSpecProblem(monitor.Spec.Validation); reason != "" {
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
		return "", "", true, 0, updateErr
	}
	if repositoryMonitorPullRequestsEnabled(monitor.Spec) && (monitor.Spec.Agents.Reviewer == nil || strings.TrimSpace(monitor.Spec.Agents.Reviewer.Name) == "") {
		message := "spec.agents.reviewer.name is required when pull request monitoring is enabled"
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "MissingReviewerAgent", message)
		return "", "", true, 0, updateErr
	}
	if reason, message, err := r.validateRepositoryMonitorReviewerAgent(ctx, monitor); reason != "" || err != nil {
		if err != nil {
			return "", "", false, 0, err
		}
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	if err := validateRepositoryMonitorCommandLabels(monitor.Spec); err != nil {
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "InvalidCommandLabels", err.Error())
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	if err := ValidateRepositoryMonitorCommentTriggers(monitor.Spec); err != nil {
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, "InvalidCommentTriggers", err.Error())
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	if reason, message, err := r.validateRepositoryMonitorIssueReadOnlyAgents(ctx, monitor); reason != "" || err != nil {
		if err != nil {
			return "", "", false, 0, err
		}
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	if reason, message, err := r.validateRepositoryMonitorImplementerAgent(ctx, monitor); reason != "" || err != nil {
		if err != nil {
			return "", "", false, 0, err
		}
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	if monitor.Spec.Repair.Enabled && monitor.Spec.Agents.Repairer != nil && strings.TrimSpace(monitor.Spec.Agents.Repairer.Name) != "" {
		repairMonitor := monitor.DeepCopy()
		repairMonitor.Spec.Targets.Issues.Enabled = true
		repairMonitor.Spec.IssueWorkflow.Implementation.Enabled = nil
		repairMonitor.Spec.Agents.Implementer = monitor.Spec.Agents.Repairer
		if reason, message, err := r.validateRepositoryMonitorImplementerAgent(ctx, repairMonitor); reason != "" || err != nil {
			if err != nil {
				return "", "", false, 0, err
			}
			reason = strings.ReplaceAll(reason, "Implementer", "Repairer")
			message = strings.ReplaceAll(message, "implementer", "repairer")
			updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
			return "", "", true, repositoryMonitorValidationRetry, updateErr
		}
	}
	if reason, message, err := r.validateRepositoryMonitorGitSecret(ctx, monitor); reason != "" || err != nil {
		if err != nil {
			return "", "", false, 0, err
		}
		updateErr := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, repositoryMonitorPhaseError, reason, message)
		return "", "", true, repositoryMonitorValidationRetry, updateErr
	}
	return owner, repository, false, 0, nil
}

func validateRepositoryMonitorCommandLabels(spec corev1alpha1.RepositoryMonitorSpec) error {
	if !spec.Targets.Issues.Enabled || !spec.Triggers.GitHub.Labels.Enabled {
		return nil
	}
	label := strings.TrimSpace(spec.Triggers.GitHub.Labels.Issues.Implement)
	if label == "" {
		label = "orka:implement"
	}
	guards := append([]string(nil), spec.Policy.ProtectedLabels...)
	guards = append(guards, repositoryMonitorPauseLabels(spec)...)
	for _, guard := range guards {
		if strings.EqualFold(strings.TrimSpace(guard), label) {
			return fmt.Errorf("implementation label must not also be a pause or protected label")
		}
	}
	if spec.Targets.Issues.Enabled && spec.Triggers.GitHub.Labels.Enabled && spec.Triggers.GitHub.Labels.ConsumeCommandLabels {
		for _, required := range spec.Targets.Issues.IncludeLabels {
			if strings.EqualFold(strings.TrimSpace(required), label) {
				return fmt.Errorf("spec.targets.issues.includeLabels must not contain the implementation label when command labels are consumed")
			}
		}
	}
	return nil
}

func (r *RepositoryMonitorReconciler) resolveRepositoryMonitorAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, role string, ref *corev1alpha1.AgentReference) (*corev1alpha1.Agent, string, string, error) {
	field := "spec.agents." + role
	reasonPrefix := strings.ToUpper(role[:1]) + role[1:]
	agentNamespace := strings.TrimSpace(ref.Namespace)
	if agentNamespace == "" {
		agentNamespace = monitor.Namespace
	}
	if r.EnforceNamespaceIsolation && agentNamespace != monitor.Namespace {
		return nil, reasonPrefix + "NamespaceInvalid", fmt.Sprintf("%s namespace %q must match monitor namespace %q when namespace isolation is enforced", field, agentNamespace, monitor.Namespace), nil
	}
	agent := &corev1alpha1.Agent{}
	if err := r.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: agentNamespace}, agent); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, reasonPrefix + "AgentNotFound", fmt.Sprintf("%s %q not found in namespace %q", field, ref.Name, agentNamespace), nil
		}
		return nil, "", "", err
	}
	return agent, "", "", nil
}

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorReviewerAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (string, string, error) {
	if !repositoryMonitorPullRequestsEnabled(monitor.Spec) {
		return "", "", nil
	}
	reviewer := monitor.Spec.Agents.Reviewer
	if reviewer == nil || strings.TrimSpace(reviewer.Name) == "" {
		return "", "", nil
	}
	agent, reason, message, err := r.resolveRepositoryMonitorAgent(ctx, monitor, "reviewer", reviewer)
	if reason != "" || err != nil {
		return reason, message, err
	}
	if agent.Spec.Runtime == nil {
		return repositoryMonitorReasonUnsupportedReviewerAgent, fmt.Sprintf("spec.agents.reviewer %q must use a built-in claude, codex, or opencode runtime for read-only repository monitor reviews", reviewer.Name), nil
	}
	if agent.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		return repositoryMonitorReasonUnsupportedReviewerAgent, fmt.Sprintf("spec.agents.reviewer %q cannot use runtimeRef because external runtimes cannot enforce read-only credential and tool isolation; use built-in claude, codex, or opencode", reviewer.Name), nil
	}
	switch agent.Spec.Runtime.Type {
	case corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCodex:
	case corev1alpha1.AgentRuntimeOpencode:
		if err := ValidateOpenCodeAgentSpec(agent); err != nil {
			return repositoryMonitorReasonUnsupportedReviewerAgent, fmt.Sprintf("spec.agents.reviewer %q has an invalid OpenCode configuration: %v", reviewer.Name, err), nil
		}
	case corev1alpha1.AgentRuntimeCopilot:
		fallthrough
	default:
		return repositoryMonitorReasonUnsupportedReviewerAgent, fmt.Sprintf("spec.agents.reviewer %q runtime %q is not supported for read-only repository monitor reviews; use claude, codex, or opencode", reviewer.Name, agent.Spec.Runtime.Type), nil
	}
	if err := validateBuiltInACPAgentCredentialSecretRef(agent); err != nil {
		return repositoryMonitorReasonReviewerCredentialsInvalid, fmt.Sprintf("spec.agents.reviewer %q must omit spec.secretRef; provider credentials are supplied by the controller-managed runtime proxy", reviewer.Name), nil
	}
	return "", "", nil
}

const repositoryMonitorReasonImplementerAuthInvalid = "ImplementerCredentialsInvalid"

const repositoryMonitorReasonUnsupportedImplementerAgent = "UnsupportedImplementerAgent"

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorImplementerAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (string, string, error) {
	if monitor == nil || !monitor.Spec.Targets.Issues.Enabled || (monitor.Spec.IssueWorkflow.Implementation.Enabled != nil && !*monitor.Spec.IssueWorkflow.Implementation.Enabled) {
		return "", "", nil
	}
	ref := monitor.Spec.Agents.Implementer
	if ref == nil || strings.TrimSpace(ref.Name) == "" {
		return "", "", nil
	}
	agent, reason, message, err := r.resolveRepositoryMonitorAgent(ctx, monitor, "implementer", ref)
	if reason != "" || err != nil {
		return reason, message, err
	}
	if agent.Spec.Runtime == nil {
		return repositoryMonitorReasonUnsupportedImplementerAgent, fmt.Sprintf("spec.agents.implementer %q must configure a CLI runtime", ref.Name), nil
	}
	if agent.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		return repositoryMonitorReasonUnsupportedImplementerAgent, fmt.Sprintf("spec.agents.implementer %q cannot use runtimeRef because external runtimes cannot enforce implementation credential isolation; use built-in codex or claude", ref.Name), nil
	}
	switch agent.Spec.Runtime.Type {
	case corev1alpha1.AgentRuntimeCodex, corev1alpha1.AgentRuntimeClaude:
		if err := validateBuiltInACPAgentCredentialSecretRef(agent); err != nil {
			return repositoryMonitorReasonImplementerAuthInvalid, fmt.Sprintf("spec.agents.implementer %q must omit spec.secretRef; provider credentials are supplied by the controller-managed runtime proxy", ref.Name), nil
		}
		return "", "", nil
	case corev1alpha1.AgentRuntimeCopilot:
		return repositoryMonitorReasonUnsupportedImplementerAgent, fmt.Sprintf("spec.agents.implementer %q cannot use copilot because its runtime credential can mutate GitHub; use codex or claude", ref.Name), nil
	case corev1alpha1.AgentRuntimeOpencode:
	}
	return repositoryMonitorReasonUnsupportedImplementerAgent, fmt.Sprintf("spec.agents.implementer %q runtime %q is not supported; use built-in codex or claude", ref.Name, agent.Spec.Runtime.Type), nil
}

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorIssueReadOnlyAgents(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (string, string, error) {
	if monitor == nil || !monitor.Spec.Targets.Issues.Enabled {
		return "", "", nil
	}
	candidates := []struct {
		role    string
		ref     *corev1alpha1.AgentReference
		enabled bool
	}{
		{role: "triager", ref: monitor.Spec.Agents.Triager, enabled: monitor.Spec.IssueWorkflow.Triage.Enabled == nil || *monitor.Spec.IssueWorkflow.Triage.Enabled},
		{role: "researcher", ref: monitor.Spec.Agents.Researcher, enabled: monitor.Spec.IssueWorkflow.Research.Enabled == nil || *monitor.Spec.IssueWorkflow.Research.Enabled},
		{role: "planner", ref: monitor.Spec.Agents.Planner, enabled: monitor.Spec.IssueWorkflow.Planning.Enabled == nil || *monitor.Spec.IssueWorkflow.Planning.Enabled},
	}
	for _, candidate := range candidates {
		if !candidate.enabled || candidate.ref == nil || strings.TrimSpace(candidate.ref.Name) == "" {
			continue
		}
		reason, message, err := r.validateRepositoryMonitorIssueReadOnlyAgent(ctx, monitor, candidate.role, candidate.ref)
		if reason != "" || err != nil {
			return reason, message, err
		}
	}
	return "", "", nil
}

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorIssueReadOnlyAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, role string, ref *corev1alpha1.AgentReference) (string, string, error) {
	field := "spec.agents." + role
	reasonPrefix := strings.ToUpper(role[:1]) + role[1:]
	agent, reason, message, err := r.resolveRepositoryMonitorAgent(ctx, monitor, role, ref)
	if reason != "" || err != nil {
		return reason, message, err
	}
	if agent.Spec.Runtime == nil {
		runtimeType := corev1alpha1.AgentRuntimeType("")
		return "Unsupported" + reasonPrefix + "Agent", fmt.Sprintf("%s %q runtime %q is not supported for read-only repository monitor tasks; use claude, codex, or opencode", field, ref.Name, runtimeType), nil
	}
	if agent.Spec.Runtime.RuntimeRef != nil && strings.TrimSpace(agent.Spec.Runtime.RuntimeRef.Name) != "" {
		return "Unsupported" + reasonPrefix + "Agent", fmt.Sprintf("%s %q cannot use runtimeRef because external runtimes cannot enforce read-only credential and tool isolation; use built-in claude, codex, or opencode", field, ref.Name), nil
	}
	switch agent.Spec.Runtime.Type {
	case corev1alpha1.AgentRuntimeOpencode:
		if err := ValidateOpenCodeAgentSpec(agent); err != nil {
			return "Unsupported" + reasonPrefix + "Agent", fmt.Sprintf("%s %q has an invalid OpenCode configuration: %v", field, ref.Name, err), nil
		}
	case corev1alpha1.AgentRuntimeClaude, corev1alpha1.AgentRuntimeCodex:
	case corev1alpha1.AgentRuntimeCopilot:
		fallthrough
	default:
		return "Unsupported" + reasonPrefix + "Agent", fmt.Sprintf("%s %q runtime %q is not supported for read-only repository monitor tasks; use claude, codex, or opencode", field, ref.Name, agent.Spec.Runtime.Type), nil
	}
	if err := validateBuiltInACPAgentCredentialSecretRef(agent); err != nil {
		return reasonPrefix + "CredentialsInvalid", fmt.Sprintf("%s %q must omit spec.secretRef; provider credentials are supplied by the controller-managed runtime proxy", field, ref.Name), nil
	}
	return "", "", nil
}

func (r *RepositoryMonitorReconciler) validateRepositoryMonitorGitSecret(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (string, string, error) {
	return r.validateRepositoryMonitorCredentialRefs(ctx, monitor)
}

func repositoryMonitorGitSecretHasToken(secret *corev1.Secret) bool {
	if secret == nil {
		return false
	}
	for _, key := range []string{defaultACPWorkspaceCredentialKey, "password", workerenv.GitHubToken} {
		if value := strings.TrimSpace(string(secret.Data[key])); value != "" {
			return true
		}
	}
	return false
}

//nolint:gocyclo // Reconcile run processing is intentionally linear across durable queues.
func (r *RepositoryMonitorReconciler) reconcileRepositoryMonitorRuns(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, state repositoryMonitorReconcileState) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("repositorymonitor")

	ingestedRepairs, err := r.ingestCompletedRepositoryMonitorRepairTasks(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to ingest completed repository monitor repair task")
		return ctrl.Result{}, err
	}
	ingestedIssueActions, err := r.ingestCompletedRepositoryMonitorIssueTasks(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to ingest completed repository monitor issue task")
		return ctrl.Result{}, err
	}
	if err := r.sweepIssuePublicationSessions(ctx, monitor); err != nil {
		logger.Error(err, "failed to list repository monitor publication Sessions for cleanup")
	}
	mutationRetryAfter := r.retryRepositoryMonitorAbandonedMutations(ctx, monitor)
	pendingSupersessions := r.reconcileRepositoryMonitorSupersessions(ctx, monitor)
	ingestedReviews, pendingReviews, err := r.ingestCompletedRepositoryMonitorReviewTasks(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to ingest completed repository monitor review task")
		return ctrl.Result{}, err
	}
	publishedReviews, err := r.publishPendingRepositoryMonitorReviewRecords(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to publish pending repository monitor review")
		return ctrl.Result{}, err
	}
	pendingRecordings, err := r.recoverInterruptedRepositoryMonitorCommandRecordings(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to recover interrupted repository monitor commands")
		return ctrl.Result{}, err
	}
	pendingReviews = pendingReviews || pendingRecordings
	queuedCommands, err := r.enqueueAcceptedRepositoryMonitorCommands(ctx, monitor)
	if err != nil {
		logger.Error(err, "failed to enqueue accepted repository monitor commands")
		return ctrl.Result{}, err
	}
	pendingAsks, askErr := r.reconcileRepositoryMonitorAskCommands(ctx, monitor, state.owner, state.repository)
	if askErr != nil {
		logger.Error(askErr, "failed to reconcile repository monitor ask commands")
		pendingAsks = true
	}

	requeueAfter := mutationRetryAfter
	if pendingSupersessions || pendingReviews || publishedReviews || pendingAsks {
		requeueAfter = minPositiveDuration(requeueAfter, repositoryMonitorValidationRetry)
	}
	processedRun, runRetryAfter, err := r.processNextQueuedMonitorRun(ctx, monitor, state.owner, state.repository)
	if err != nil {
		logger.Error(err, "failed to process repository monitor run")
		return ctrl.Result{}, err
	}
	requeueAfter = minPositiveDuration(requeueAfter, runRetryAfter)
	if processedRun != nil {
		if err := r.updateStatusAfterMonitorRun(ctx, monitor, processedRun); err != nil {
			return ctrl.Result{}, err
		}
		dormant, err := store.MonitorRunIsDormantWakeup(ctx, r.Store, *processedRun, time.Now())
		if err != nil {
			return ctrl.Result{}, err
		}
		if dormant {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{RequeueAfter: minimumRepositoryMonitorRequeueAfter(minPositiveDuration(requeueAfter, 15*time.Second))}, nil
	}

	var queuedRun *store.MonitorRun
	if !state.suspended && state.scheduleErr == nil && state.schedule != nil && !pendingReviews {
		run, next, err := r.enqueueScheduledRunIfDue(ctx, monitor, state.schedule, runRetryAfter)
		if err != nil {
			logger.Error(err, "failed to enqueue scheduled repository monitor run")
			return ctrl.Result{}, err
		}
		queuedRun = run
		requeueAfter = minPositiveDuration(requeueAfter, next)
	}

	if phase, reason, message := repositoryMonitorScheduleProblem(state.suspended, state.scheduleErr); reason != "" {
		err := r.updateRepositoryMonitorNotReadyCondition(ctx, monitor, phase, reason, message)
		return ctrl.Result{RequeueAfter: minimumRepositoryMonitorRequeueAfter(requeueAfter)}, err
	}
	if queuedRun == nil && (runRetryAfter > 0 || pendingReviews) {
		return ctrl.Result{RequeueAfter: minimumRepositoryMonitorRequeueAfter(requeueAfter)}, nil
	}

	if queuedCommands || ingestedRepairs || ingestedIssueActions || ingestedReviews || publishedReviews {
		latestRun, err := r.latestCompletedMonitorRun(ctx, monitor)
		if err != nil {
			return ctrl.Result{}, err
		}
		if latestRun != nil {
			if err := r.updateStatusAfterMonitorRun(ctx, monitor, latestRun); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	if queuedRun == nil {
		latestRun, err := r.latestCompletedMonitorRun(ctx, monitor)
		if err != nil {
			return ctrl.Result{}, err
		}
		if latestRun != nil {
			if err := r.updateStatusAfterMonitorRun(ctx, monitor, latestRun); err != nil {
				return ctrl.Result{}, err
			}
			if requeueAfter > 0 {
				if requeueAfter < time.Second {
					requeueAfter = time.Second
				}
				return ctrl.Result{RequeueAfter: requeueAfter}, nil
			}
			return ctrl.Result{}, nil
		}
	}

	if err := r.updateStatusWithRetry(ctx, monitor, func(m *corev1alpha1.RepositoryMonitor) {
		m.Status.Phase = repositoryMonitorPhaseReady
		reason := "MetadataRecorded"
		message := "Repository monitor metadata is recorded"
		if queuedRun != nil {
			m.Status.LastRunID = queuedRun.ID
			reason = "RunQueued"
			message = "Scheduled repository monitor run queued"
		}
		m.Status.ObservedGeneration = m.Generation
		meta.SetStatusCondition(&m.Status.Conditions, readyCondition(m.Generation, metav1.ConditionTrue, reason, message))
	}); err != nil {
		return ctrl.Result{}, err
	}

	if queuedRun != nil {
		return ctrl.Result{RequeueAfter: minimumRepositoryMonitorRequeueAfter(minPositiveDuration(requeueAfter, 15*time.Second))}, nil
	}
	if requeueAfter = minimumRepositoryMonitorRequeueAfter(requeueAfter); requeueAfter > 0 {
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	return ctrl.Result{}, nil
}

func minimumRepositoryMonitorRequeueAfter(requeueAfter time.Duration) time.Duration {
	if requeueAfter <= 0 {
		return 0
	}
	if requeueAfter < time.Second {
		return time.Second
	}
	return requeueAfter
}

func RepositoryMonitorRunsBlockedCondition(monitor *corev1alpha1.RepositoryMonitor) *metav1.Condition {
	if monitor == nil || monitor.Status.Phase != repositoryMonitorPhaseError {
		return nil
	}
	ready := meta.FindStatusCondition(monitor.Status.Conditions, readyConditionType)
	if ready == nil || ready.Status != metav1.ConditionFalse || ready.ObservedGeneration != monitor.Generation {
		return nil
	}
	switch ready.Reason {
	case repositoryMonitorReasonRunFailed, repositoryMonitorReasonInvalidSchedule:
		return nil
	}
	return ready
}

func repositoryMonitorScheduleProblem(suspended bool, scheduleErr error) (phase, reason, message string) {
	if suspended {
		return repositoryMonitorPhaseSuspended, "Suspended", "Repository monitor scheduled runs are suspended"
	}
	if scheduleErr != nil {
		return repositoryMonitorPhaseError, repositoryMonitorReasonInvalidSchedule, repositoryScanConditionMessage(scheduleErr.Error(), "invalid monitor schedule")
	}
	return "", "", ""
}

func (r *RepositoryMonitorReconciler) updateRepositoryMonitorNotReadyCondition(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, phase, reason, message string) error {
	return r.updateStatusWithRetry(ctx, monitor, func(m *corev1alpha1.RepositoryMonitor) {
		setRepositoryMonitorNotReadyCondition(m, phase, reason, message)
	})
}

func setRepositoryMonitorNotReadyCondition(m *corev1alpha1.RepositoryMonitor, phase, reason, message string) {
	m.Status.Phase = phase
	m.Status.ObservedGeneration = m.Generation
	meta.SetStatusCondition(&m.Status.Conditions, readyCondition(m.Generation, metav1.ConditionFalse, reason, message))
}

func (r *RepositoryMonitorReconciler) latestCompletedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (*store.MonitorRun, error) {
	var latest *store.MonitorRun
	for _, phase := range []string{repositoryMonitorRunPhaseSucceeded, repositoryMonitorRunPhaseFailed} {
		runs, _, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{
			Namespace:   monitor.Namespace,
			MonitorName: monitor.Name,
			Phase:       phase,
			Limit:       1,
		})
		if err != nil {
			return nil, err
		}
		if len(runs) == 0 {
			continue
		}
		candidate := runs[0]
		if latest == nil || monitorRunCompletionTime(candidate).After(monitorRunCompletionTime(*latest)) {
			latest = &candidate
		}
	}
	return latest, nil
}

func monitorRunCompletionTime(run store.MonitorRun) time.Time {
	if run.CompletedAt != nil {
		return *run.CompletedAt
	}
	return run.StartedAt
}

func repositoryMonitorSchedule(monitor *corev1alpha1.RepositoryMonitor) string {
	schedule := strings.TrimSpace(monitor.Spec.Schedule)
	if schedule == "" {
		return ""
	}
	if monitor.Spec.TimeZone != nil && strings.TrimSpace(*monitor.Spec.TimeZone) != "" {
		return "CRON_TZ=" + strings.TrimSpace(*monitor.Spec.TimeZone) + " " + schedule
	}
	return schedule
}

func effectiveRepositoryMonitorBranch(monitor *corev1alpha1.RepositoryMonitor) string {
	if monitor.Spec.Branch != "" {
		return monitor.Spec.Branch
	}
	return defaultACPSourceBranch
}

func (r *RepositoryMonitorReconciler) enqueueScheduledRunIfDue(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, schedule cron.Schedule, runRetryAfter time.Duration) (*store.MonitorRun, time.Duration, error) {
	activeRun, err := r.activeMonitorRunExists(ctx, monitor)
	if err != nil {
		return nil, 0, err
	}
	if activeRun {
		if runRetryAfter > 0 {
			return nil, runRetryAfter, nil
		}
		return nil, 15 * time.Second, nil
	}

	runs, _, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Trigger:     repositoryMonitorRunTriggerSchedule,
		Limit:       1,
	})
	if err != nil {
		return nil, 0, err
	}

	base := monitor.CreationTimestamp.Time
	if base.IsZero() {
		base = time.Now()
	}
	if len(runs) > 0 && runs[0].StartedAt.After(base) {
		base = runs[0].StartedAt
	}

	now := time.Now()
	nextRun := schedule.Next(base)
	if now.Before(nextRun) {
		return nil, time.Until(nextRun), nil
	}

	run := &store.MonitorRun{
		ID:               fmt.Sprintf("monrun-%d", now.UTC().UnixNano()),
		MonitorNamespace: monitor.Namespace,
		MonitorName:      monitor.Name,
		Trigger:          repositoryMonitorRunTriggerSchedule,
		Phase:            repositoryMonitorRunPhaseQueued,
		StartedAt:        now,
	}
	if err := r.Store.CreateMonitorRun(ctx, run); err != nil {
		return nil, 0, err
	}
	return run, 15 * time.Second, nil
}

func (r *RepositoryMonitorReconciler) activeMonitorRunExists(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (bool, error) {
	for _, phase := range []string{repositoryMonitorRunPhaseQueued, repositoryMonitorRunPhaseRunning} {
		if _, found, err := r.firstLiveRepositoryMonitorRun(ctx, monitor, phase, false); err != nil || found {
			return found, err
		}
	}
	return false, nil
}

func (r *RepositoryMonitorReconciler) processNextQueuedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, owner, repository string) (*store.MonitorRun, time.Duration, error) {
	staleRun, requeueAfter, err := r.failStaleRunningMonitorRun(ctx, monitor)
	if err != nil || staleRun != nil || requeueAfter > 0 {
		return staleRun, requeueAfter, err
	}

	run, found, err := r.firstLiveRepositoryMonitorRun(ctx, monitor, repositoryMonitorRunPhaseQueued, true)
	if err != nil {
		return nil, 0, err
	}
	runs, _, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, Phase: repositoryMonitorRunPhaseWaitingForSession, OldestFirst: true, Limit: 1,
	})
	if err != nil {
		return nil, 0, err
	}
	if len(runs) > 0 && (!found || runs[0].StartedAt.Before(run.StartedAt)) {
		run, found = runs[0], true
	}
	if !found {
		return nil, 0, nil
	}
	if next := time.Until(run.StartedAt); next > 0 {
		return nil, next, nil
	}
	return r.processSelectedMonitorRun(ctx, monitor, run, owner, repository)
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorRunStarted(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, attempt string, resumedWait bool) error {
	if resumedWait {
		started, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
			Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunStartedEvent, Limit: 1,
		})
		if err != nil || len(started) > 0 {
			return err
		}
	}
	return r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorRunStartedEvent, "Repository monitor run started", map[string]any{repositoryMonitorRunAttemptField: attempt})
}

func (r *RepositoryMonitorReconciler) repositoryMonitorRepairSessionWaitDelay(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun) time.Duration {
	delay, _ := r.repositoryMonitorRepairRunWakeup()
	started, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunStartedEvent, Limit: 1,
	})
	if err != nil {
		log.FromContext(ctx).Error(err, "read the repair run start for its Session wait backoff; using the base delay", "run", run.ID)
		return delay
	}
	if len(started) > 0 && !started[0].CreatedAt.IsZero() {
		delay = max(delay, time.Since(started[0].CreatedAt)/2)
	}
	return min(delay, repositoryMonitorRepairSessionWaitMaxDelay)
}

func (r *RepositoryMonitorReconciler) processSelectedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run store.MonitorRun, owner, repository string) (*store.MonitorRun, time.Duration, error) {
	runKey := repositoryMonitorRunKey(monitor.Namespace, monitor.Name, run.ID)
	r.markMonitorRunActive(runKey)
	defer r.markMonitorRunInactive(runKey)
	processed, requeueAfter, err := r.executeClaimedMonitorRun(ctx, monitor, run, owner, repository)
	if err != nil && ctx.Err() != nil {
		if interrupted := r.recordInterruptedMonitorRun(ctx, monitor, run.ID, err); interrupted != nil {
			return interrupted, 0, nil
		}
	}
	return processed, requeueAfter, err
}

func (r *RepositoryMonitorReconciler) executeClaimedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run store.MonitorRun, owner, repository string) (*store.MonitorRun, time.Duration, error) {
	resumedWait := run.Phase == repositoryMonitorRunPhaseWaitingForSession
	run.Phase = repositoryMonitorRunPhaseRunning
	if err := r.Store.UpdateMonitorRun(ctx, &run); err != nil {
		return nil, 0, err
	}
	attempt := repositoryMonitorRunAttempt(&run)
	if err := r.recordRepositoryMonitorRunStarted(ctx, monitor, &run, attempt, resumedWait); err != nil {
		completedAt := time.Now()
		run.CompletedAt = &completedAt
		run.Phase = repositoryMonitorRunPhaseFailed
		run.Error = err.Error()
		if updateErr := r.Store.UpdateMonitorRun(ctx, &run); updateErr != nil {
			return nil, 0, fmt.Errorf("failed to record repository monitor run start: %w; additionally failed to mark run failed: %v", err, updateErr)
		}
		return &run, 0, nil
	}

	selected, createdTasks, skipped, processErr := r.processRepositoryMonitorInventoryRun(ctx, monitor, &run, owner, repository)
	completedAt := time.Now()
	run.CompletedAt = &completedAt
	run.SelectedCount = selected
	run.CreatedTaskCount = createdTasks
	run.SkippedCount = skipped
	if errors.Is(processErr, errRepositoryMonitorRepairSessionTaskPending) {
		delay := r.repositoryMonitorRepairSessionWaitDelay(ctx, monitor, &run)
		wakeup := time.Now().Add(delay).UTC().Truncate(time.Millisecond)
		if err := r.deferRepositoryMonitorRepairRun(ctx, &run, repositoryMonitorRunPhaseWaitingForSession, wakeup); err != nil {
			return nil, 0, err
		}
		return &run, delay, nil
	}
	if processErr != nil && errors.Is(processErr, errRepositoryMonitorBranchClaimHandoffPending) {
		delay, deferred, err := r.deferRepositoryMonitorClaimHandoff(ctx, monitor, &run, processErr)
		if err != nil {
			return nil, 0, err
		}
		if deferred {
			return &run, delay, nil
		}
		processErr = r.repositoryMonitorClaimHandoffExpired(ctx, monitor, processErr)
	}
	if processErr != nil {
		failureState := repositoryMonitorRunFailureState(processErr)
		if strings.TrimSpace(run.CommandEventID) == "" && repositoryMonitorFailedCommandRunRetryable("["+failureState+"]") {
			events, _, listErr := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, RunID: run.ID, EventType: repositoryMonitorRunFailurePermanent, Limit: repositoryMonitorCommandMaxRetries})
			if listErr != nil {
				return nil, 0, listErr
			}
			if len(events) < repositoryMonitorCommandMaxRetries {
				retryDelay := repositoryMonitorCommandRetryDelay
				if ghErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](processErr); ok && ghErr.RetryAfter > retryDelay {
					retryDelay = ghErr.RetryAfter
				}
				run.Phase = repositoryMonitorRunPhaseQueued
				run.StartedAt = time.Now().Add(retryDelay)
				run.CompletedAt = nil
				run.Error = ""
				if err := r.Store.UpdateMonitorRun(ctx, &run); err != nil {
					return nil, 0, err
				}
				if eventErr := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorRunFailurePermanent, repositoryScanConditionMessage(processErr.Error(), "repository monitor run failed; retry scheduled"), map[string]any{stateField: failureState, repositoryMonitorRunAttemptField: attempt}); eventErr != nil {
					return nil, 0, eventErr
				}
				return &run, retryDelay, nil
			}
			failureState = repositoryMonitorRunFailurePermanent
			processErr = fmt.Errorf("retry_attempts_exhausted: %w", processErr)
		}
		if err := r.persistRepositoryMonitorRunFailure(ctx, monitor, &run, failureState, processErr); err != nil {
			return nil, 0, err
		}
		return &run, 0, nil
	}

	run.Phase = repositoryMonitorRunPhaseSucceeded
	run.Error = ""
	if err := r.Store.UpdateMonitorRun(ctx, &run); err != nil {
		return nil, 0, err
	}
	if err := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", "run_succeeded", "Repository monitor run completed", map[string]any{
		"selected":     selected,
		"createdTasks": createdTasks,
		"skipped":      skipped,
	}); err != nil {
		return nil, 0, err
	}
	return &run, 0, nil
}

func (r *RepositoryMonitorReconciler) persistRepositoryMonitorRunFailure(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, failureState string, cause error) error {
	run.Phase = repositoryMonitorRunPhaseFailed
	run.Error = fmt.Sprintf("[%s] %s", failureState, cause.Error())
	logRepositoryMonitorRunFailure(ctx, monitor.Name, run.ID, failureState, cause)
	if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
		return err
	}
	metrics.RecordRepositoryMonitorBlock(failureState)
	return r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorRunFailurePermanent, repositoryScanConditionMessage(cause.Error(), "repository monitor run failed"), map[string]any{stateField: failureState, repositoryMonitorRunAttemptField: repositoryMonitorRunAttempt(run)})
}

func (r *RepositoryMonitorReconciler) failStaleRunningMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (*store.MonitorRun, time.Duration, error) {
	epoch, holdsEpoch := r.ControllerEpochManager.Current()
	runs, _, err := r.Store.ListMonitorRuns(ctx, store.MonitorRunFilter{
		Namespace:   monitor.Namespace,
		MonitorName: monitor.Name,
		Phase:       repositoryMonitorRunPhaseRunning,
		Limit:       1,
	})
	if err != nil || len(runs) == 0 {
		return nil, 0, err
	}

	run := runs[0]
	if holdsEpoch && !r.monitorRunActive(repositoryMonitorRunKey(monitor.Namespace, monitor.Name, run.ID)) {
		runError := fmt.Sprintf("%s: no live controller is executing it; reclaimed by controller epoch %d and marked failed", repositoryMonitorInterruptedRunError, epoch.Epoch)
		if err := r.finalizeInterruptedMonitorRun(ctx, monitor, &run, runError, map[string]any{
			eventReasonField:  "interrupted_run",
			"controllerEpoch": epoch.Epoch,
		}); err != nil {
			return nil, 0, err
		}
		return &run, 0, nil
	}

	now := time.Now()
	runningFor := now.Sub(run.StartedAt)
	if runningFor < repositoryMonitorRunningRunTimeout {
		return nil, repositoryMonitorRunningRunTimeout - runningFor, nil
	}

	run.Phase = repositoryMonitorRunPhaseFailed
	run.CompletedAt = &now
	run.Error = fmt.Sprintf("%s%s and was marked failed", repositoryMonitorStaleRunError, repositoryMonitorRunningRunTimeout)
	if err := r.Store.UpdateMonitorRun(ctx, &run); err != nil {
		return nil, 0, err
	}
	if err := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorRunFailurePermanent, run.Error, map[string]any{
		eventReasonField:                 "stale_running_run",
		repositoryMonitorRunTimeoutField: repositoryMonitorRunningRunTimeout.String(),
		repositoryMonitorRunAttemptField: repositoryMonitorRunAttempt(&run),
	}); err != nil {
		run.Error = fmt.Sprintf("%s; additionally failed to record recovery event: %v", run.Error, err)
	}
	return &run, 0, nil
}

func (r *RepositoryMonitorReconciler) recordInterruptedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, runID string, cause error) *store.MonitorRun {
	logger := log.FromContext(ctx).WithName("repositorymonitor")
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), repositoryMonitorInterruptedRunRecordTimeout)
	defer cancel()
	run, err := r.Store.GetMonitorRun(recordCtx, monitor.Namespace, runID)
	if err != nil {
		logger.Error(err, "failed to read interrupted repository monitor run", "run", runID)
		return nil
	}
	if run.Phase != repositoryMonitorRunPhaseRunning || run.MonitorName != monitor.Name {
		return nil
	}
	runError := fmt.Sprintf("%s: %v", repositoryMonitorInterruptedRunError, cause)
	if err := r.finalizeInterruptedMonitorRun(recordCtx, monitor, run, runError, map[string]any{
		eventReasonField: "interrupted_run",
	}); err != nil {
		logger.Error(err, "failed to record interrupted repository monitor run", "run", runID)
		return nil
	}
	return run
}

func (r *RepositoryMonitorReconciler) finalizeInterruptedMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, runError string, details map[string]any) error {
	now := time.Now()
	run.Phase = repositoryMonitorRunPhaseFailed
	run.CompletedAt = &now
	run.Error = runError
	if err := r.Store.UpdateMonitorRun(ctx, run); err != nil {
		return err
	}
	if details == nil {
		details = map[string]any{}
	}
	details[repositoryMonitorRunAttemptField] = repositoryMonitorRunAttempt(run)
	if err := r.createMonitorEvent(ctx, monitor, run.ID, "", 0, "", repositoryMonitorRunFailurePermanent, run.Error, details); err != nil {
		run.Error = fmt.Sprintf("%s; additionally failed to record recovery event: %v", run.Error, err)
	}
	return nil
}

func repositoryMonitorRunErrorNeedsOutcomeVerification(runError string) bool {
	return strings.HasPrefix(runError, repositoryMonitorStaleRunError) || strings.HasPrefix(runError, repositoryMonitorInterruptedRunError)
}

func repositoryMonitorRunKey(namespace, monitorName, runID string) string {
	return namespace + "/" + monitorName + "/" + runID
}

func (r *RepositoryMonitorReconciler) markMonitorRunActive(key string) {
	r.activeRunsMu.Lock()
	defer r.activeRunsMu.Unlock()
	if r.activeRuns == nil {
		r.activeRuns = map[string]struct{}{}
	}
	r.activeRuns[key] = struct{}{}
}

func (r *RepositoryMonitorReconciler) markMonitorRunInactive(key string) {
	r.activeRunsMu.Lock()
	defer r.activeRunsMu.Unlock()
	delete(r.activeRuns, key)
}

func (r *RepositoryMonitorReconciler) monitorRunActive(key string) bool {
	r.activeRunsMu.Lock()
	defer r.activeRunsMu.Unlock()
	_, ok := r.activeRuns[key]
	return ok
}

func repositoryMonitorRunWaitingOnDependency(err error) bool {
	if _, ok := errors.AsType[*repositoryMonitorPendingMutationProjectionError](err); ok {
		return true
	}
	return errors.Is(err, errRepositoryMonitorCIIncomplete) || errors.Is(err, errRepositoryMonitorCommandContextUnavailable) ||
		errors.Is(err, errRepositoryMonitorMutationInFlight) || errors.Is(err, errRepositoryMonitorLookupTransient) ||
		errors.Is(err, errRepositoryMonitorStoppedReviewPending)
}

func repositoryMonitorRunFailureState(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errRepositoryMonitorClaimHandoffExpired) {
		return repositoryMonitorRunFailurePermanent
	}
	if repositoryMonitorRunWaitingOnDependency(err) {
		return repositoryMonitorRunRetryScheduled
	}
	if pubErr, ok := errors.AsType[*publisherservice.ClientError](err); ok {
		if pubErr.Response.Retryable {
			return repositoryMonitorRunRetryScheduled
		}
		return repositoryMonitorRunFailurePermanent
	}
	if publisherservice.TransportCause(err) != nil {
		return repositoryMonitorRunRetryScheduled
	}
	if ghErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); ok {
		if ghErr.StatusCode == http.StatusTooManyRequests || (ghErr.StatusCode == http.StatusForbidden && (ghErr.RateLimited || repositoryMonitorGitHubErrorLooksRateLimited(ghErr.Body))) {
			return repositoryMonitorRunFailureGitHubRateLimited
		}
		if ghErr.StatusCode == http.StatusRequestTimeout {
			return repositoryMonitorRunRetryScheduled
		}
		if ghErr.StatusCode == http.StatusConflict || ghErr.StatusCode == http.StatusUnprocessableEntity {
			return repositoryMonitorRunRetryScheduled
		}
		if ghErr.StatusCode >= 500 {
			return repositoryMonitorRunRetryScheduled
		}
		if ghErr.StatusCode >= 400 && ghErr.StatusCode < 500 {
			return repositoryMonitorRunFailurePermanent
		}
	}
	if errors.Is(err, io.EOF) || apierrors.IsConflict(err) {
		return repositoryMonitorRunRetryScheduled
	}
	lower := strings.ToLower(err.Error())
	if apierrors.IsTooManyRequests(err) || strings.Contains(lower, "insufficient quota") || strings.Contains(lower, "cluster capacity") {
		return "cluster_capacity_blocked"
	}
	if strings.Contains(lower, "llm_rate_limited") || strings.Contains(lower, "llm rate limited") {
		return "llm_rate_limited"
	}
	for _, marker := range []string{repositoryMonitorRunErrorTimeout, "connection refused", "connection reset", "temporarily unavailable", "unexpected eof"} {
		if strings.Contains(lower, marker) {
			return repositoryMonitorRunRetryScheduled
		}
	}
	return repositoryMonitorRunFailurePermanent
}

func (r *RepositoryMonitorReconciler) updateStatusAfterMonitorRun(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun) error {
	if run.Phase == repositoryMonitorRunPhaseWaitingForSession {
		return r.updateStatusAfterMonitorRunWith(ctx, monitor, run, repositoryMonitorReasonRepairSessionTaskPending)
	}
	value, _ := r.repairRunDeferred.LoadAndDelete(run.ID)
	reason, _ := value.(string)
	if run.Phase != repositoryMonitorRunPhaseQueued || run.CompletedAt != nil {
		reason = ""
	}
	err := r.updateStatusAfterMonitorRunWith(ctx, monitor, run, reason)
	if err != nil && reason != "" {
		r.repairRunDeferred.Store(run.ID, reason)
	}
	return err
}

func (r *RepositoryMonitorReconciler) updateStatusAfterMonitorRunWith(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, run *store.MonitorRun, deferredReason string) error {
	counts, err := r.repositoryMonitorStatusCounts(ctx, monitor)
	if err != nil {
		return err
	}
	return r.updateStatusWithRetry(ctx, monitor, func(m *corev1alpha1.RepositoryMonitor) {
		m.Status.LastRunID = run.ID
		if run.CompletedAt != nil {
			completedAt := metav1.NewTime(*run.CompletedAt)
			m.Status.LastRunTime = &completedAt
			if run.Phase == repositoryMonitorRunPhaseSucceeded {
				successAt := completedAt
				m.Status.LastSuccessfulRunTime = &successAt
			}
		}
		m.Status.OpenPullRequests = counts.openPullRequests
		m.Status.PendingReviews = counts.pendingReviews
		m.Status.BlockedItems = counts.blockedItems
		m.Status.OpenIssues = counts.openIssues
		m.Status.PendingIssueActions = counts.pendingIssueActions
		m.Status.BlockedIssues = counts.blockedIssues
		m.Status.ActiveRepairs = counts.activeRepairs
		m.Status.MergeReadyItems = counts.mergeReadyItems
		m.Status.ObservedGeneration = m.Generation

		_, scheduleErr := ParseRepositoryMonitorSchedule(m)
		if phase, reason, message := repositoryMonitorScheduleProblem(repositoryMonitorSuspended(m), scheduleErr); reason != "" {
			setRepositoryMonitorNotReadyCondition(m, phase, reason, message)
			return
		}

		condition := metav1.Condition{
			Type:               conditionReasonReady,
			LastTransitionTime: metav1.Now(),
			ObservedGeneration: m.Generation,
		}
		if deferredReason != "" {
			m.Status.Phase = repositoryMonitorPhaseReady
			condition.Status = metav1.ConditionTrue
			condition.Reason = deferredReason
			condition.Message = "Repair is waiting for the implementation branch claim to be released"
			if deferredReason == repositoryMonitorReasonRepairSessionTaskPending {
				condition.Message = "Repair is waiting for a Task referencing its Session to finish"
			}
		} else if run.Phase == repositoryMonitorRunPhaseFailed {
			m.Status.Phase = repositoryMonitorPhaseError
			condition.Status = metav1.ConditionFalse
			condition.Reason = repositoryMonitorReasonRunFailed
			condition.Message = repositoryScanConditionMessage(run.Error, "repository monitor run failed")
		} else {
			m.Status.Phase = repositoryMonitorPhaseReady
			condition.Status = metav1.ConditionTrue
			condition.Reason = "RunSucceeded"
			condition.Message = "Repository monitor run completed"
		}
		meta.SetStatusCondition(&m.Status.Conditions, condition)
	})
}

type repositoryMonitorStatusCounts struct {
	openPullRequests    int32
	pendingReviews      int32
	blockedItems        int32
	activeRepairs       int32
	mergeReadyItems     int32
	openIssues          int32
	pendingIssueActions int32
	blockedIssues       int32
}

func (r *RepositoryMonitorReconciler) repositoryMonitorStatusCounts(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (repositoryMonitorStatusCounts, error) {
	prItems, err := r.listRepositoryMonitorOpenItemsByKind(ctx, monitor, repositoryMonitorPullRequestKind)
	if err != nil {
		return repositoryMonitorStatusCounts{}, err
	}
	issueItems, err := r.listRepositoryMonitorOpenItemsByKind(ctx, monitor, repositoryMonitorIssueKind)
	if err != nil {
		return repositoryMonitorStatusCounts{}, err
	}
	var counts repositoryMonitorStatusCounts
	for _, item := range prItems {
		if item.State != repositoryMonitorItemStateOpen {
			continue
		}
		counts.openPullRequests++
		if item.AutomergeState == repositoryMonitorAutomergeStateMergeReady {
			counts.mergeReadyItems++
		}
		if item.RepairState == repositoryMonitorRepairPhaseQueued {
			counts.activeRepairs++
		}
		switch item.LastVerdict {
		case repositoryMonitorRunPhaseQueued:
			counts.pendingReviews++
		default:
			if repositoryMonitorItemVerdictBlocked(item.LastVerdict) {
				counts.blockedItems++
			}
		}
	}
	for _, item := range issueItems {
		if item.State != repositoryMonitorItemStateOpen {
			continue
		}
		counts.openIssues++
		switch item.WorkflowPhase {
		case "triage_queued", "research_queued", "plan_queued", "implementation_queued", "mutation_queued":
			counts.pendingIssueActions++
		case repositoryMonitorIssuePhaseBlocked, repositoryMonitorIssuePhasePaused:
			counts.blockedIssues++
		default:
			if repositoryMonitorItemVerdictBlocked(item.LastVerdict) {
				counts.blockedIssues++
			}
		}
	}
	return counts, nil
}

func repositoryMonitorItemVerdictBlocked(verdict string) bool {
	switch strings.TrimSpace(verdict) {
	case repositoryMonitorVerdictSkipped,
		repositoryMonitorReviewVerdictFailed,
		repositoryMonitorReviewVerdictStale,
		repositoryMonitorReviewVerdictNeedsChanges,
		repositoryMonitorReviewVerdictNeedsHuman,
		repositoryMonitorReviewVerdictSecuritySensitive:
		return true
	default:
		return false
	}
}

func errorsIsStoreNotFound(err error) bool {
	return errors.Is(err, store.ErrNotFound)
}

func logRepositoryMonitorRunFailure(ctx context.Context, monitorName, runID, failureState string, processErr error) {
	fields := append([]any{"repositoryMonitor", monitorName, "run", runID, "state", failureState}, repositoryMonitorSafeErrorFields(processErr)...)
	log.FromContext(ctx).WithName("repositorymonitor").Error(nil, "repository monitor run failed", fields...)
}

func repositoryMonitorSafeErrorFields(err error) []any {
	if apiErr, ok := errors.AsType[*repositoryMonitorGitHubAPIError](err); ok {
		return []any{"githubOperation", apiErr.Operation, "githubStatus", apiErr.StatusCode}
	}
	return []any{"errorCategory", repositoryMonitorRunErrorCategory(err)}
}

func repositoryMonitorRunErrorCategory(err error) string {
	switch {
	case errors.Is(err, io.EOF):
		return "eof"
	case errors.Is(err, io.ErrUnexpectedEOF):
		return "unexpected_eof"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return repositoryMonitorRunErrorTimeout
	}
	return "other"
}

func (r *RepositoryMonitorReconciler) updateStatusWithRetry(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, mutate func(*corev1alpha1.RepositoryMonitor)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &corev1alpha1.RepositoryMonitor{}
		if err := r.Get(ctx, client.ObjectKeyFromObject(monitor), current); err != nil {
			return err
		}
		patch := current.DeepCopy()
		mutate(patch)
		if !patch.Spec.Triggers.GitHub.Comments.Enabled || patch.Spec.Triggers.GitHub.Comments.Requesters == nil {
			meta.RemoveStatusCondition(&patch.Status.Conditions, RepositoryMonitorCommentRequestersConditionType)
		}
		if reflect.DeepEqual(current.Status, patch.Status) {
			return nil
		}
		return r.Status().Patch(ctx, patch, client.MergeFromWithOptions(current, client.MergeFromWithOptimisticLock{}))
	})
}

func (r *RepositoryMonitorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.APIReader == nil {
		r.APIReader = mgr.GetAPIReader()
	}
	if err := r.setupRepositoryMonitorValidationWatch(mgr); err != nil {
		return err
	}
	return repositoryMonitorControllerBuilder(mgr).Complete(r)
}

func repositoryMonitorControllerBuilder(mgr ctrl.Manager) *builder.Builder {
	return ctrl.NewControllerManagedBy(mgr).
		For(&corev1alpha1.RepositoryMonitor{}).
		Owns(&corev1alpha1.Task{}, builder.WithPredicates(repositoryMonitorOwnedTaskPredicate())).
		Named("repositorymonitor")
}

func (r *RepositoryMonitorReconciler) setupRepositoryMonitorValidationWatch(mgr ctrl.Manager) error {
	validationCreated := handler.TypedEnqueueRequestsFromMapFunc(repositoryMonitorValidationParentRequests)
	createOnly := builder.WithPredicates(predicate.Funcs{
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	})
	return builder.TypedControllerManagedBy[repositoryMonitorValidationParent](mgr).
		Watches(&corev1alpha1.Task{}, validationCreated, createOnly).
		WatchesMetadata(&corev1.Secret{}, validationCreated, createOnly).
		Named("repositorymonitor-validation-cleanup").
		Complete(reconcile.TypedFunc[repositoryMonitorValidationParent](r.reactivateRepositoryMonitorSupersessionCleanup))
}

func repositoryMonitorValidationParentRequests(_ context.Context, object client.Object) []repositoryMonitorValidationParent {
	annotations := object.GetAnnotations()
	monitor := annotations[labels.AnnotationRepositoryMonitorName]
	parent := metav1.GetControllerOfNoCopy(object)
	if monitor == "" || object.GetLabels()[labels.LabelPurpose] != repositoryMonitorValidationPurpose || parent == nil ||
		parent.Kind != taskResourceKind || parent.APIVersion != corev1alpha1.GroupVersion.String() ||
		string(parent.UID) != annotations[labels.AnnotationParentTaskUID] || parent.Name != annotations[labels.AnnotationParentTaskName] {
		return nil
	}
	return []repositoryMonitorValidationParent{{key: types.NamespacedName{Namespace: object.GetNamespace(), Name: parent.Name}, uid: parent.UID, monitor: monitor}}
}

func repositoryMonitorOwnedTaskPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldTask, okOld := e.ObjectOld.(*corev1alpha1.Task)
			newTask, okNew := e.ObjectNew.(*corev1alpha1.Task)
			return !okOld || !okNew || repositoryMonitorOwnedTaskChanged(oldTask, newTask)
		},
	}
}

func repositoryMonitorOwnedTaskChanged(oldTask, newTask *corev1alpha1.Task) bool {
	return newTask.Status.Phase.IsTerminal() ||
		oldTask.Status.Phase != newTask.Status.Phase ||
		oldTask.Generation != newTask.Generation ||
		!oldTask.DeletionTimestamp.Equal(newTask.DeletionTimestamp) ||
		!maps.Equal(oldTask.Labels, newTask.Labels) ||
		!maps.Equal(oldTask.Annotations, newTask.Annotations)
}
