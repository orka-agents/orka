package admission

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateKind          = "Teammate"
	teammateInspectAction = "inspect"
	teammateClaimHeld     = "Held"
	teammateTurnClaimed   = "Claimed"
)

type TeammateTurnReader interface {
	ReconcileTeammateClaim(context.Context, storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error)
	AdvanceTeammateTurn(context.Context, storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error)
}

func (v *TaskProvenanceValidator) refuseTeammateTask(
	ctx context.Context,
	req ctrladmission.Request,
	task, oldTask *corev1alpha1.Task,
) (ctrladmission.Response, bool) {
	namespace := requestNamespace(req.Namespace, task.Namespace)
	controller := isTrustedControllerProvenanceUser(v.config, req.UserInfo)
	var response ctrladmission.Response
	if req.Operation == admissionv1.Create {
		fields := teammateProvenanceFields(task)
		switch {
		case len(fields) == 0:
			response = v.refuseDedicatedAgent(ctx, namespace, task, nil)
		case !controller:
			response = ctrladmission.Denied("only the Orka controller may create a Teammate turn: " + strings.Join(fields, ", "))
		default:
			response = v.verifyTeammateTurn(ctx, namespace, task)
		}
		return response, !response.Allowed
	}

	fields := changedTeammateProvenanceFields(oldTask, task, isKubernetesCleanupController(req.UserInfo.Username))
	switch {
	case len(fields) > 0:
		response = ctrladmission.Denied("Teammate turn provenance is immutable: " + strings.Join(fields, ", "))
	case len(teammateProvenanceFields(oldTask)) == 0:
		response = v.refuseDedicatedAgent(ctx, namespace, task, oldTask)
	case !controller && !reflect.DeepEqual(oldTask.Spec, task.Spec):
		response = ctrladmission.Denied("only the Orka controller may change a Teammate turn spec")
	case !reflect.DeepEqual(oldTask.Spec.AgentRef, task.Spec.AgentRef):
		response = ctrladmission.Denied("a Teammate turn cannot change its Agent")
	default:
		response = ctrladmission.Allowed("Teammate turn provenance is unchanged")
	}
	return response, !response.Allowed
}

func (v *TaskProvenanceValidator) refuseDedicatedAgent(
	ctx context.Context,
	namespace string,
	task, oldTask *corev1alpha1.Task,
) ctrladmission.Response {
	var previous []dedicatedReference
	if oldTask != nil {
		previous = agentReferences(namespace, oldTask.Spec.AgentRef)
	}
	return refuseDedicatedReferences(ctx, v.reader, agentReferences(namespace, task.Spec.AgentRef), previous)
}

func (v *TaskProvenanceValidator) verifyTeammateTurn(
	ctx context.Context,
	namespace string,
	task *corev1alpha1.Task,
) ctrladmission.Response {
	owner := metav1.GetControllerOf(task)
	entryID := task.Annotations[TeammateEntryAnnotation]
	if owner == nil || !isTeammateOwner(*owner) || len(teammateOwners(task)) != 1 || entryID == "" {
		return ctrladmission.Denied("a Teammate turn requires one controlling Teammate owner and an entry ID")
	}
	if v.reader == nil || v.config.TeammateTurns == nil {
		return ctrladmission.Denied("Teammate turn evidence is unavailable")
	}
	teammate := &corev1alpha1.Teammate{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: owner.Name}, teammate); err != nil {
		return admissionReadError("read turn Teammate", err)
	}
	if teammate.UID != owner.UID || !teammate.DeletionTimestamp.IsZero() || teammate.Spec.Suspend {
		return ctrladmission.Denied("the turn's Teammate was replaced, is deleting, or is suspended")
	}
	if task.Labels[TeammateLabel] != labels.SelectorValue(teammate.Name) {
		return ctrladmission.Denied("the turn label does not name its Teammate")
	}
	if !isTeammateTurnSpec(namespace, task, teammate) {
		return ctrladmission.Denied("a Teammate turn must be an unscheduled agent Task for its Teammate's Agent without a Session or prior Task")
	}

	scope := storagev1.TeammateScope{Namespace: namespace, UID: string(teammate.UID)}
	claim, err := v.config.TeammateTurns.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{
		TeammateScope: scope, Action: teammateInspectAction,
	})
	if err != nil {
		return teammateEvidenceError("inspect Teammate claim", err)
	}
	if claim.State != teammateClaimHeld {
		return ctrladmission.Denied("the Teammate does not hold its Agent and ServiceAccount")
	}
	if response := v.verifyClaimedResources(ctx, namespace, teammate, claim); !response.Allowed {
		return response
	}

	scope.Issuer, scope.Subject, scope.Generation = teammate.Spec.Owner.Issuer, teammate.Spec.Owner.Subject, claim.Generation
	turn, err := v.config.TeammateTurns.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: teammateInspectAction, EntryID: entryID,
	})
	if err != nil {
		return teammateEvidenceError("inspect Teammate turn", err)
	}
	if turn.State != teammateTurnClaimed || turn.EntryID != entryID || turn.TaskName == "" || turn.TaskName != task.Name ||
		turn.StopGeneration != claim.StopGeneration {
		return ctrladmission.Denied("the Teammate has no claimed entry for this turn Task")
	}
	return ctrladmission.Allowed("Teammate turn matches its claimed entry")
}

func (v *TaskProvenanceValidator) verifyClaimedResources(
	ctx context.Context,
	namespace string,
	teammate *corev1alpha1.Teammate,
	claim storagev1.TeammateClaim,
) ctrladmission.Response {
	agent := &corev1alpha1.Agent{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: teammate.Spec.AgentRef.Name}, agent); err != nil {
		return admissionReadError("read turn Agent", err)
	}
	account := &corev1.ServiceAccount{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: teammate.Spec.ServiceAccountName}, account); err != nil {
		return admissionReadError("read turn ServiceAccount", err)
	}
	if !liveAndDedicated(agent) || string(agent.UID) != claim.AgentUID ||
		!liveAndDedicated(account) || string(account.UID) != claim.ServiceAccountUID {
		return ctrladmission.Denied("the Teammate's Agent or ServiceAccount no longer matches its claim")
	}
	return ctrladmission.Allowed("Teammate resources match their claim")
}

func isTeammateTurnSpec(namespace string, task *corev1alpha1.Task, teammate *corev1alpha1.Teammate) bool {
	spec := task.Spec
	return spec.Type == corev1alpha1.TaskTypeAgent && spec.SessionRef == nil && spec.Schedule == "" && spec.PriorTaskRef == nil &&
		spec.AgentRef != nil && spec.AgentRef.Name == teammate.Spec.AgentRef.Name &&
		requestNamespace(spec.AgentRef.Namespace, namespace) == namespace
}

func teammateEvidenceError(operation string, err error) ctrladmission.Response {
	if errors.Is(err, storagev1.ErrNotFound) {
		return ctrladmission.Denied(operation + ": no such record")
	}
	return ctrladmission.Errored(http.StatusInternalServerError, fmt.Errorf("%s: %w", operation, err))
}

func teammateProvenanceFields(task *corev1alpha1.Task) []string {
	fields := presentManagedMapFields(fieldMetadataLabels, task.Labels, []string{TeammateLabel})
	fields = append(fields, presentManagedMapFields(fieldMetadataAnnotations, task.Annotations, []string{TeammateEntryAnnotation})...)
	if len(teammateOwners(task)) > 0 {
		fields = append(fields, "metadata.ownerReferences")
	}
	return fields
}

func changedTeammateProvenanceFields(oldTask, newTask *corev1alpha1.Task, cleanupController bool) []string {
	fields := changedManagedMapFields(fieldMetadataLabels, oldTask.Labels, newTask.Labels, []string{TeammateLabel})
	fields = append(fields, changedManagedMapFields(fieldMetadataAnnotations, oldTask.Annotations, newTask.Annotations,
		[]string{TeammateEntryAnnotation})...)
	owners := teammateOwners(newTask)
	if !reflect.DeepEqual(teammateOwners(oldTask), owners) && (!cleanupController || len(owners) > 0) {
		fields = append(fields, "metadata.ownerReferences")
	}
	return fields
}

func teammateOwners(task *corev1alpha1.Task) []metav1.OwnerReference {
	var owners []metav1.OwnerReference
	for _, owner := range task.OwnerReferences {
		if isTeammateOwner(owner) {
			owner.BlockOwnerDeletion = nil
			owners = append(owners, owner)
		}
	}
	return owners
}

func isTeammateOwner(owner metav1.OwnerReference) bool {
	groupVersion, err := schema.ParseGroupVersion(owner.APIVersion)
	return err == nil && groupVersion.Group == corev1alpha1.GroupVersion.Group && owner.Kind == teammateKind
}
