package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/agentcontext"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/store"
	teammatepolicy "github.com/orka-agents/orka/internal/teammate"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

var errACPTeammateOwnerNotEnrolled = &acpTeammateRefusal{
	reason: "TeammateOwnerNotEnrolled", message: "teammate owner enrollment is missing or revoked",
}

type ACPTeammateTurnDependencies struct {
	Enabled bool
	Store   storagev1.TeammateInboxStore
	Epochs  interface {
		CurrentFence(context.Context) (store.ControllerEpochFence, error)
	}
	Reader       client.Reader
	ReviewAccess teammatepolicy.EligibilityAccessReview
	Owners       *teammatepolicy.Registry
}

func NewACPTeammateTurns(dependencies ACPTeammateTurnDependencies) (*ACPTeammateTurns, error) {
	for _, dependency := range []struct {
		name    string
		missing bool
	}{
		{"private inbox store", dependencies.Store == nil},
		{"controller epoch source", dependencies.Epochs == nil},
		{"uncached reader", dependencies.Reader == nil},
		{"access reviewer", dependencies.ReviewAccess == nil},
		{"owner registry", dependencies.Owners == nil},
	} {
		if dependency.missing {
			return nil, fmt.Errorf("teammate turns require the %s", dependency.name)
		}
	}
	source := &acpTeammateTurnSource{
		ACPTeammateTurnDependencies: dependencies,
		eligibility: &teammatepolicy.EligibilityChecker{
			Reader: dependencies.Reader, ReviewAccess: dependencies.ReviewAccess, BuiltInTool: isTeammateBrokerReservedTool,
		},
	}
	return &ACPTeammateTurns{
		Store: dependencies.Store, Scope: source.scope, Ready: source.ready, Charter: source.charter,
	}, nil
}

type acpTeammateTurnSource struct {
	ACPTeammateTurnDependencies
	eligibility *teammatepolicy.EligibilityChecker
}

type acpTeammateLiveTurn struct {
	task     *corev1alpha1.Task
	teammate *corev1alpha1.Teammate
	claim    storagev1.TeammateClaim
	turn     storagev1.TeammateTurn
}

func (s *acpTeammateTurnSource) scope(ctx context.Context, ref ACPTeammateTurnRef) (ACPTeammateTurnScope, error) {
	if ref.Namespace == "" || ref.TeammateName == "" || ref.TeammateUID == "" || ref.EntryID == "" {
		return ACPTeammateTurnScope{}, errACPTeammateUnverified
	}
	teammate := &corev1alpha1.Teammate{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.TeammateName}, teammate); err != nil {
		return ACPTeammateTurnScope{}, acpTeammateSourceError(ctx, err)
	}
	if teammate.UID != ref.TeammateUID {
		return ACPTeammateTurnScope{}, errACPTeammateUnverified
	}
	scope, _, err := s.claimedScope(ctx, teammate)
	return scope, err
}

func (s *acpTeammateTurnSource) claimedScope(
	ctx context.Context, teammate *corev1alpha1.Teammate,
) (ACPTeammateTurnScope, storagev1.TeammateClaim, error) {
	refuse := func(err error) (ACPTeammateTurnScope, storagev1.TeammateClaim, error) {
		return ACPTeammateTurnScope{}, storagev1.TeammateClaim{}, err
	}
	owner := teammate.Spec.Owner
	if strings.TrimSpace(owner.Issuer) == "" || strings.TrimSpace(owner.Subject) == "" {
		return refuse(errACPTeammateUnverified)
	}
	fence, err := s.Epochs.CurrentFence(ctx)
	if err != nil {
		return refuse(acpTeammateSourceError(ctx, err))
	}
	if fence.Epoch < 1 {
		return refuse(errACPTeammateNotReady)
	}
	identity := storagev1.TeammateScope{Namespace: teammate.Namespace, UID: string(teammate.UID)}
	claim, err := s.Store.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: identity, Action: acpTeammateActionInspect,
	})
	if err != nil {
		return refuse(acpTeammateSourceError(ctx, err))
	}
	if claim.State != teammateClaimRetiring && !teammatepolicy.ClaimMatchesStatus(&teammate.Status, claim) {
		return refuse(errACPTeammateNotReady)
	}
	if claim.UID != identity.UID || claim.Generation < 1 || claim.AgentUID == "" || claim.ServiceAccountUID == "" ||
		!slices.Contains([]string{acpTeammateClaimHeld, teammateClaimSuspended, teammateClaimRetiring}, claim.State) {
		return refuse(errACPTeammateUnverified)
	}
	identity.Issuer, identity.Subject = owner.Issuer, owner.Subject
	identity.Generation, identity.Fence = claim.Generation, fence
	return ACPTeammateTurnScope{
		TeammateScope: identity, AgentUID: claim.AgentUID, ServiceAccountUID: claim.ServiceAccountUID,
	}, claim, nil
}

func (s *acpTeammateTurnSource) liveTurn(ctx context.Context, ref ACPTeammateTurnRef) (acpTeammateLiveTurn, error) {
	if !s.Enabled {
		return acpTeammateLiveTurn{}, errACPTeammateUnsupported
	}
	task := &corev1alpha1.Task{}
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: ref.TaskName}, task); err != nil {
		return acpTeammateLiveTurn{}, acpTeammateSourceError(ctx, err)
	}
	live, verified := acpTeammateTurnReference(task)
	if !verified || live != ref || task.Spec.Type != corev1alpha1.TaskTypeAgent || task.Spec.Schedule != "" ||
		task.Status.Phase.IsTerminal() {
		return acpTeammateLiveTurn{}, errACPTeammateUnverified
	}
	teammate, _, err := loadTeammateBrokerTurn(ctx, s.Reader, task)
	if errors.Is(err, errTeammateBrokerDenied) {
		return acpTeammateLiveTurn{}, errACPTeammateUnverified
	}
	if err != nil {
		return acpTeammateLiveTurn{}, acpTeammateSourceError(ctx, err)
	}
	if !s.Owners.IsEnrolled(teammate.Spec.Owner.Issuer, teammate.Spec.Owner.Subject) {
		return acpTeammateLiveTurn{}, errACPTeammateOwnerNotEnrolled
	}
	if teammate.Spec.Suspend {
		return acpTeammateLiveTurn{}, errACPTeammateNotReady
	}
	scope, claim, err := s.claimedScope(ctx, teammate)
	if err != nil {
		return acpTeammateLiveTurn{}, err
	}
	if claim.State != acpTeammateClaimHeld || claim.ActiveEntryID != ref.EntryID {
		return acpTeammateLiveTurn{}, errACPTeammateUnverified
	}
	turn, err := s.Store.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: scope.TeammateScope, Action: acpTeammateActionInspect, EntryID: ref.EntryID,
	})
	if err != nil {
		return acpTeammateLiveTurn{}, acpTeammateSourceError(ctx, err)
	}
	if turn.EntryID != ref.EntryID || turn.TaskName != ref.TaskName || turn.TaskUID != string(ref.TaskUID) ||
		turn.ClaimGeneration < 1 || turn.Epoch != claim.Epoch || turn.StopGeneration != claim.StopGeneration ||
		(turn.State != acpTeammateTurnBound && turn.State != acpTeammateTurnRunning) || !turn.LeaseUntil.After(time.Now()) {
		return acpTeammateLiveTurn{}, errACPTeammateUnverified
	}
	return acpTeammateLiveTurn{task: task, teammate: teammate, claim: claim, turn: turn}, nil
}

func (s *acpTeammateTurnSource) ready(ctx context.Context, input ACPTeammateReadiness) error {
	if input.RuntimeClient == nil {
		return errACPTeammateUnsupported
	}
	live, err := s.liveTurn(ctx, input.ACPTeammateTurnRef)
	if err != nil {
		return err
	}
	if live.teammate.Spec.AgentRef.Name != input.AgentName || live.claim.AgentUID != input.AgentUID ||
		live.claim.ServiceAccountUID != input.ServiceAccountUID {
		return errACPTeammateUnverified
	}
	capabilities, err := input.RuntimeClient.CapabilitiesWithProviderHostedTools(ctx)
	if err != nil {
		return acpTeammateNegotiationError(ctx, err)
	}
	if capabilities == nil {
		return refuseACPTeammateReadiness(ctx, string(teammatepolicy.RuntimeReasonHostedToolsUnknown))
	}
	eligibility, err := s.eligibility.Check(ctx, teammatepolicy.EligibilityRequest{
		Stage: teammatepolicy.EligibilityStageTurn, Teammate: live.teammate, Claim: live.claim, Turn: &live.turn,
	})
	if err != nil {
		return acpTeammateEligibilityError(ctx, err)
	}
	policy, err := s.runtimePolicy(ctx, live, eligibility, input.ExternalRuntime)
	if err != nil {
		return err
	}
	dispatch := teammatepolicy.RuntimeDispatch{
		Profile: input.Profile, Capabilities: *capabilities, Configuration: input.MCPConfiguration,
	}
	if names, enumerated := capabilities.ProviderHostedTools.Names(); enumerated {
		dispatch.ProviderHostedTools = names
	}
	return acpTeammateRuntimeError(ctx, policy.CheckDispatch(dispatch))
}

func (s *acpTeammateTurnSource) runtimePolicy(
	ctx context.Context, live acpTeammateLiveTurn, eligibility *teammatepolicy.Eligibility, external bool,
) (teammatepolicy.RuntimePolicy, error) {
	namespace := live.teammate.Namespace
	if err := s.readUnchanged(ctx, namespace, teammatepolicy.EligibleReference{
		Name: live.teammate.Name, UID: string(live.teammate.UID), Generation: live.teammate.Generation,
	}, &corev1alpha1.Teammate{}); err != nil {
		return teammatepolicy.RuntimePolicy{}, err
	}
	request := teammatepolicy.RuntimeRequest{Agent: &corev1alpha1.Agent{}, Tools: make([]corev1alpha1.Tool, len(eligibility.Tools))}
	if err := s.readUnchanged(ctx, namespace, eligibility.Agent, request.Agent); err != nil {
		return teammatepolicy.RuntimePolicy{}, err
	}
	for i, tool := range eligibility.Tools {
		if err := s.readUnchanged(ctx, namespace, tool, &request.Tools[i]); err != nil {
			return teammatepolicy.RuntimePolicy{}, err
		}
	}
	runtime := request.Agent.Spec.Runtime
	if runtime == nil || (runtime.RuntimeRef != nil) != external {
		return teammatepolicy.RuntimePolicy{}, refuseACPTeammateReadiness(ctx, string(teammatepolicy.RuntimeReasonIncompatible))
	}
	if external {
		request.Runtime = &corev1alpha1.AgentRuntime{}
		key := client.ObjectKey{Namespace: namespace, Name: strings.TrimSpace(runtime.RuntimeRef.Name)}
		if err := s.Reader.Get(ctx, key, request.Runtime); err != nil {
			return teammatepolicy.RuntimePolicy{}, acpTeammateSourceError(ctx, err)
		}
	}
	files, err := s.checkoutAllowed(ctx, live)
	if err != nil {
		return teammatepolicy.RuntimePolicy{}, err
	}
	request.WorkspaceFiles = files
	policy, err := teammatepolicy.CheckRuntime(request)
	return policy, acpTeammateRuntimeError(ctx, err)
}

func (s *acpTeammateTurnSource) checkoutAllowed(ctx context.Context, live acpTeammateLiveTurn) (bool, error) {
	selected := live.teammate.DeepCopy()
	selected.Spec.Purview.Monitors = nil
	if workspace := live.teammate.Spec.Purview.TurnWorkspace; workspace != nil {
		selected.Spec.Purview.Monitors = []string{workspace.Monitor}
	}
	allowed, err := teammateBrokerCheckoutAllowed(ctx, s.Reader, selected, live.task.Spec.Workspace)
	if errors.Is(err, errTeammateBrokerDenied) {
		return false, refuseACPTeammateReadiness(ctx, string(teammatepolicy.EligibilityReasonPurviewInvalid))
	}
	if err != nil {
		return false, acpTeammateSourceError(ctx, err)
	}
	return allowed, nil
}

func (s *acpTeammateTurnSource) readUnchanged(
	ctx context.Context, namespace string, expected teammatepolicy.EligibleReference, object client.Object,
) error {
	if err := s.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: expected.Name}, object); err != nil {
		return acpTeammateSourceError(ctx, err)
	}
	if string(object.GetUID()) != expected.UID || object.GetGeneration() != expected.Generation ||
		!object.GetDeletionTimestamp().IsZero() {
		return errACPTeammateNotReady
	}
	return nil
}

func (s *acpTeammateTurnSource) charter(ctx context.Context, ref ACPTeammateTurnRef) (ACPTeammateCharter, error) {
	live, err := s.liveTurn(ctx, ref)
	if err != nil {
		return ACPTeammateCharter{}, err
	}
	source := live.teammate.Spec.Charter
	configMap := &corev1.ConfigMap{}
	err = s.Reader.Get(ctx, client.ObjectKey{Namespace: ref.Namespace, Name: source.ConfigMapRef.Name}, configMap)
	if apierrors.IsNotFound(err) {
		return ACPTeammateCharter{}, errACPTeammateConfigurationConflict
	}
	if err != nil {
		return ACPTeammateCharter{}, acpTeammateSourceError(ctx, err)
	}
	text, found := configMap.Data[source.ConfigMapRef.Key]
	if !found || !configMap.DeletionTimestamp.IsZero() || strings.TrimSpace(text) == "" || !utf8.ValidString(text) ||
		strings.ContainsRune(text, '\x00') || source.Digest == "" || agentcontext.Digest(text) != source.Digest {
		return ACPTeammateCharter{}, errACPTeammateConfigurationConflict
	}
	return ACPTeammateCharter{Text: text, Digest: source.Digest}, nil
}

func acpTeammateSourceError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if hold, held := errors.AsType[*store.StorageHoldError](err); held {
		return hold
	}
	if !errors.Is(err, store.ErrFenced) &&
		(errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrConflict) || apierrors.IsNotFound(err)) {
		return errACPTeammateUnverified
	}
	return fmt.Errorf("%w: %v", errACPTeammateNotReady, err)
}

func acpTeammateEligibilityError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	failure, ok := errors.AsType[*teammatepolicy.EligibilityError](err)
	if !ok || failure.Retryable() {
		return fmt.Errorf("%w: %v", errACPTeammateNotReady, err)
	}
	refused := refuseACPTeammateReadiness(ctx, string(failure.Reason))
	if failure.Reason == teammatepolicy.EligibilityReasonCharterMismatch {
		return errACPTeammateConfigurationConflict
	}
	return refused
}

func acpTeammateNegotiationError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	failure, ok := errors.AsType[*harnessv2.ClientError](err)
	if ok && failure.Kind == harnessv2.ClientErrorProtocol &&
		(failure.StatusCode == 0 || failure.StatusCode/100 == http.StatusOK/100) {
		return refuseACPTeammateReadiness(ctx, string(teammatepolicy.RuntimeReasonHostedToolsUnknown))
	}
	return errACPTeammateNotReady
}

func acpTeammateRuntimeError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	failure, ok := errors.AsType[*teammatepolicy.RuntimeError](err)
	if !ok {
		return refuseACPTeammateReadiness(ctx, string(teammatepolicy.RuntimeReasonIncompatible))
	}
	if failure.Reason == teammatepolicy.RuntimeReasonNotReady {
		return errACPTeammateNotReady
	}
	return refuseACPTeammateReadiness(ctx, string(failure.Reason))
}

func refuseACPTeammateReadiness(ctx context.Context, reason string) error {
	logf.FromContext(ctx).Info("Teammate turn did not meet its readiness requirements", "reason", reason)
	return errACPTeammateUnsupported
}
