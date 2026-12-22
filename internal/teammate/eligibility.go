package teammate

import (
	"context"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	eligibilityDedicationAnnotation = "orka.ai/teammate-only"
	eligibilityDedicationValue      = "true"

	eligibilityClaimPending   = "Pending"
	eligibilityClaimHeld      = "Held"
	eligibilityClaimSuspended = "Suspended"
	eligibilityClaimRetiring  = "Retiring"
)

type EligibilityStage string

const (
	EligibilityStageAcquire  EligibilityStage = "Acquire"
	EligibilityStageActivate EligibilityStage = "Activate"
	EligibilityStageTurn     EligibilityStage = "Turn"
)

type EligibilityReason string

const (
	EligibilityReasonInUse               EligibilityReason = "InUse"
	EligibilityReasonReferenceNotFound   EligibilityReason = "ReferenceNotFound"
	EligibilityReasonIdentityChanged     EligibilityReason = "IdentityChanged"
	EligibilityReasonTerminating         EligibilityReason = "Terminating"
	EligibilityReasonClaimMismatch       EligibilityReason = "ClaimMismatch"
	EligibilityReasonTurnOutstanding     EligibilityReason = "TurnOutstanding"
	EligibilityReasonCharterMismatch     EligibilityReason = "CharterMismatch"
	EligibilityReasonPurviewInvalid      EligibilityReason = "PurviewInvalid"
	EligibilityReasonPermissionsInvalid  EligibilityReason = "PermissionsInvalid"
	EligibilityReasonRuntimeIncompatible EligibilityReason = "RuntimeIncompatible"
	EligibilityReasonEvidenceUnavailable EligibilityReason = "EvidenceUnavailable"
)

type EligibilityError struct {
	Reason  EligibilityReason
	Message string
	cause   error
}

func (e *EligibilityError) Error() string {
	if e.cause == nil {
		return e.Message
	}
	return e.Message + ": " + e.cause.Error()
}

func (e *EligibilityError) Unwrap() error { return e.cause }

func (e *EligibilityError) Retryable() bool {
	return e.Reason == EligibilityReasonEvidenceUnavailable || e.Reason == EligibilityReasonTurnOutstanding
}

func EligibilityReasonOf(err error) EligibilityReason {
	if err == nil {
		return ""
	}
	if failure, ok := errors.AsType[*EligibilityError](err); ok {
		return failure.Reason
	}
	return EligibilityReasonEvidenceUnavailable
}

func ineligible(reason EligibilityReason, format string, args ...any) error {
	return &EligibilityError{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

func eligibilityUnavailable(cause error, format string, args ...any) error {
	return &EligibilityError{
		Reason: EligibilityReasonEvidenceUnavailable, Message: fmt.Sprintf(format, args...), cause: cause,
	}
}

type EligibilityChecker struct {
	Reader       client.Reader
	ReviewAccess EligibilityAccessReview
	BuiltInTool  func(name string) bool
}

type EligibilityRequest struct {
	Stage    EligibilityStage
	Teammate *corev1alpha1.Teammate
	Claim    storagev1.TeammateClaim
	Turn     *storagev1.TeammateTurn
}

type EligibleReference struct {
	Name       string
	UID        string
	Generation int64
}

type Eligibility struct {
	Agent          EligibleReference
	ServiceAccount EligibleReference
	Monitors       []EligibleReference
	Tools          []EligibleReference
	Charter        string
	CharterDigest  string
}

type eligibilityResources struct {
	agent          *corev1alpha1.Agent
	serviceAccount *corev1.ServiceAccount
}

func (c *EligibilityChecker) Check(ctx context.Context, request EligibilityRequest) (*Eligibility, error) {
	if c == nil || c.Reader == nil || c.ReviewAccess == nil {
		return nil, eligibilityUnavailable(nil, "eligibility requires an uncached reader and access reviews")
	}
	live, err := c.liveTeammate(ctx, request.Teammate)
	if err != nil {
		return nil, err
	}
	if err := checkEligibilityClaim(request, live); err != nil {
		return nil, err
	}
	resources, err := c.dedicatedResources(ctx, live)
	if err != nil {
		return nil, err
	}
	if err := checkEligibilityUIDs(request, live, resources); err != nil {
		return nil, err
	}
	result := &Eligibility{
		Agent:          eligibleReference(resources.agent),
		ServiceAccount: eligibleReference(resources.serviceAccount),
	}
	if result.Charter, err = c.verifiedCharter(ctx, live); err != nil {
		return nil, err
	}
	result.CharterDigest = live.Spec.Charter.Digest
	if result.Monitors, err = c.purviewMonitors(ctx, live); err != nil {
		return nil, err
	}
	tools, err := c.purviewTools(ctx, live)
	if err != nil {
		return nil, err
	}
	if result.Tools, err = c.permittedTools(ctx, resources.agent, tools); err != nil {
		return nil, err
	}
	if err := c.checkPermissions(ctx, resources.serviceAccount, result.Monitors); err != nil {
		return nil, err
	}
	if err := c.checkReferences(ctx, live, resources, request); err != nil {
		return nil, err
	}
	if err := c.confirmUnchanged(ctx, live, resources); err != nil {
		return nil, err
	}
	return result, nil
}

func eligibleReference(object client.Object) EligibleReference {
	return EligibleReference{Name: object.GetName(), UID: string(object.GetUID()), Generation: object.GetGeneration()}
}

func (c *EligibilityChecker) liveTeammate(
	ctx context.Context, requested *corev1alpha1.Teammate,
) (*corev1alpha1.Teammate, error) {
	if requested == nil || requested.Namespace == "" || requested.Name == "" || requested.UID == "" {
		return nil, eligibilityUnavailable(nil, "a persisted Teammate identity is required")
	}
	live := &corev1alpha1.Teammate{}
	if err := c.get(ctx, "Teammate", requested.Namespace, requested.Name, live); err != nil {
		return nil, err
	}
	if live.UID != requested.UID {
		return nil, ineligible(EligibilityReasonIdentityChanged, "Teammate %q was replaced", requested.Name)
	}
	if strings.TrimSpace(live.Spec.Owner.Issuer) == "" || strings.TrimSpace(live.Spec.Owner.Subject) == "" {
		return nil, eligibilityUnavailable(nil, "Teammate %q has no owner identity", requested.Name)
	}
	return live, nil
}

func checkEligibilityClaim(request EligibilityRequest, live *corev1alpha1.Teammate) error {
	claim := request.Claim
	mismatch := func(message string) error {
		return ineligible(EligibilityReasonClaimMismatch, "Teammate %q %s", live.Name, message)
	}
	if claim.UID != "" && claim.UID != string(live.UID) {
		return mismatch("does not own the resource claim")
	}
	if claim.State == eligibilityClaimRetiring {
		return mismatch("is retiring its resource claim")
	}
	switch request.Stage {
	case EligibilityStageAcquire:
		if request.Turn != nil {
			return mismatch("cannot have a turn before acquisition")
		}
		return nil
	case EligibilityStageActivate:
		if claim.State != eligibilityClaimPending && claim.State != eligibilityClaimHeld &&
			claim.State != eligibilityClaimSuspended {
			return mismatch("has no resource claim to activate")
		}
	case EligibilityStageTurn:
		if claim.State != eligibilityClaimHeld {
			return mismatch("does not hold its resource claim")
		}
	default:
		return eligibilityUnavailable(nil, "eligibility stage %q is unknown", request.Stage)
	}
	if claim.UID == "" || claim.Generation <= 0 || claim.AgentUID == "" || claim.ServiceAccountUID == "" {
		return mismatch("has incomplete resource claim evidence")
	}
	if turn := request.Turn; turn != nil {
		if turn.EntryID == "" || turn.TaskName == "" {
			return mismatch("has incomplete turn evidence")
		}
		if claim.ActiveEntryID != "" && claim.ActiveEntryID != turn.EntryID {
			return mismatch("has a different active turn")
		}
	}
	return nil
}

func checkEligibilityUIDs(
	request EligibilityRequest, live *corev1alpha1.Teammate, resources eligibilityResources,
) error {
	for _, check := range []struct{ kind, name, actual, recorded, claimed string }{
		{"Agent", resources.agent.Name, string(resources.agent.UID), live.Status.AgentUID, request.Claim.AgentUID},
		{"ServiceAccount", resources.serviceAccount.Name, string(resources.serviceAccount.UID),
			live.Status.ServiceAccountUID, request.Claim.ServiceAccountUID},
	} {
		if (check.recorded != "" && check.recorded != check.actual) || (check.claimed != "" && check.claimed != check.actual) {
			return ineligible(EligibilityReasonIdentityChanged,
				"%s %q was replaced; reprovision the Teammate", check.kind, check.name)
		}
	}
	return nil
}

func (c *EligibilityChecker) dedicatedResources(
	ctx context.Context, live *corev1alpha1.Teammate,
) (eligibilityResources, error) {
	resources := eligibilityResources{agent: &corev1alpha1.Agent{}, serviceAccount: &corev1.ServiceAccount{}}
	if err := c.getDedicated(ctx, "Agent", live.Namespace, live.Spec.AgentRef.Name, resources.agent); err != nil {
		return eligibilityResources{}, err
	}
	if err := c.getDedicated(ctx, "ServiceAccount", live.Namespace, live.Spec.ServiceAccountName, resources.serviceAccount); err != nil {
		return eligibilityResources{}, err
	}
	automount := resources.serviceAccount.AutomountServiceAccountToken
	if automount == nil || *automount {
		return eligibilityResources{}, ineligible(EligibilityReasonPermissionsInvalid,
			"ServiceAccount %q must set automountServiceAccountToken: false", resources.serviceAccount.Name)
	}
	return resources, nil
}

func (c *EligibilityChecker) getDedicated(ctx context.Context, kind, namespace, name string, object client.Object) error {
	if err := c.get(ctx, kind, namespace, name, object); err != nil {
		return err
	}
	if object.GetAnnotations()[eligibilityDedicationAnnotation] != eligibilityDedicationValue {
		return ineligible(EligibilityReasonInUse, "%s %q is not dedicated to a Teammate", kind, name)
	}
	return nil
}

func (c *EligibilityChecker) get(ctx context.Context, kind, namespace, name string, object client.Object) error {
	if name == "" || strings.TrimSpace(name) != name {
		return ineligible(EligibilityReasonReferenceNotFound, "%s reference is missing or malformed", kind)
	}
	if err := c.Reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, object); err != nil {
		if apierrors.IsNotFound(err) {
			return ineligible(EligibilityReasonReferenceNotFound, "%s %q was not found", kind, name)
		}
		return eligibilityUnavailable(err, "read %s %q", kind, name)
	}
	if object.GetUID() == "" {
		return eligibilityUnavailable(nil, "%s %q has no persisted identity", kind, name)
	}
	if !object.GetDeletionTimestamp().IsZero() {
		return ineligible(EligibilityReasonTerminating, "%s %q is being deleted", kind, name)
	}
	return nil
}

func (c *EligibilityChecker) confirmUnchanged(
	ctx context.Context, live *corev1alpha1.Teammate, resources eligibilityResources,
) error {
	current, err := c.liveTeammate(ctx, live)
	if err != nil {
		return err
	}
	if current.Generation != live.Generation {
		return eligibilityUnavailable(nil, "Teammate %q changed during the eligibility check", live.Name)
	}
	after, err := c.dedicatedResources(ctx, current)
	if err != nil {
		return err
	}
	if after.agent.UID != resources.agent.UID || after.serviceAccount.UID != resources.serviceAccount.UID {
		return ineligible(EligibilityReasonIdentityChanged,
			"dedicated resources of Teammate %q were replaced; reprovision the Teammate", live.Name)
	}
	if after.agent.Generation != resources.agent.Generation {
		return eligibilityUnavailable(nil, "Agent %q changed during the eligibility check", resources.agent.Name)
	}
	return nil
}

func ClaimMatchesStatus(status *corev1alpha1.TeammateStatus, claim storagev1.TeammateClaim) bool {
	if status.TeammateUID != "" && status.TeammateUID != claim.UID {
		return false
	}
	if status.Epoch > 0 && status.ClaimGeneration > 0 && status.ClaimGeneration != claim.Generation {
		return false
	}
	return claim.StopGeneration >= status.StopGeneration && claim.Epoch >= status.Epoch
}
