package teammate

import (
	"context"
	"slices"
	"strings"

	"github.com/orka-agents/orka/internal/labels"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	eligibilityTeammateKind    = "Teammate"
	eligibilityTeammateLabel   = "orka.ai/teammate"
	eligibilityEntryAnnotation = "orka.ai/teammate-entry"
)

func (c *EligibilityChecker) checkReferences(
	ctx context.Context, live *corev1alpha1.Teammate, resources eligibilityResources, request EligibilityRequest,
) error {
	if err := c.checkTaskReferences(ctx, live, resources.agent, request.Turn); err != nil {
		return err
	}
	if err := c.checkMonitorReferences(ctx, resources.agent); err != nil {
		return err
	}
	if err := c.checkScanReferences(ctx, resources.agent); err != nil {
		return err
	}
	if err := c.checkGatewayReferences(ctx, resources.agent); err != nil {
		return err
	}
	if err := c.checkDelegationReferences(ctx, resources.agent); err != nil {
		return err
	}
	return c.checkTokenReferences(ctx, live.Namespace, resources.serviceAccount.Name)
}

func (c *EligibilityChecker) list(ctx context.Context, kind, namespace string, list client.ObjectList) error {
	if err := c.Reader.List(ctx, list, client.InNamespace(namespace)); err != nil {
		return eligibilityUnavailable(err, "list %s references", kind)
	}
	if list.GetContinue() != "" {
		return eligibilityUnavailable(nil, "list of %s references is incomplete", kind)
	}
	return nil
}

func eligibilityInUse(resource, name, producer, producerName string) error {
	return ineligible(EligibilityReasonInUse, "%s %q is referenced by %s %q", resource, name, producer, producerName)
}

func (c *EligibilityChecker) checkTaskReferences(
	ctx context.Context, live *corev1alpha1.Teammate, agent *corev1alpha1.Agent, turn *storagev1.TeammateTurn,
) error {
	tasks := &corev1alpha1.TaskList{}
	if err := c.list(ctx, "Task", live.Namespace, tasks); err != nil {
		return err
	}
	for i := range tasks.Items {
		task := &tasks.Items[i]
		if !taskCanDispatch(task) || !taskUsesAgent(task, agent) {
			continue
		}
		if !isTeammateTurnTask(task, live) {
			return eligibilityInUse("Agent", agent.Name, "Task", task.Name)
		}
		if !isExpectedTurnTask(task, turn) {
			return ineligible(EligibilityReasonTurnOutstanding, "turn Task %q has not settled", task.Name)
		}
		if bound := boundTaskAgent(task); bound != nil && bound.UID != agent.UID {
			return ineligible(EligibilityReasonIdentityChanged, "turn Task %q is bound to a replaced Agent", task.Name)
		}
	}
	return nil
}

func taskCanDispatch(task *corev1alpha1.Task) bool {
	if !task.Status.Phase.IsTerminal() || strings.TrimSpace(task.Spec.Schedule) != "" {
		return true
	}
	return task.Status.Wait != nil && !task.Status.Wait.State.IsTerminal()
}

func boundTaskAgent(task *corev1alpha1.Task) *corev1alpha1.AgentExecutionAgentRef {
	if task.Status.AgentExecutionBinding == nil {
		return nil
	}
	return task.Status.AgentExecutionBinding.Agent
}

func taskUsesAgent(task *corev1alpha1.Task, agent *corev1alpha1.Agent) bool {
	if bound := boundTaskAgent(task); bound != nil && bound.UID == agent.UID {
		return true
	}
	return agentReferenceMatches(task.Spec.AgentRef, task.Namespace, agent)
}

func agentReferenceMatches(
	ref *corev1alpha1.AgentReference, producerNamespace string, agent *corev1alpha1.Agent,
) bool {
	if ref == nil || strings.TrimSpace(ref.Name) != agent.Name {
		return false
	}
	namespace := strings.TrimSpace(ref.Namespace)
	if namespace == "" {
		namespace = producerNamespace
	}
	return namespace == agent.Namespace
}

func isTeammateTurnTask(task *corev1alpha1.Task, live *corev1alpha1.Teammate) bool {
	owner := metav1.GetControllerOf(task)
	if owner == nil || owner.Kind != eligibilityTeammateKind || owner.Name != live.Name || owner.UID != live.UID {
		return false
	}
	version, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil || version.Group != corev1alpha1.GroupVersion.Group {
		return false
	}
	return task.Labels[eligibilityTeammateLabel] == labels.SelectorValue(live.Name) && task.Annotations[eligibilityEntryAnnotation] != "" &&
		task.Spec.Type == corev1alpha1.TaskTypeAgent && task.Spec.Schedule == "" && task.Spec.SessionRef == nil
}

func isExpectedTurnTask(task *corev1alpha1.Task, turn *storagev1.TeammateTurn) bool {
	return turn != nil && task.Name == turn.TaskName && task.Annotations[eligibilityEntryAnnotation] == turn.EntryID &&
		(turn.TaskUID == "" || turn.TaskUID == string(task.UID))
}

func (c *EligibilityChecker) checkMonitorReferences(ctx context.Context, agent *corev1alpha1.Agent) error {
	monitors := &corev1alpha1.RepositoryMonitorList{}
	if err := c.list(ctx, "RepositoryMonitor", agent.Namespace, monitors); err != nil {
		return err
	}
	for i := range monitors.Items {
		monitor := &monitors.Items[i]
		agents := monitor.Spec.Agents
		for _, ref := range []*corev1alpha1.AgentReference{
			agents.Reviewer, agents.Triager, agents.Researcher, agents.Planner, agents.Repairer, agents.Implementer,
		} {
			if agentReferenceMatches(ref, monitor.Namespace, agent) {
				return eligibilityInUse("Agent", agent.Name, "RepositoryMonitor", monitor.Name)
			}
		}
	}
	return nil
}

func (c *EligibilityChecker) checkScanReferences(ctx context.Context, agent *corev1alpha1.Agent) error {
	scans := &corev1alpha1.RepositoryScanList{}
	if err := c.list(ctx, "RepositoryScan", agent.Namespace, scans); err != nil {
		return err
	}
	for i := range scans.Items {
		scan := &scans.Items[i]
		for _, ref := range []*corev1alpha1.AgentReference{
			&scan.Spec.AnalysisAgentRef, scan.Spec.ScoutAgentRef, scan.Spec.ValidationAgentRef, scan.Spec.PatchAgentRef,
		} {
			if agentReferenceMatches(ref, scan.Namespace, agent) {
				return eligibilityInUse("Agent", agent.Name, "RepositoryScan", scan.Name)
			}
		}
	}
	return nil
}

func (c *EligibilityChecker) checkGatewayReferences(ctx context.Context, agent *corev1alpha1.Agent) error {
	bindings := &gatewayv1alpha1.GatewayBindingList{}
	if err := c.list(ctx, "GatewayBinding", agent.Namespace, bindings); err != nil {
		return err
	}
	for i := range bindings.Items {
		if strings.TrimSpace(bindings.Items[i].Spec.AgentRef.Name) == agent.Name {
			return eligibilityInUse("Agent", agent.Name, "GatewayBinding", bindings.Items[i].Name)
		}
	}
	return nil
}

func (c *EligibilityChecker) checkDelegationReferences(ctx context.Context, agent *corev1alpha1.Agent) error {
	agents := &corev1alpha1.AgentList{}
	if err := c.list(ctx, "Agent", agent.Namespace, agents); err != nil {
		return err
	}
	for i := range agents.Items {
		coordination := agents.Items[i].Spec.Coordination
		if coordination != nil && slices.ContainsFunc(coordination.AllowedAgents, func(allowed corev1alpha1.AllowedAgent) bool {
			return strings.TrimSpace(allowed.Name) == agent.Name
		}) {
			return eligibilityInUse("Agent", agent.Name, "coordinating Agent", agents.Items[i].Name)
		}
	}
	return nil
}

func (c *EligibilityChecker) checkTokenReferences(ctx context.Context, namespace, serviceAccount string) error {
	policies := &corev1alpha1.OutboundAccessPolicyList{}
	if err := c.list(ctx, "OutboundAccessPolicy", namespace, policies); err != nil {
		return err
	}
	for i := range policies.Items {
		direct := policies.Items[i].Spec.Direct
		if direct == nil {
			continue
		}
		for _, source := range []*corev1alpha1.OutboundTokenSource{&direct.Subject, direct.Actor} {
			if source != nil && source.ServiceAccountRef != nil &&
				strings.TrimSpace(source.ServiceAccountRef.Name) == serviceAccount {
				return eligibilityInUse("ServiceAccount", serviceAccount, "OutboundAccessPolicy", policies.Items[i].Name)
			}
		}
	}
	return nil
}
