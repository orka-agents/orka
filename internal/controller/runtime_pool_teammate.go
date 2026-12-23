package controller

import (
	"context"
	"fmt"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	ctrl "sigs.k8s.io/controller-runtime"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	runtimePoolHostedToolsDeniedDigestEnv = "ORKA_ACP_PROVIDER_HOSTED_TOOLS_DENIED_PROFILE_DIGEST"

	teammateRuntimePoolIdentityPrefix   = "teammate:"
	teammateRuntimePoolNamePrefix       = "acp-teammate-"
	teammateRuntimePoolNameProvider     = "teammate-" + runtimePoolProviderClaude
	teammateRuntimePoolDigestDomain     = "teammate-runtime-pool-identity"
	teammateRuntimePoolTrustIdentityKey = "trustIdentity"

	runtimePoolMessageTeammateDisabled = "dedicated Teammate runtime pools are disabled by the operator"
)

type TeammateRuntimePoolPlan struct {
	ACPRuntimePlan
	TrustIdentity string
}

func PlanTeammateRuntimePool(plan ACPRuntimePlan, teammateUID types.UID) (TeammateRuntimePoolPlan, error) {
	identity, err := teammateRuntimePoolTrustIdentity(teammateUID)
	if err != nil {
		return TeammateRuntimePoolPlan{}, err
	}
	if plan.Workspace != nil {
		return TeammateRuntimePoolPlan{}, fmt.Errorf("dedicated Teammate runtime pools do not support execution workspaces")
	}
	if err := validateTeammateRuntimeProfile(plan.Profile); err != nil {
		return TeammateRuntimePoolPlan{}, err
	}
	digest, err := harnessv2.CanonicalProfileDigest(plan.Profile)
	if err != nil {
		return TeammateRuntimePoolPlan{}, fmt.Errorf("canonicalize Teammate runtime profile: %w", err)
	}
	if digest != plan.Digest {
		return TeammateRuntimePoolPlan{}, fmt.Errorf("planned Teammate runtime profile digest does not match its profile")
	}
	if !ACPRuntimeImageAvailable(plan.Image) {
		return TeammateRuntimePoolPlan{}, fmt.Errorf("dedicated Teammate runtime image must be a configured digest-pinned image")
	}
	name, err := teammateRuntimePoolName(string(plan.Digest), plan.Image, identity)
	if err != nil {
		return TeammateRuntimePoolPlan{}, err
	}
	plan.PoolName = name
	return TeammateRuntimePoolPlan{ACPRuntimePlan: plan, TrustIdentity: identity}, nil
}

func RequireTeammateRuntimePool(pool *corev1alpha1.RuntimePool, plan TeammateRuntimePoolPlan) error {
	if !runtimePoolDedicatedToTeammate(pool) {
		return fmt.Errorf("selected RuntimePool is not dedicated to a Teammate")
	}
	if pool.Name != plan.PoolName || pool.Spec.TrustDomain.Identity != plan.TrustIdentity ||
		pool.Spec.Runtime.Image != plan.Image || pool.Spec.Runtime.Profile.Digest != string(plan.Digest) {
		return fmt.Errorf("selected RuntimePool does not match the planned Teammate runtime")
	}
	if err := validateRuntimePoolObject(pool); err != nil {
		return err
	}
	profile, _, err := validateRuntimePoolProfile(pool)
	if err != nil {
		return err
	}
	return validateTeammateRuntimePool(pool, profile)
}

func runtimePoolDedicatedToTeammate(pool *corev1alpha1.RuntimePool) bool {
	return pool != nil && strings.HasPrefix(pool.Spec.TrustDomain.Identity, teammateRuntimePoolIdentityPrefix)
}

func teammateRuntimePoolTrustIdentity(teammateUID types.UID) (string, error) {
	if len(validation.IsDNS1123Label(string(teammateUID))) != 0 {
		return "", fmt.Errorf("dedicated runtime pool requires a valid Teammate UID")
	}
	return teammateRuntimePoolIdentityPrefix + string(teammateUID), nil
}

func teammateRuntimePoolName(profileDigest, image, trustIdentity string) (string, error) {
	digest, err := acpDomainDigest(teammateRuntimePoolDigestDomain, map[string]string{
		acpRuntimePoolIdentityProfileDigestKey: profileDigest,
		acpRuntimePoolIdentityRuntimeImageKey:  strings.TrimSpace(image),
		teammateRuntimePoolTrustIdentityKey:    trustIdentity,
	})
	if err != nil {
		return "", err
	}
	return acpRuntimePoolName(teammateRuntimePoolNameProvider, harnessv2.ProfileDigest(digest)), nil
}

func validateTeammateRuntimeProfile(profile harnessv2.RuntimeProfile) error {
	if profile.ProviderKind != runtimePoolProviderClaude {
		return fmt.Errorf("dedicated Teammate runtime pools require provider %q", runtimePoolProviderClaude)
	}
	if profile.WorkspaceIntent != harnessv2.WorkspaceIntentRead {
		return fmt.Errorf("dedicated Teammate runtime pools require read-only workspace intent")
	}
	if len(profile.Toolboxes) > 0 || len(profile.Skills) > 0 {
		return fmt.Errorf("dedicated Teammate runtime pools cannot mount toolboxes or skills")
	}
	return nil
}

func validateTeammateRuntimePool(pool *corev1alpha1.RuntimePool, profile harnessv2.RuntimeProfile) error {
	if !runtimePoolDedicatedToTeammate(pool) {
		if strings.HasPrefix(pool.Name, teammateRuntimePoolNamePrefix) {
			return fmt.Errorf("RuntimePool name is reserved for dedicated Teammate runtime pools")
		}
		return nil
	}
	uid := strings.TrimPrefix(pool.Spec.TrustDomain.Identity, teammateRuntimePoolIdentityPrefix)
	identity, err := teammateRuntimePoolTrustIdentity(types.UID(uid))
	if err != nil {
		return err
	}
	if pool.Spec.TrustDomain.Namespace != pool.Namespace {
		return fmt.Errorf("dedicated Teammate runtime pool trust domain must match its namespace")
	}
	if pool.Spec.ExecutionWorkspace != nil {
		return fmt.Errorf("dedicated Teammate runtime pools do not support execution workspaces")
	}
	if err := validateTeammateRuntimeProfile(profile); err != nil {
		return err
	}
	name, err := teammateRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, identity)
	if err != nil {
		return err
	}
	if pool.Name != name {
		return fmt.Errorf("dedicated Teammate runtime pool name does not match its trust domain, profile, and image")
	}
	return nil
}

func teammateRuntimePoolImageSuperseded(pool *corev1alpha1.RuntimePool, images ACPRuntimeImages) bool {
	if !runtimePoolDedicatedToTeammate(pool) || validateRuntimePoolImageReference(pool) != nil {
		return false
	}
	name, err := teammateRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, pool.Spec.TrustDomain.Identity)
	if err != nil || pool.Name != name {
		return false
	}
	approved, err := configuredACPRuntimeImage(runtimePoolProviderClaude, images)
	return err == nil && approved != strings.TrimSpace(pool.Spec.Runtime.Image)
}

func runtimePoolDeniesHostedTools(pool *corev1alpha1.RuntimePool) bool {
	return runtimePoolDedicatedToTeammate(pool) || runtimePoolDedicatedToRoom(pool)
}

func runtimePoolHostedToolsDeniedDigest(pool *corev1alpha1.RuntimePool) string {
	if !runtimePoolDeniesHostedTools(pool) {
		return ""
	}
	return pool.Spec.Runtime.Profile.Digest
}

func runtimePoolHostedToolsEnvironment(pool *corev1alpha1.RuntimePool) []corev1.EnvVar {
	digest := runtimePoolHostedToolsDeniedDigest(pool)
	if digest == "" {
		return nil
	}
	return []corev1.EnvVar{{Name: runtimePoolHostedToolsDeniedDigestEnv, Value: digest}}
}

func requireRuntimePoolHostedToolsDenied(pool *corev1alpha1.RuntimePool, capabilities harnessv2.CapabilitiesResponse) error {
	if !runtimePoolDeniesHostedTools(pool) {
		return nil
	}
	if err := capabilities.RequireNoProviderHostedTools(harnessv2.ProfileDigest(pool.Spec.Runtime.Profile.Digest)); err != nil {
		return fmt.Errorf("dedicated runtime did not prove that provider-hosted tools are denied: %w", err)
	}
	return nil
}

func (r *RuntimePoolReconciler) closeDisabledTeammateRuntimePool(
	ctx context.Context,
	pool *corev1alpha1.RuntimePool,
	cfg runtimePoolConfig,
) (ctrl.Result, bool, error) {
	if r.TeammateRuntimePools || !runtimePoolDedicatedToTeammate(pool) {
		return ctrl.Result{}, false, nil
	}
	pods, err := r.listRuntimePoolPods(ctx, cfg)
	if err != nil {
		return ctrl.Result{}, true, err
	}
	err = r.Get(ctx, types.NamespacedName{Namespace: cfg.namespace, Name: cfg.baseName}, &appsv1.Deployment{})
	if err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, true, err
	}
	if err == nil || len(pods) > 0 {
		pool.Spec.DesiredReplicas = 0
		return ctrl.Result{}, false, nil
	}
	status := r.baseRuntimePoolStatus(pool, 0)
	status.Lifecycle = corev1alpha1.RuntimePoolLifecycleDegraded
	if pool.Spec.DesiredReplicas == 0 {
		status.Lifecycle = corev1alpha1.RuntimePoolLifecycleStopped
	}
	status.AdmissionState = corev1alpha1.RuntimePoolAdmissionClosed
	status.ActiveInstance = nil
	status.Message = runtimePoolMessageTeammateDisabled
	r.setRuntimePoolCondition(pool, &status, corev1alpha1.RuntimePoolConditionRolloutReady, metav1.ConditionFalse, corev1alpha1.RuntimePoolReasonAdmissionClosed, status.Message)
	r.setRuntimePoolCondition(pool, &status, corev1alpha1.RuntimePoolConditionAdmissionReady, metav1.ConditionFalse, corev1alpha1.RuntimePoolReasonAdmissionClosed, status.Message)
	result, err := r.finishRuntimePoolStatus(ctx, pool, status, runtimePoolRequeue)
	return result, true, err
}
