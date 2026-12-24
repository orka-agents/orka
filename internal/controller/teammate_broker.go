package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/store"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateBrokerToolName            = "teammate_read"
	teammateBrokerTaskLabel           = "orka.ai/teammate"
	teammateBrokerEntryAnnotation     = "orka.ai/teammate-entry"
	teammateBrokerDedicatedAnnotation = "orka.ai/teammate-only"
	teammateBrokerOwnerKind           = "Teammate"
	teammateBrokerClaimHeld           = "Held"
	teammateBrokerTurnRunning         = "Running"
	teammateBrokerActionInspect       = "inspect"
)

var (
	errTeammateBrokerDenied      = errors.New("teammate call is not authorized")
	errTeammateBrokerUnavailable = errors.New("teammate authority could not be checked")
	errTeammateBrokerArguments   = errors.New("teammate_read arguments are invalid")
	errTeammateBrokerNotFound    = errors.New("teammate record was not found")
	errTeammateBrokerTool        = errors.New("teammate tool execution failed")
)

type TeammateBrokerInbox interface {
	ReconcileTeammateClaim(context.Context, storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error)
	AdvanceTeammateTurn(context.Context, storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error)
}

type TeammateBrokerMonitorReader interface {
	GetRepositoryMonitor(ctx context.Context, namespace, name string) (*storagev1.RepositoryMonitorRecord, error)
	ListMonitorItems(ctx context.Context, filter storagev1.MonitorItemFilter) ([]storagev1.MonitorItem, string, error)
	ListMonitorEvents(ctx context.Context, filter storagev1.MonitorEventFilter) ([]storagev1.MonitorEvent, string, error)
	ListWorkActions(ctx context.Context, filter storagev1.WorkActionFilter) ([]storagev1.WorkAction, string, error)
}

type TeammateBrokerAccount struct {
	Namespace string
	Name      string
	UID       string
}

type TeammateBrokerAccessReviewer interface {
	ReviewTeammateBrokerAccess(context.Context, TeammateBrokerAccount, authorizationv1.ResourceAttributes) (bool, error)
}

type KubernetesTeammateBrokerAccessReviewer struct {
	Client kubernetes.Interface
}

func (r KubernetesTeammateBrokerAccessReviewer) ReviewTeammateBrokerAccess(
	ctx context.Context,
	account TeammateBrokerAccount,
	attributes authorizationv1.ResourceAttributes,
) (bool, error) {
	if r.Client == nil || account.Namespace == "" || account.Name == "" || account.UID == "" {
		return false, errTeammateBrokerUnavailable
	}
	review, err := r.Client.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authorizationv1.SubjectAccessReview{
		Spec: authorizationv1.SubjectAccessReviewSpec{
			User: "system:serviceaccount:" + account.Namespace + ":" + account.Name,
			UID:  account.UID,
			Groups: []string{
				"system:serviceaccounts", "system:serviceaccounts:" + account.Namespace, "system:authenticated",
			},
			ResourceAttributes: &attributes,
		},
	}, metav1.CreateOptions{})
	if err != nil || review == nil {
		return false, errTeammateBrokerUnavailable
	}
	return review.Status.Allowed && !review.Status.Denied && review.Status.EvaluationError == "", nil
}

type TeammateBroker struct {
	Reader   client.Reader
	Inbox    TeammateBrokerInbox
	Monitors TeammateBrokerMonitorReader
	Access   TeammateBrokerAccessReviewer
}

type teammateBrokerAuthority struct {
	teammate *corev1alpha1.Teammate
	agent    *corev1alpha1.Agent
	account  TeammateBrokerAccount
	claim    storagev1.TeammateClaim
	turn     storagev1.TeammateTurn
	scope    storagev1.TeammateScope
}

func (a teammateBrokerAuthority) unchanged(current teammateBrokerAuthority) bool {
	return a.teammate.UID == current.teammate.UID && a.teammate.Generation == current.teammate.Generation &&
		a.agent.UID == current.agent.UID && a.agent.Generation == current.agent.Generation &&
		a.account == current.account && a.claim.Generation == current.claim.Generation &&
		a.claim.StopGeneration == current.claim.StopGeneration && a.claim.Epoch == current.claim.Epoch &&
		a.turn.EntryID == current.turn.EntryID && a.turn.ClaimGeneration == current.turn.ClaimGeneration
}

func teammateBrokerReadError(err error) error {
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err), errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrValidation):
		return errTeammateBrokerDenied
	default:
		return errTeammateBrokerUnavailable
	}
}

func teammateBrokerCallError(err error) error {
	if err == nil {
		return nil
	}
	for _, known := range []error{
		errTeammateBrokerDenied, errTeammateBrokerUnavailable, errTeammateBrokerArguments,
		errTeammateBrokerNotFound, errTeammateBrokerTool,
	} {
		if errors.Is(err, known) {
			return known
		}
	}
	if errors.Is(err, errACPMCPAuthorityUnavailable) {
		return errTeammateBrokerUnavailable
	}
	return errTeammateBrokerDenied
}

func isTeammateBrokerOwner(owner metav1.OwnerReference) bool {
	version, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil && version.Group == corev1alpha1.GroupVersion.Group && owner.Kind == teammateBrokerOwnerKind
}

func claimsTeammateBrokerTurn(task *corev1alpha1.Task) bool {
	if task == nil {
		return false
	}
	_, labelled := task.Labels[teammateBrokerTaskLabel]
	_, annotated := task.Annotations[teammateBrokerEntryAnnotation]
	return labelled || annotated || slices.ContainsFunc(task.OwnerReferences, isTeammateBrokerOwner)
}

func isTeammateBrokerDedicated(object metav1.Object) bool {
	return object.GetAnnotations()[teammateBrokerDedicatedAnnotation] == booleanTrueValue
}

func loadTeammateBrokerTurn(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
) (*corev1alpha1.Teammate, string, error) {
	if reader == nil {
		return nil, "", errTeammateBrokerUnavailable
	}
	if task == nil || task.UID == "" || task.DeletionTimestamp != nil || task.Spec.Transaction != nil ||
		task.Spec.SessionRef != nil || task.Spec.AgentRef == nil || labels.ParentTaskName(task.Labels, task.Annotations) != "" {
		return nil, "", errTeammateBrokerDenied
	}
	name, entryID := task.Labels[teammateBrokerTaskLabel], task.Annotations[teammateBrokerEntryAnnotation]
	owner := metav1.GetControllerOf(task)
	if name == "" || strings.TrimSpace(entryID) == "" || owner == nil || !isTeammateBrokerOwner(*owner) ||
		owner.Name == "" || labels.SelectorValue(owner.Name) != name || owner.UID == "" {
		return nil, "", errTeammateBrokerDenied
	}
	teammate := &corev1alpha1.Teammate{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: owner.Name}, teammate); err != nil {
		return nil, "", teammateBrokerReadError(err)
	}
	if teammate.UID != owner.UID || teammate.DeletionTimestamp != nil ||
		teammate.Spec.Owner.Issuer == "" || teammate.Spec.Owner.Subject == "" ||
		teammate.Spec.AgentRef.Name == "" || teammate.Spec.ServiceAccountName == "" ||
		task.Spec.AgentRef.Name != teammate.Spec.AgentRef.Name ||
		(task.Spec.AgentRef.Namespace != "" && task.Spec.AgentRef.Namespace != task.Namespace) {
		return nil, "", errTeammateBrokerDenied
	}
	return teammate, entryID, nil
}

//nolint:gocyclo // Every live authority check stays in one fail-closed pass.
func (t *TeammateBroker) authorize(
	ctx context.Context,
	request harnessv2.MCPBrokerCallRequest,
	credentials ACPMCPBrokerCredentials,
) (teammateBrokerAuthority, error) {
	if t == nil || t.Reader == nil || t.Inbox == nil {
		return teammateBrokerAuthority{}, errTeammateBrokerUnavailable
	}
	authenticated := credentials.Task
	if authenticated.UID == "" || authenticated.AgentUID == "" || authenticated.Namespace != request.Namespace ||
		authenticated.UID != string(request.Metadata.TaskUID) {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	task := &corev1alpha1.Task{}
	if err := t.Reader.Get(ctx, client.ObjectKey{Namespace: authenticated.Namespace, Name: authenticated.Name}, task); err != nil {
		return teammateBrokerAuthority{}, teammateBrokerReadError(err)
	}
	if string(task.UID) != authenticated.UID {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	teammate, entryID, err := loadTeammateBrokerTurn(ctx, t.Reader, task)
	if err != nil {
		return teammateBrokerAuthority{}, err
	}
	agent := &corev1alpha1.Agent{}
	if err := t.Reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: teammate.Spec.AgentRef.Name}, agent); err != nil {
		return teammateBrokerAuthority{}, teammateBrokerReadError(err)
	}
	account := &corev1.ServiceAccount{}
	if err := t.Reader.Get(ctx, client.ObjectKey{Namespace: task.Namespace, Name: teammate.Spec.ServiceAccountName}, account); err != nil {
		return teammateBrokerAuthority{}, teammateBrokerReadError(err)
	}
	if string(agent.UID) != authenticated.AgentUID || agent.DeletionTimestamp != nil || !isTeammateBrokerDedicated(agent) ||
		account.UID == "" || account.DeletionTimestamp != nil || !isTeammateBrokerDedicated(account) ||
		account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken ||
		validateTeammateBrokerAgent(agent) != nil {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	claim, err := t.Inbox.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: task.Namespace, UID: string(teammate.UID)},
		Action:        teammateBrokerActionInspect,
	})
	if err != nil {
		return teammateBrokerAuthority{}, teammateBrokerReadError(err)
	}
	if !teammatepolicy.ClaimMatchesStatus(&teammate.Status, claim) || claim.State != teammateBrokerClaimHeld || claim.Generation < 1 || claim.UID != string(teammate.UID) ||
		claim.AgentUID != string(agent.UID) || claim.ServiceAccountUID != string(account.UID) || claim.ActiveEntryID != entryID {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	attemptID, err := store.PromptAttemptKey{
		Namespace: request.Namespace, TaskUID: string(request.Metadata.TaskUID),
		Attempt: int64(request.Metadata.TaskAttempt), PromptID: string(request.Metadata.PromptID),
	}.CanonicalID()
	if err != nil {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	scope := storagev1.TeammateScope{
		Namespace: task.Namespace, UID: string(teammate.UID),
		Issuer: teammate.Spec.Owner.Issuer, Subject: teammate.Spec.Owner.Subject,
		Generation: claim.Generation, Fence: credentials.ControllerFence,
	}
	turn, err := t.Inbox.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: teammateBrokerActionInspect, EntryID: entryID,
	})
	if err != nil {
		return teammateBrokerAuthority{}, teammateBrokerReadError(err)
	}
	if turn.State != teammateBrokerTurnRunning || turn.EntryID != entryID || turn.TaskName != task.Name ||
		turn.TaskUID != string(task.UID) || turn.AttemptID != attemptID || turn.ClaimGeneration < 1 ||
		turn.Epoch != claim.Epoch || turn.StopGeneration != claim.StopGeneration || !turn.LeaseUntil.After(time.Now()) {
		return teammateBrokerAuthority{}, errTeammateBrokerDenied
	}
	return teammateBrokerAuthority{
		teammate: teammate, agent: agent, claim: claim, turn: turn, scope: scope,
		account: TeammateBrokerAccount{Namespace: account.Namespace, Name: account.Name, UID: string(account.UID)},
	}, nil
}

func (t *TeammateBroker) authorizeTool(
	ctx context.Context,
	authority teammateBrokerAuthority,
	descriptor harnessv2.MCPToolDescriptor,
) error {
	if descriptor.Effect != harnessv2.MCPToolEffectReadOnly || descriptor.Forward != nil ||
		!teammateBrokerCeilingAllows(authority.agent, descriptor.Name) {
		return errTeammateBrokerDenied
	}
	if descriptor.Name == teammateBrokerToolName {
		if descriptor.Source != harnessv2.MCPToolSourceBrokeredBuiltin {
			return errTeammateBrokerDenied
		}
		return nil
	}
	if descriptor.Source != harnessv2.MCPToolSourceBrokeredCustom ||
		!slices.Contains(authority.teammate.Spec.Purview.Tools, descriptor.Name) {
		return errTeammateBrokerDenied
	}
	return validateTeammateBrokerTool(ctx, t.Reader, authority.teammate.Namespace, descriptor.Name)
}

func requiresTeammateBroker(request harnessv2.MCPBrokerCallRequest, credentials ACPMCPBrokerCredentials) bool {
	return credentials.Task.TeammateTurn || request.Call.ToolName == teammateBrokerToolName ||
		slices.Contains(request.Authorization.ToolPolicy.AllowedToolNames, teammateBrokerToolName)
}

func (b *ACPMCPBroker) serveTeammateCall(
	ctx context.Context,
	outcome *acpMCPBrokerOutcome,
	request harnessv2.MCPBrokerCallRequest,
	descriptor harnessv2.MCPToolDescriptor,
	credentials ACPMCPBrokerCredentials,
) {
	result, err := b.executeTeammateCall(ctx, request, descriptor, credentials)
	err = teammateBrokerCallError(err)
	switch {
	case err == nil:
	case errors.Is(err, errTeammateBrokerArguments):
		result = json.RawMessage(`{"isError":true,"code":"invalid_arguments","error":"The teammate_read arguments are invalid."}`)
	case errors.Is(err, errTeammateBrokerNotFound):
		result = json.RawMessage(`{"isError":true,"code":"not_found","error":"No readable record matches."}`)
	case errors.Is(err, errTeammateBrokerUnavailable):
		outcome.refuse(http.StatusServiceUnavailable, harnessv2.MCPBrokerErrorUnavailable, "MCP broker is unavailable", err)
		return
	case errors.Is(err, errTeammateBrokerTool):
		outcome.refuse(http.StatusBadGateway, harnessv2.MCPBrokerErrorToolExecutionFailed, "MCP tool execution failed", err)
		return
	default:
		outcome.refuse(http.StatusForbidden, harnessv2.MCPBrokerErrorOperationNotAuthorized, "MCP broker operation authorization failed", err)
		return
	}
	response := harnessv2.MCPBrokerCallResponse{
		Protocol: harnessv2.ProtocolVersion, CallID: request.Call.CallID, Result: result, IsError: mcpToolResultIsError(result),
	}
	if response.Validate() != nil {
		outcome.refuse(http.StatusBadGateway, harnessv2.MCPBrokerErrorInvalidToolResult, "MCP tool returned an invalid result", errTeammateBrokerTool)
		return
	}
	outcome.response = &response
	writeACPMCPJSON(outcome, http.StatusOK, response)
}

func (b *ACPMCPBroker) executeTeammateCall(
	ctx context.Context,
	request harnessv2.MCPBrokerCallRequest,
	descriptor harnessv2.MCPToolDescriptor,
	credentials ACPMCPBrokerCredentials,
) (json.RawMessage, error) {
	if !credentials.Task.TeammateTurn || descriptor.Name != request.Call.ToolName ||
		len(request.Authorization.ApprovalPolicy.RequiredTools) > 0 || request.Authorization.ToolPolicy.AllowBash ||
		request.Authorization.NativePermissions != harnessv2.NativePermissionsPreapproved {
		return nil, errTeammateBrokerDenied
	}
	guard, ok := ACPMCPTaskDataGuardFromContext(ctx)
	if b.Teammates == nil || !ok {
		return nil, errTeammateBrokerUnavailable
	}
	if descriptor.Source == harnessv2.MCPToolSourceBrokeredCustom && string(request.Call.Arguments) != "{}" {
		var inputFields map[string]json.RawMessage
		if json.Unmarshal(descriptor.InputSchema, &inputFields) != nil {
			return nil, errTeammateBrokerDenied
		}
		if maximum, ok := inputFields["maxProperties"]; ok {
			var count int
			if json.Unmarshal(maximum, &count) != nil || count <= 0 {
				return nil, errTeammateBrokerDenied
			}
		}
	}
	var arguments teammateBrokerReadArguments
	private := descriptor.Name == teammateBrokerToolName
	if private {
		var err error
		if arguments, err = decodeTeammateBrokerReadArguments(request.Call.Arguments); err != nil {
			return nil, err
		}
	}
	var authority teammateBrokerAuthority
	var result json.RawMessage
	if err := guard(ctx, func(guardCtx context.Context) error {
		var err error
		if authority, err = b.Teammates.authorize(guardCtx, request, credentials); err != nil {
			return err
		}
		if err = b.Teammates.authorizeTool(guardCtx, authority, descriptor); err != nil {
			return err
		}
		if private {
			result, err = b.Teammates.read(guardCtx, authority, arguments)
		}
		return err
	}); err != nil {
		return nil, err
	}
	if !private {
		var err error
		if result, err = b.Executor.ExecuteACPMCPTool(ctx, request, descriptor); err != nil {
			return nil, errTeammateBrokerTool
		}
	}
	if err := guard(ctx, func(guardCtx context.Context) error {
		current, err := b.Teammates.authorize(guardCtx, request, credentials)
		if err != nil {
			return err
		}
		if !authority.unchanged(current) {
			return errTeammateBrokerDenied
		}
		return b.Teammates.authorizeTool(guardCtx, current, descriptor)
	}); err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, errTeammateBrokerDenied
	}
	return result, nil
}
