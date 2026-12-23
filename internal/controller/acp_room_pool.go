package controller

import (
	"errors"
	"fmt"
	"strings"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/aitools"
	gatewayruntime "github.com/orka-agents/orka/internal/gateway"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

const (
	roomRuntimePoolIdentityPrefix      = "room:"
	roomRuntimePoolNamePrefix          = "acp-room-"
	roomRuntimePoolNameProvider        = "room-" + runtimePoolProviderClaude
	roomRuntimePoolDigestDomain        = "room-runtime-pool-identity"
	roomRuntimePoolSessionDigestDomain = "room-runtime-pool-session"
)

var errACPRoomBindingChanged = errors.New("task room identity does not match its frozen execution snapshot")

func acpRoomTaskIdentity(task *corev1alpha1.Task) (string, error) {
	if !gatewayruntime.IsRoomTask(task) {
		return "", nil
	}
	return planACPRoomIdentity(task)
}

func planACPRoomIdentity(task *corev1alpha1.Task) (string, error) {
	if task == nil || task.Spec.SessionRef == nil {
		return "", permanentACPAgentConfiguration(errors.New("room Tasks require a gateway sessionRef"))
	}
	if task.Spec.Workspace != nil || taskRequestsExecutionWorkspace(task) {
		return "", permanentACPAgentConfiguration(errors.New("room Tasks do not support workspaces"))
	}
	identity, err := roomRuntimePoolTrustIdentity(task.Spec.SessionRef.Name)
	return identity, permanentACPAgentConfiguration(err)
}

func requireFrozenACPRoom(task *corev1alpha1.Task, frozen bool) error {
	if gatewayruntime.IsRoomTask(task) != frozen {
		return errACPRoomBindingChanged
	}
	return nil
}

func frozenACPRoomIdentity(body agentExecutionSnapshotBody) (string, error) {
	if !body.Room {
		return "", nil
	}
	if body.Backend != string(corev1alpha1.AgentExecutionBackendRuntimePool) || body.ExternalRuntime != nil ||
		body.RuntimeType != string(corev1alpha1.AgentRuntimeClaude) {
		return "", errors.New("room Tasks require the built-in Claude runtime")
	}
	if body.Teammate != nil {
		return "", errors.New("room Tasks cannot carry a Teammate turn")
	}
	if body.Workspace != nil || body.ExecutionWorkspace != nil {
		return "", errors.New("room Tasks do not support workspaces")
	}
	if body.SessionRef == nil {
		return "", errors.New("room Tasks require a gateway sessionRef")
	}
	if err := requireACPRoomToolPolicy(body.MCPConfiguration); err != nil {
		return "", err
	}
	return roomRuntimePoolTrustIdentity(body.SessionRef.Name)
}

func requireACPRoomToolPolicy(configuration *harnessv2.MCPPolicyConfiguration) error {
	if configuration == nil {
		return errors.New("room Tasks require a frozen tool policy")
	}
	reply, ok := configuration.ToolPolicy.Descriptor(aitools.GatewayReplyToolName)
	if !ok || reply.Source != harnessv2.MCPToolSourceBrokeredBuiltin {
		return fmt.Errorf("room Tasks require the %s tool", aitools.GatewayReplyToolName)
	}
	for _, tool := range configuration.ToolPolicy.Tools {
		if tool.Name != aitools.GatewayReplyToolName || tool.Source != harnessv2.MCPToolSourceBrokeredBuiltin {
			return errors.New("room Tasks cannot use provider-hosted or additional tools")
		}

	}
	return nil
}

func roomRuntimePoolTrustIdentity(sessionName string) (string, error) {
	if sessionName == "" || strings.TrimSpace(sessionName) != sessionName {
		return "", errors.New("dedicated room runtime pool requires an exact gateway session name")
	}
	digest, err := acpDomainDigest(roomRuntimePoolSessionDigestDomain, map[string]string{"roomSession": sessionName})
	if err != nil {
		return "", err
	}
	return roomRuntimePoolIdentityPrefix + strings.TrimPrefix(digest, "sha256:"), nil
}

func validateRoomRuntimePoolTrustIdentity(identity string) error {
	digest, ok := strings.CutPrefix(identity, roomRuntimePoolIdentityPrefix)
	if !ok || harnessv2.ValidateProfileDigest(harnessv2.ProfileDigest("sha256:"+digest)) != nil {
		return errors.New("dedicated room runtime pool requires a valid room identity")
	}
	return nil
}

func roomRuntimePoolName(profileDigest, image, trustIdentity string) (string, error) {
	digest, err := acpDomainDigest(roomRuntimePoolDigestDomain, map[string]string{
		acpRuntimePoolIdentityProfileDigestKey: profileDigest,
		acpRuntimePoolIdentityRuntimeImageKey:  strings.TrimSpace(image),
		teammateRuntimePoolTrustIdentityKey:    trustIdentity,
	})
	if err != nil {
		return "", err
	}
	return acpRuntimePoolName(roomRuntimePoolNameProvider, harnessv2.ProfileDigest(digest)), nil
}

func planRoomRuntimePool(plan ACPRuntimePlan) (ACPRuntimePlan, error) {
	if err := validateRoomRuntimePoolTrustIdentity(plan.Room); err != nil {
		return ACPRuntimePlan{}, err
	}
	if plan.Teammate.dedicated() {
		return ACPRuntimePlan{}, errors.New("runtime pool cannot be dedicated to both a room and a Teammate")
	}
	if plan.Workspace != nil {
		return ACPRuntimePlan{}, errors.New("dedicated room runtime pools do not support execution workspaces")
	}
	if err := validateRoomRuntimeProfile(plan.Profile); err != nil {
		return ACPRuntimePlan{}, err
	}
	digest, err := harnessv2.CanonicalProfileDigest(plan.Profile)
	if err != nil {
		return ACPRuntimePlan{}, fmt.Errorf("canonicalize room runtime profile: %w", err)
	}
	if digest != plan.Digest {
		return ACPRuntimePlan{}, errors.New("planned room runtime profile digest does not match its profile")
	}
	if !ACPRuntimeImageAvailable(plan.Image) {
		return ACPRuntimePlan{}, errors.New("dedicated room runtime image must be a configured digest-pinned image")
	}
	plan.PoolName, err = roomRuntimePoolName(string(plan.Digest), plan.Image, plan.Room)
	if err != nil {
		return ACPRuntimePlan{}, err
	}
	return plan, nil
}

func requirePlannedRoomRuntimePool(plan ACPRuntimePlan) error {
	planned, err := planRoomRuntimePool(plan)
	if err != nil {
		return err
	}
	if planned.PoolName != plan.PoolName {
		return errors.New("planned RuntimePool name is not dedicated to the room")
	}
	return nil
}

func requireRoomRuntimePool(pool *corev1alpha1.RuntimePool, plan ACPRuntimePlan) error {
	if err := requirePlannedRoomRuntimePool(plan); err != nil {
		return err
	}
	if !runtimePoolDedicatedToRoom(pool) {
		return errors.New("selected RuntimePool is not dedicated to a room")
	}
	if pool.Name != plan.PoolName || pool.Spec.TrustDomain.Identity != plan.Room ||
		pool.Spec.Runtime.Image != plan.Image || pool.Spec.Runtime.Profile.Digest != string(plan.Digest) {
		return errors.New("selected RuntimePool does not match the planned room runtime")
	}
	if err := validateRuntimePoolObject(pool); err != nil {
		return err
	}
	profile, _, err := validateRuntimePoolProfile(pool)
	if err != nil {
		return err
	}
	return validateRoomRuntimePool(pool, profile)
}

func runtimePoolDedicatedToRoom(pool *corev1alpha1.RuntimePool) bool {
	return pool != nil && strings.HasPrefix(pool.Spec.TrustDomain.Identity, roomRuntimePoolIdentityPrefix)
}

func validateRoomRuntimeProfile(profile harnessv2.RuntimeProfile) error {
	if profile.ProviderKind != runtimePoolProviderClaude {
		return fmt.Errorf("dedicated room runtime pools require provider %q", runtimePoolProviderClaude)
	}
	if profile.WorkspaceIntent != harnessv2.WorkspaceIntentRead {
		return errors.New("dedicated room runtime pools require read-only workspace intent")
	}
	if len(profile.Toolboxes) > 0 || len(profile.Skills) > 0 {
		return errors.New("dedicated room runtime pools cannot mount toolboxes or skills")
	}
	return nil
}

func validateRoomRuntimePool(pool *corev1alpha1.RuntimePool, profile harnessv2.RuntimeProfile) error {
	if !runtimePoolDedicatedToRoom(pool) {
		if strings.HasPrefix(pool.Name, roomRuntimePoolNamePrefix) {
			return errors.New("RuntimePool name is reserved for dedicated room runtime pools")
		}
		return nil
	}
	if err := validateRoomRuntimePoolTrustIdentity(pool.Spec.TrustDomain.Identity); err != nil {
		return err
	}
	if pool.Spec.TrustDomain.Namespace != pool.Namespace {
		return errors.New("dedicated room runtime pool trust domain must match its namespace")
	}
	if pool.Spec.ExecutionWorkspace != nil {
		return errors.New("dedicated room runtime pools do not support execution workspaces")
	}
	if err := validateRoomRuntimeProfile(profile); err != nil {
		return err
	}
	name, err := roomRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, pool.Spec.TrustDomain.Identity)
	if err != nil {
		return err
	}
	if pool.Name != name {
		return errors.New("dedicated room runtime pool name does not match its trust domain, profile, and image")
	}
	return nil
}

func isNamedRoomRuntimePool(pool *corev1alpha1.RuntimePool) bool {
	if !runtimePoolDedicatedToRoom(pool) || pool.Spec.ExecutionWorkspace != nil || pool.Spec.TrustDomain.Namespace != pool.Namespace ||
		validateRoomRuntimePoolTrustIdentity(pool.Spec.TrustDomain.Identity) != nil || validateRuntimePoolImageReference(pool) != nil {
		return false
	}
	name, err := roomRuntimePoolName(pool.Spec.Runtime.Profile.Digest, pool.Spec.Runtime.Image, pool.Spec.TrustDomain.Identity)
	return err == nil && pool.Name == name
}

func roomRuntimePoolImageSuperseded(pool *corev1alpha1.RuntimePool, images ACPRuntimeImages) bool {
	if !isNamedRoomRuntimePool(pool) {
		return false
	}
	approved, err := configuredACPRuntimeImage(runtimePoolProviderClaude, images)
	return err == nil && approved != strings.TrimSpace(pool.Spec.Runtime.Image)
}
