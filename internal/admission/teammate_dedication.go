package admission

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	gatewayv1alpha1 "github.com/orka-agents/orka/api/gateway/v1alpha1"
	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	agentKind          = "Agent"
	serviceAccountKind = "ServiceAccount"
)

type TeammateDedicationValidator struct {
	decoder ctrladmission.Decoder
}

func (v *TeammateDedicationValidator) Handle(_ context.Context, req ctrladmission.Request) ctrladmission.Response {
	if (req.SubResource != "" && req.SubResource != statusSubresource) ||
		(req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
		return ctrladmission.Allowed("not a Teammate dedication write")
	}
	object, err := v.decode(req.Resource.Resource, req.Object)
	if err != nil {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode Teammate dedication: %w", err))
	}
	mark, marked := object.GetAnnotations()[TeammateOnlyAnnotation]
	if req.Operation == admissionv1.Update {
		previous, err := v.decode(req.Resource.Resource, req.OldObject)
		if err != nil {
			return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode old Teammate dedication: %w", err))
		}
		previousMark, previouslyMarked := previous.GetAnnotations()[TeammateOnlyAnnotation]
		if marked != previouslyMarked || mark != previousMark {
			return ctrladmission.Denied(TeammateOnlyAnnotation + " is fixed at creation; create a new object instead")
		}
	} else if marked && mark != teammateOnlyValue {
		return ctrladmission.Denied(TeammateOnlyAnnotation + ` accepts only "true"`)
	}
	if account, ok := object.(*corev1.ServiceAccount); ok && dedicatedToTeammate(account) && mountsTokenByDefault(account) {
		return ctrladmission.Denied("a ServiceAccount dedicated to a Teammate must set automountServiceAccountToken to false")
	}
	return ctrladmission.Allowed("Teammate dedication is unchanged")
}

func (v *TeammateDedicationValidator) decode(resource string, raw runtime.RawExtension) (client.Object, error) {
	var object client.Object
	switch resource {
	case "agents":
		object = &corev1alpha1.Agent{}
	case "serviceaccounts":
		object = &corev1.ServiceAccount{}
	default:
		return nil, fmt.Errorf("unsupported resource %q", resource)
	}
	return object, v.decoder.DecodeRaw(raw, object)
}

type TeammateReferenceValidator struct {
	reader client.Reader
}

func (v *TeammateReferenceValidator) Handle(ctx context.Context, req ctrladmission.Request) ctrladmission.Response {
	if req.SubResource != "" || (req.Operation != admissionv1.Create && req.Operation != admissionv1.Update) {
		return ctrladmission.Allowed("not a producer reference write")
	}
	references, err := producerReferences(req.Resource.Resource, req.Namespace, req.Object.Raw)
	if err != nil {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode producer references: %w", err))
	}
	var previous []dedicatedReference
	if req.Operation == admissionv1.Update {
		previous, err = producerReferences(req.Resource.Resource, req.Namespace, req.OldObject.Raw)
		if err != nil {
			return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode old producer references: %w", err))
		}
	}
	return refuseDedicatedReferences(ctx, v.reader, references, previous)
}

type dedicatedReference struct {
	kind string
	key  client.ObjectKey
}

func producerReferences(resource, namespace string, raw []byte) ([]dedicatedReference, error) {
	switch resource {
	case "repositorymonitors":
		monitor := &corev1alpha1.RepositoryMonitor{}
		if err := json.Unmarshal(raw, monitor); err != nil {
			return nil, err
		}
		agents := monitor.Spec.Agents
		return agentReferences(namespace, agents.Reviewer, agents.Triager, agents.Researcher,
			agents.Planner, agents.Repairer, agents.Implementer), nil
	case "repositoryscans":
		scan := &corev1alpha1.RepositoryScan{}
		if err := json.Unmarshal(raw, scan); err != nil {
			return nil, err
		}
		return agentReferences(namespace, &scan.Spec.AnalysisAgentRef, scan.Spec.ScoutAgentRef,
			scan.Spec.ValidationAgentRef, scan.Spec.PatchAgentRef), nil
	case "gatewaybindings":
		binding := &gatewayv1alpha1.GatewayBinding{}
		if err := json.Unmarshal(raw, binding); err != nil {
			return nil, err
		}
		return agentReferences(namespace, &corev1alpha1.AgentReference{Name: binding.Spec.AgentRef.Name}), nil
	case "outboundaccesspolicies":
		policy := &corev1alpha1.OutboundAccessPolicy{}
		if err := json.Unmarshal(raw, policy); err != nil {
			return nil, err
		}
		return tokenSourceReferences(namespace, policy.Spec.Direct), nil
	default:
		return nil, fmt.Errorf("unsupported resource %q", resource)
	}
}

func agentReferences(namespace string, agents ...*corev1alpha1.AgentReference) []dedicatedReference {
	references := make([]dedicatedReference, 0, len(agents))
	for _, agent := range agents {
		if agent == nil || strings.TrimSpace(agent.Name) == "" {
			continue
		}
		references = append(references, dedicatedReference{kind: agentKind, key: client.ObjectKey{
			Namespace: requestNamespace(agent.Namespace, namespace), Name: strings.TrimSpace(agent.Name),
		}})
	}
	return references
}

func tokenSourceReferences(namespace string, direct *corev1alpha1.DirectOutboundAccess) []dedicatedReference {
	if direct == nil {
		return nil
	}
	var references []dedicatedReference
	for _, source := range []*corev1alpha1.OutboundTokenSource{&direct.Subject, direct.Actor} {
		if source == nil || source.ServiceAccountRef == nil {
			continue
		}
		references = append(references, dedicatedReference{kind: serviceAccountKind, key: client.ObjectKey{
			Namespace: namespace, Name: source.ServiceAccountRef.Name,
		}})
	}
	return references
}

func refuseDedicatedReferences(
	ctx context.Context,
	reader client.Reader,
	references, previous []dedicatedReference,
) ctrladmission.Response {
	for _, reference := range references {
		if slices.Contains(previous, reference) {
			continue
		}
		dedicated, err := referenceIsDedicated(ctx, reader, reference)
		if err != nil {
			return ctrladmission.Errored(http.StatusInternalServerError,
				fmt.Errorf("read %s dedication: %w", reference.kind, err))
		}
		if dedicated {
			return ctrladmission.Denied(fmt.Sprintf("InUse: %s %s is dedicated to a Teammate", reference.kind, reference.key))
		}
	}
	return ctrladmission.Allowed("no new reference to a dedicated object")
}

func referenceIsDedicated(ctx context.Context, reader client.Reader, reference dedicatedReference) (bool, error) {
	if reader == nil {
		return false, errors.New("live admission reader is unavailable")
	}
	var object client.Object = &corev1alpha1.Agent{}
	if reference.kind == serviceAccountKind {
		object = &corev1.ServiceAccount{}
	}
	if err := reader.Get(ctx, reference.key, object); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return dedicatedToTeammate(object), nil
}

type TeammateIdentityValidator struct {
	reader      client.Reader
	controllers ExecutionModeConfig
}

func (v *TeammateIdentityValidator) Handle(ctx context.Context, req ctrladmission.Request) ctrladmission.Response {
	username := req.UserInfo.Username
	if v.controllers.controller(username) || isKubernetesCleanupController(username) {
		return ctrladmission.Allowed("caller is a trusted controller")
	}
	account, isAccount := strings.CutPrefix(username, "system:serviceaccount:")
	namespace, name, qualified := strings.Cut(account, ":")
	if !isAccount || !qualified {
		return ctrladmission.Allowed("caller is not a ServiceAccount")
	}
	dedicated, err := v.callerIsDedicated(ctx, client.ObjectKey{Namespace: namespace, Name: name})
	if apierrors.IsNotFound(err) {
		return ctrladmission.Denied("the calling ServiceAccount no longer exists")
	}
	if err != nil {
		return ctrladmission.Errored(http.StatusInternalServerError, fmt.Errorf("read calling ServiceAccount: %w", err))
	}
	if dedicated {
		return ctrladmission.Denied("a ServiceAccount dedicated to a Teammate may not write Orka resources")
	}
	return ctrladmission.Allowed("caller is not dedicated to a Teammate")
}

func (v *TeammateIdentityValidator) callerIsDedicated(ctx context.Context, key client.ObjectKey) (bool, error) {
	if v.reader == nil {
		return false, errors.New("live admission reader is unavailable")
	}
	account := &corev1.ServiceAccount{}
	if err := v.reader.Get(ctx, key, account); err != nil {
		return false, err
	}
	return dedicatedToTeammate(account), nil
}
