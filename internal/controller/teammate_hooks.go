package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	storekube "github.com/orka-agents/orka/internal/store/kube"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	"github.com/orka-agents/orka/internal/tools"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateReasonPermissionsInvalid = "PermissionsInvalid"

	teammateWorkspaceResolveKind = "workspace.resolve"
	teammateWorkspacePrepareKind = "workspace.prepare"
)

var teammateEligibilityReasons = map[teammatepolicy.EligibilityReason]string{
	teammatepolicy.EligibilityReasonInUse:               teammateReasonInUse,
	teammatepolicy.EligibilityReasonReferenceNotFound:   teammateReasonReferenceNotFound,
	teammatepolicy.EligibilityReasonTerminating:         teammateReasonReferenceNotFound,
	teammatepolicy.EligibilityReasonIdentityChanged:     teammateReasonResourceReplaced,
	teammatepolicy.EligibilityReasonClaimMismatch:       teammateReasonClaimConflict,
	teammatepolicy.EligibilityReasonTurnOutstanding:     teammateReasonTurnSettling,
	teammatepolicy.EligibilityReasonCharterMismatch:     teammateReasonCharterMismatch,
	teammatepolicy.EligibilityReasonPurviewInvalid:      teammateReasonInvalidPurview,
	teammatepolicy.EligibilityReasonPermissionsInvalid:  teammateReasonPermissionsInvalid,
	teammatepolicy.EligibilityReasonRuntimeIncompatible: teammateReasonRuntimeIncompatible,
	teammatepolicy.EligibilityReasonEvidenceUnavailable: teammateReasonEligibilityUnavailable,
}

type TeammateHookOptions struct {
	Tasks         *TaskReconciler
	Inbox         storagev1.TeammateInboxStore
	Owners        *teammatepolicy.Registry
	ProviderProxy RuntimePoolProviderProxyConfig
	Now           func() time.Time
}

type teammateHooks struct {
	tasks         *TaskReconciler
	reader        client.Reader
	projections   store.OutboxProjectionStore
	snapshots     store.AgentExecutionSnapshotStore
	inbox         storagev1.TeammateInboxStore
	owners        *teammatepolicy.Registry
	eligibility   *teammatepolicy.EligibilityChecker
	providerProxy RuntimePoolProviderProxyConfig
	now           func() time.Time
}

func NewTeammateHooks(options TeammateHookOptions) (TeammateHooks, error) {
	tasks := options.Tasks
	if tasks == nil {
		return TeammateHooks{}, errors.New("teammate hooks require the Task reconciler configuration")
	}
	for _, dependency := range []struct {
		name    string
		missing bool
	}{
		{"an uncached Kubernetes reader", tasks.APIReader == nil},
		{"a Kubernetes client for access reviews", tasks.KubeClient == nil},
		{"the durable control store", tasks.DurableControlStore == nil},
		{"the execution snapshot store", tasks.AgentExecutionSnapshots == nil},
		{"the " + storagev1.TeammateInboxCapability + " store", options.Inbox == nil},
	} {
		if dependency.missing {
			return TeammateHooks{}, fmt.Errorf("teammate hooks require %s", dependency.name)
		}
	}
	hooks := &teammateHooks{
		tasks: tasks, reader: tasks.APIReader, projections: tasks.DurableControlStore, snapshots: tasks.AgentExecutionSnapshots,
		inbox: options.Inbox, owners: options.Owners, providerProxy: options.ProviderProxy, now: options.Now,
		eligibility: &teammatepolicy.EligibilityChecker{
			Reader: tasks.APIReader, ReviewAccess: teammatepolicy.NewEligibilityAccessReview(tasks.KubeClient),
			BuiltInTool: func(name string) bool { return slices.Contains(tools.KnownBuiltInToolNames(), name) },
		},
	}
	if hooks.now == nil {
		hooks.now = time.Now
	}
	return TeammateHooks{
		Eligible: hooks.eligible, RuntimeReady: hooks.runtimeReady,
		TurnSettled: hooks.turnSettled, RecordsRemoved: hooks.recordsRemoved,
	}, nil
}

func (h *teammateHooks) eligible(ctx context.Context, teammate *corev1alpha1.Teammate) error {
	if teammate == nil {
		return teammateBlocked(teammateReasonEligibilityUnavailable, "A persisted Teammate is required")
	}
	if !h.owners.IsEnrolled(teammate.Spec.Owner.Issuer, teammate.Spec.Owner.Subject) {
		return teammateBlocked(teammateReasonOwnerNotEligible, "The owner is not enrolled for Teammates on this installation")
	}
	request, err := h.eligibilityRequest(ctx, teammate)
	if err != nil {
		return teammateInboxBlocked(err)
	}
	if _, err := h.eligibility.Check(ctx, request); err != nil {
		return teammateEligibilityBlocked(err)
	}
	return nil
}

func (h *teammateHooks) eligibilityRequest(
	ctx context.Context, teammate *corev1alpha1.Teammate,
) (teammatepolicy.EligibilityRequest, error) {
	request := teammatepolicy.EligibilityRequest{Stage: teammatepolicy.EligibilityStageAcquire, Teammate: teammate}
	claim, err := h.inspectClaim(ctx, teammate)
	if errors.Is(err, storagev1.ErrNotFound) {
		return request, nil
	}
	if err != nil {
		return request, err
	}
	request.Claim = claim
	switch claim.State {
	case teammateClaimPending, teammateClaimSuspended:
		request.Stage = teammatepolicy.EligibilityStageActivate
	case teammateClaimHeld:
		request.Stage = teammatepolicy.EligibilityStageTurn
	case teammateClaimRetiring:
		return request, teammateBlocked(teammateReasonRetiring, "The Teammate claim is retiring")
	default:
		return request, storagev1.ErrConflict
	}
	if claim.ActiveEntryID == "" {
		return request, nil
	}
	turn, err := h.inbox.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: storagev1.TeammateScope{
			Namespace: teammate.Namespace, UID: string(teammate.UID),
			Issuer: teammate.Spec.Owner.Issuer, Subject: teammate.Spec.Owner.Subject, Generation: claim.Generation,
		},
		Action: teammateTurnActionInspect, EntryID: claim.ActiveEntryID,
	})
	if errors.Is(err, storagev1.ErrNotFound) {
		return request, storagev1.ErrConflict
	}
	if err != nil {
		return request, err
	}
	if turn.EntryID != claim.ActiveEntryID || turn.State == teammateTurnCompleted {
		return request, storagev1.ErrConflict
	}
	turn.Messages = nil
	request.Turn = &turn
	return request, nil
}

func (h *teammateHooks) inspectClaim(ctx context.Context, teammate *corev1alpha1.Teammate) (storagev1.TeammateClaim, error) {
	claim, err := h.inbox.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: teammate.Namespace, UID: string(teammate.UID)},
		Action:        teammateActionInspect,
	})
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if claim.UID != string(teammate.UID) || claim.Generation < 1 || claim.AgentUID == "" || claim.ServiceAccountUID == "" {
		return storagev1.TeammateClaim{}, storagev1.ErrConflict
	}
	return claim, nil
}

func teammateInboxBlocked(err error) error {
	reason, message, retryAfter, unclassified := classifyTeammateError(err)
	if unclassified != nil {
		return teammateBlockedBy(err, teammateReasonStoreUnavailable, "The private inbox could not be read")
	}
	return &TeammateBlockedError{Reason: reason, Message: message, RetryAfter: retryAfter, Cause: teammateReadFailure(err, reason)}
}

func teammateEligibilityBlocked(err error) error {
	failure, ok := errors.AsType[*teammatepolicy.EligibilityError](err)
	if !ok {
		return teammateBlockedBy(err, teammateReasonEligibilityUnavailable, "Teammate eligibility could not be verified")
	}
	reason, known := teammateEligibilityReasons[failure.Reason]
	if !known {
		reason = teammateReasonEligibilityUnavailable
	}
	blocked := &TeammateBlockedError{Reason: reason, Message: failure.Message, Cause: errors.Unwrap(failure)}
	if failure.Retryable() {
		blocked.RetryAfter = teammatePollInterval
	}
	return blocked
}

func (h *teammateHooks) runtimeReady(ctx context.Context, teammate *corev1alpha1.Teammate, agent *corev1alpha1.Agent) error {
	if teammate == nil || agent == nil || agent.Namespace != teammate.Namespace ||
		agent.Name != strings.TrimSpace(teammate.Spec.AgentRef.Name) {
		return teammateBlocked(teammateReasonRuntimeUnavailable, "The resolved Agent does not match the Teammate")
	}
	request := teammatepolicy.RuntimeRequest{Agent: agent, WorkspaceFiles: teammate.Spec.Purview.TurnWorkspace != nil}
	if runtime := agent.Spec.Runtime; runtime != nil && runtime.RuntimeRef != nil {
		request.Runtime = &corev1alpha1.AgentRuntime{}
		if err := h.resolve(ctx, "AgentRuntime", teammate.Namespace, runtime.RuntimeRef.Name, request.Runtime); err != nil {
			return err
		}
	}
	for _, name := range teammate.Spec.Purview.Tools {
		tool := &corev1alpha1.Tool{}
		if err := h.resolve(ctx, "Tool", teammate.Namespace, name, tool); err != nil {
			return err
		}
		request.Tools = append(request.Tools, *tool)
	}
	policy, err := teammatepolicy.CheckRuntime(request)
	if err != nil {
		reason := teammateReasonRuntimeIncompatible
		if failure, ok := errors.AsType[*teammatepolicy.RuntimeError](err); ok && failure.Reason == teammatepolicy.RuntimeReasonNotReady {
			reason = teammateReasonRuntimeUnavailable
		}
		return teammateBlocked(reason, err.Error())
	}
	if !policy.External {
		if err := h.builtInRuntimeAvailable(agent); err != nil {
			return err
		}
	}
	return h.runtimePlannable(ctx, teammate, agent, policy)
}

func (h *teammateHooks) resolve(ctx context.Context, kind, namespace, name string, object client.Object) error {
	name = strings.TrimSpace(name)
	missing := teammateBlocked(teammateReasonReferenceNotFound, fmt.Sprintf("%s %q was not found", kind, name))
	if name == "" {
		return missing
	}
	if err := h.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, object); err != nil {
		if apierrors.IsNotFound(err) {
			return missing
		}
		return teammateBlockedBy(err, teammateReasonRuntimeUnavailable, fmt.Sprintf("%s %q could not be read", kind, name))
	}
	return nil
}

func (h *teammateHooks) builtInRuntimeAvailable(agent *corev1alpha1.Agent) error {
	kind := agent.Spec.Runtime.Type
	if kind != corev1alpha1.AgentRuntimeClaude {
		return teammateBlocked(teammateReasonRuntimeIncompatible, "The built-in runtime does not support dedicated Teammate pools")
	}
	if err := checkRuntimeTypeServedByProviderProxy(h.tasks.ACPProviderProxyEntraIdentity, agent.Name, kind); err != nil {
		return teammateBlocked(teammateReasonRuntimeIncompatible, err.Error())
	}
	image, err := configuredACPRuntimeImage(string(kind), h.tasks.ACPRuntimeImages)
	if err != nil || !ACPRuntimeImageAvailable(image) || h.providerProxy.Validate() != nil {
		return teammateBlocked(teammateReasonRuntimeUnavailable, fmt.Sprintf("This installation does not offer the %q runtime", kind))
	}
	return nil
}

func (h *teammateHooks) runtimePlannable(
	ctx context.Context, teammate *corev1alpha1.Teammate, agent *corev1alpha1.Agent, policy teammatepolicy.RuntimePolicy,
) error {
	plan := h.tasks.planAgentExecution(ctx, &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: teammate.Namespace,
			Annotations: map[string]string{
				labels.AnnotationAgentReadOnly:                 booleanTrueValue,
				labels.AnnotationDisableCoordinationToolInject: booleanTrueValue,
			},
		},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent, AgentRef: &corev1alpha1.AgentReference{Name: agent.Name},
			Prompt: TeammateTurnPrompt, AgentRuntime: policy.TaskRuntime(),
		},
	}, agent)
	if plan.transientError != nil {
		return teammateBlockedBy(plan.transientError, teammateReasonRuntimeUnavailable, "The Agent runtime could not be read")
	}
	if plan.path != agentExecutionPathACP && plan.path != agentExecutionPathExternal {
		return teammateBlocked(teammateReasonRuntimeIncompatible, plan.rejectionReason)
	}
	return nil
}

func (h *teammateHooks) turnSettled(
	ctx context.Context, teammate *corev1alpha1.Teammate, turn storagev1.TeammateTurn, task *corev1alpha1.Task,
) (bool, error) {
	if teammate == nil || turn.TaskUID == "" || turn.TaskName == "" {
		return false, nil
	}
	live, err := h.liveTurnTask(ctx, teammate.Namespace, turn)
	if err != nil {
		return false, err
	}
	if live != nil {
		if task == nil {
			return false, teammateBlocked(teammateReasonTaskConflict,
				"The turn Task no longer has verified provenance; delete that Task so its execution can be settled")
		}
		if !teammateTaskSettled(live) {
			return false, nil
		}
	}
	records, err := h.executionRecords(ctx, teammate.Namespace)
	if err != nil {
		return false, err
	}
	attempts := records.attemptsOf(turn.TaskUID)
	for i := range attempts {
		if !teammateAttemptSettled(&attempts[i], live != nil) {
			return false, nil
		}
	}
	if live != nil {
		projected, err := h.turnProjected(ctx, live, turn, attempts)
		if err != nil || !projected {
			return false, err
		}
	}
	return !records.outstanding(turn.TaskUID, attempts, live, h.now()), nil
}

func (h *teammateHooks) liveTurnTask(ctx context.Context, namespace string, turn storagev1.TeammateTurn) (*corev1alpha1.Task, error) {
	live := &corev1alpha1.Task{}
	if err := h.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: turn.TaskName}, live); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read turn Task: %w", err)
	}
	if string(live.UID) != turn.TaskUID {
		return nil, nil
	}
	return live, nil
}

func teammateTaskSettled(task *corev1alpha1.Task) bool {
	if !task.Status.Phase.IsTerminal() || acpTaskHasUnvalidatedSourceIdentity(task) || acpTaskControlUID(task) != task.UID {
		return false
	}
	if execution := task.Status.Execution; execution != nil && !taskExecutionStateTerminal(execution.State) {
		return false
	}
	return taskScopedRuntimeSessionCleanupComplete(task)
}

func teammateAttemptSettled(attempt *corev1alpha1.PromptAttempt, taskPresent bool) bool {
	execution := store.PromptExecutionState(attempt.Status.ExecutionState)
	if !store.IsTerminalPromptExecutionState(execution) ||
		!store.IsTerminalPromptDeliveryState(store.PromptDeliveryState(attempt.Status.DeliveryState)) {
		return false
	}
	return taskPresent || execution != store.PromptExecutionOutcomeUnknown || attempt.Status.SessionUID == ""
}

func (h *teammateHooks) turnProjected(
	ctx context.Context, task *corev1alpha1.Task, turn storagev1.TeammateTurn, attempts []corev1alpha1.PromptAttempt,
) (bool, error) {
	recorded := func(id string) bool {
		return slices.ContainsFunc(attempts, func(attempt corev1alpha1.PromptAttempt) bool { return attempt.Spec.ID == id })
	}
	if turn.AttemptID != "" && !recorded(turn.AttemptID) {
		return false, nil
	}
	execution := task.Status.Execution
	if execution == nil || execution.Attempt < 1 || execution.PromptID == "" {
		return true, nil
	}
	attemptID, err := promptAttemptIDFromTaskUID(task, task.UID)
	if err != nil {
		return false, fmt.Errorf("identify turn prompt attempt: %w", err)
	}
	if !recorded(attemptID) {
		return false, nil
	}
	projection, err := h.projections.GetOutboxProjection(
		ctx, standaloneTaskTerminalProjectionIDForUID(task.Namespace, task.UID, execution.Attempt),
	)
	if errors.Is(err, store.ErrNotFound) {
		return acpTaskRequiresAuthoritativeAttemptDiscovery(task), nil
	}
	if err != nil {
		return false, fmt.Errorf("read turn terminal projection: %w", err)
	}
	return projection.State == store.OutboxProjectionDelivered, nil
}

type teammateExecutionRecords struct {
	attempts     corev1alpha1.PromptAttemptList
	publications corev1alpha1.PublicationList
	effects      corev1alpha1.ExternalEffectList
	pools        corev1alpha1.RuntimePoolList
}

func (h *teammateHooks) executionRecords(ctx context.Context, namespace string) (*teammateExecutionRecords, error) {
	records := &teammateExecutionRecords{}
	for _, list := range []client.ObjectList{&records.attempts, &records.publications, &records.effects, &records.pools} {
		if err := h.list(ctx, namespace, list); err != nil {
			return nil, err
		}
	}
	return records, nil
}

func (h *teammateHooks) list(ctx context.Context, namespace string, list client.ObjectList) error {
	if err := h.reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return fmt.Errorf("list Teammate execution evidence: %w", err)
	}
	if list.GetContinue() != "" {
		return errors.New("list of Teammate execution evidence is incomplete")
	}
	return nil
}

func (r *teammateExecutionRecords) attemptsOf(taskUID string) []corev1alpha1.PromptAttempt {
	var attempts []corev1alpha1.PromptAttempt
	for i := range r.attempts.Items {
		if r.attempts.Items[i].Spec.TaskUID == taskUID {
			attempts = append(attempts, r.attempts.Items[i])
		}
	}
	return attempts
}

func (r *teammateExecutionRecords) outstanding(
	taskUID string, attempts []corev1alpha1.PromptAttempt, task *corev1alpha1.Task, now time.Time,
) bool {
	related := map[string]struct{}{taskUID: {}}
	for i := range attempts {
		if sessionUID := attempts[i].Status.SessionUID; sessionUID != "" {
			related[sessionUID] = struct{}{}
		}
	}
	if task != nil && task.Status.Execution != nil {
		related[publicationIDForTaskUID(task, types.UID(taskUID))] = struct{}{}
		if sessionUID := task.Status.Execution.RuntimeSessionUID; sessionUID != "" {
			related[sessionUID] = struct{}{}
		}
	}
	for i := range r.publications.Items {
		publication := &r.publications.Items[i]
		if publication.Spec.TaskUID != taskUID {
			continue
		}
		if !teammatePublicationSettled(publication) {
			return true
		}
		related[publication.Spec.ID] = struct{}{}
	}
	for i := range r.effects.Items {
		effect := &r.effects.Items[i]
		if !teammateEffectSettled(effect) && storekube.ExternalEffectReferencesTask(effect, taskUID, related) {
			return true
		}
	}
	return r.reserved(now, func(reservation *corev1alpha1.RuntimePoolCapacityReservationStatus) bool {
		return reservation.TaskUID == taskUID
	})
}

func (r *teammateExecutionRecords) reserved(
	now time.Time, matches func(*corev1alpha1.RuntimePoolCapacityReservationStatus) bool,
) bool {
	for i := range r.pools.Items {
		reservations := r.pools.Items[i].Status.Capacity.Reservations
		for j := range reservations {
			if reservations[j].ExpiresAt.After(now) && matches(&reservations[j]) {
				return true
			}
		}
	}
	return false
}

func teammatePublicationSettled(publication *corev1alpha1.Publication) bool {
	return store.IsTerminalPublicationState(store.PublicationState(publication.Status.State))
}

func teammateEffectSettled(effect *corev1alpha1.ExternalEffect) bool {
	return store.ExternalEffectState(effect.Status.State).IsTerminal()
}

func (h *teammateHooks) recordsRemoved(ctx context.Context, teammate *corev1alpha1.Teammate) (bool, error) {
	if teammate == nil || teammate.UID == "" {
		return false, nil
	}
	claim, err := h.inspectClaim(ctx, teammate)
	if errors.Is(err, storagev1.ErrNotFound) {
		return false, storagev1.ErrConflict
	}
	if err != nil {
		return false, err
	}
	if claim.State != teammateClaimRetiring || claim.ActiveEntryID != "" {
		return false, nil
	}
	accounted, remaining, err := h.unrelatedTasks(ctx, teammate, claim)
	if err != nil || remaining {
		return false, err
	}
	records, err := h.executionRecords(ctx, teammate.Namespace)
	if err != nil {
		return false, err
	}
	if err := h.accountOrphanedAttempts(ctx, teammate, claim, records, accounted); err != nil {
		return false, err
	}
	return !records.unaccounted(teammate, accounted, h.now()), nil
}

func (h *teammateHooks) unrelatedTasks(
	ctx context.Context, teammate *corev1alpha1.Teammate, claim storagev1.TeammateClaim,
) (map[string]struct{}, bool, error) {
	tasks := &corev1alpha1.TaskList{}
	if err := h.list(ctx, teammate.Namespace, tasks); err != nil {
		return nil, false, err
	}
	unrelated := make(map[string]struct{}, len(tasks.Items))
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if slices.ContainsFunc(task.OwnerReferences, func(owner metav1.OwnerReference) bool { return owner.UID == teammate.UID }) {
			return nil, true, nil
		}
		if teammateDetachedTask(task, claim.AgentUID) && !predatesTeammate(task.CreationTimestamp, teammate) {
			return nil, false, teammateBlocked(teammateReasonRetiring,
				fmt.Sprintf("Task %q ran a turn but lost its owner reference; delete it to finish retirement", task.Name))
		}
		unrelated[string(task.UID)] = struct{}{}
	}
	return unrelated, false, nil
}

func teammateDetachedTask(task *corev1alpha1.Task, agentUID string) bool {
	if task.Annotations[TeammateEntryAnnotation] == "" {
		return false
	}
	binding := task.Status.AgentExecutionBinding
	return binding != nil && binding.Agent != nil && string(binding.Agent.UID) == agentUID
}

func predatesTeammate(created metav1.Time, teammate *corev1alpha1.Teammate) bool {
	return !created.IsZero() && created.Before(&teammate.CreationTimestamp)
}

func (h *teammateHooks) accountOrphanedAttempts(
	ctx context.Context, teammate *corev1alpha1.Teammate, claim storagev1.TeammateClaim,
	records *teammateExecutionRecords, accounted map[string]struct{},
) error {
	for i := range records.attempts.Items {
		attempt := &records.attempts.Items[i]
		if _, known := accounted[attempt.Spec.TaskUID]; known {
			continue
		}
		if !predatesTeammate(attempt.CreationTimestamp, teammate) {
			agentUID, err := h.attemptAgentUID(ctx, attempt)
			if err != nil {
				return err
			}
			switch agentUID {
			case "":
				return teammateBlocked(teammateReasonRetiring, fmt.Sprintf(
					"PromptAttempt %q has no Task and cannot be attributed; an administrator must resolve it", attempt.Name))
			case claim.AgentUID:
				return teammateBlocked(teammateReasonRetiring, fmt.Sprintf(
					"PromptAttempt %q remains from a turn Task that was removed without cleanup; an administrator must resolve it", attempt.Name))
			}
		}
		accounted[attempt.Spec.TaskUID] = struct{}{}
	}
	return nil
}

func (h *teammateHooks) attemptAgentUID(ctx context.Context, attempt *corev1alpha1.PromptAttempt) (string, error) {
	key := store.AgentExecutionSnapshotKey{TaskUID: attempt.Spec.TaskUID, Digest: attempt.Spec.SnapshotDigest}
	if key.Validate() != nil {
		return "", nil
	}
	snapshot, err := h.snapshots.GetAgentExecutionSnapshot(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read execution snapshot of an orphaned prompt attempt: %w", err)
	}
	if snapshot == nil || snapshot.TaskUID != key.TaskUID ||
		store.CanonicalAgentExecutionSnapshotDigest(snapshot.Body) != key.Digest {
		return "", nil
	}
	body, err := decodeAgentExecutionSnapshot(snapshot.Body)
	if err != nil {
		return "", nil
	}
	return body.Agent.UID, nil
}

func (r *teammateExecutionRecords) unaccounted(
	teammate *corev1alpha1.Teammate, accounted map[string]struct{}, now time.Time,
) bool {
	unknown := func(taskUID string, created metav1.Time) bool {
		_, known := accounted[taskUID]
		return taskUID != "" && !known && !predatesTeammate(created, teammate)
	}
	for i := range r.publications.Items {
		publication := &r.publications.Items[i]
		if !teammatePublicationSettled(publication) && unknown(publication.Spec.TaskUID, publication.CreationTimestamp) {
			return true
		}
	}
	for i := range r.effects.Items {
		effect := &r.effects.Items[i]
		if !teammateEffectSettled(effect) && unknown(teammateEffectTaskUID(effect), effect.CreationTimestamp) {
			return true
		}
	}
	return r.reserved(now, func(reservation *corev1alpha1.RuntimePoolCapacityReservationStatus) bool {
		return unknown(reservation.TaskUID, reservation.ReservedAt)
	})
}

func teammateEffectTaskUID(effect *corev1alpha1.ExternalEffect) string {
	if effect.Spec.ApprovalTaskUID != "" {
		return effect.Spec.ApprovalTaskUID
	}
	if taskUID := effect.Labels[corev1alpha1.ControlRecordTaskUIDLabel]; taskUID != "" {
		return taskUID
	}
	switch effect.Spec.Kind {
	case teammateWorkspaceResolveKind, teammateWorkspacePrepareKind, agentRuntimeExposureKind:
		return effect.Spec.AggregateID
	}
	return ""
}
