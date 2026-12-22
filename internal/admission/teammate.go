package admission

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"

	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	ctrladmission "sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	TeammateWebhookPath           = "/validate-core-orka-ai-v1alpha1-teammate"
	TeammateDedicationWebhookPath = "/validate-core-orka-ai-v1alpha1-teammate-dedication"
	TeammateReferenceWebhookPath  = "/validate-core-orka-ai-v1alpha1-teammate-reference"
	TeammateIdentityWebhookPath   = "/validate-core-orka-ai-v1alpha1-teammate-identity"

	TeammateLabel           = "orka.ai/teammate"
	TeammateEntryAnnotation = "orka.ai/teammate-entry"
	TeammateOnlyAnnotation  = "orka.ai/teammate-only"

	teammateOnlyValue = "true"
)

type TeammateOwnerRegistry interface {
	TeammateOwnerEnrolled(ctx context.Context, issuer, subject string) (bool, error)
}

type TeammateAdmissionConfig struct {
	ControllerUsernames []string
	Owners              TeammateOwnerRegistry
}

func RegisterTeammateWebhooks(
	server webhook.Server,
	scheme *runtime.Scheme,
	reviews client.Writer,
	reader client.Reader,
	config TeammateAdmissionConfig,
) {
	decoder := ctrladmission.NewDecoder(scheme)
	controllers := ExecutionModeConfig{ControllerUsernames: config.ControllerUsernames}.normalized()
	server.Register(TeammateWebhookPath, &ctrladmission.Webhook{Handler: &TeammateValidator{
		decoder: decoder, reviews: reviews, reader: reader, owners: config.Owners, controllers: controllers,
	}})
	server.Register(TeammateDedicationWebhookPath, &ctrladmission.Webhook{Handler: &TeammateDedicationValidator{
		decoder: decoder,
	}})
	server.Register(TeammateReferenceWebhookPath, &ctrladmission.Webhook{Handler: &TeammateReferenceValidator{
		reader: reader,
	}})
	server.Register(TeammateIdentityWebhookPath, &ctrladmission.Webhook{Handler: &TeammateIdentityValidator{
		reader: reader, controllers: controllers,
	}})
}

type TeammateValidator struct {
	decoder     ctrladmission.Decoder
	reviews     client.Writer
	reader      client.Reader
	owners      TeammateOwnerRegistry
	controllers ExecutionModeConfig
}

func (v *TeammateValidator) Handle(ctx context.Context, req ctrladmission.Request) ctrladmission.Response {
	if req.Operation != admissionv1.Create && req.Operation != admissionv1.Update {
		return ctrladmission.Allowed("not a Teammate write")
	}
	controller := v.controllers.controller(req.UserInfo.Username)
	if req.SubResource == statusSubresource {
		if !controller {
			return ctrladmission.Denied("only the Orka controller may write Teammate status")
		}
		return ctrladmission.Allowed("authorized controller owns Teammate status")
	}
	teammate := &corev1alpha1.Teammate{}
	if err := v.decoder.Decode(req, teammate); err != nil {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode Teammate: %w", err))
	}
	if req.Operation == admissionv1.Create {
		return v.admitSpec(ctx, req, teammate)
	}
	previous := &corev1alpha1.Teammate{}
	if err := v.decoder.DecodeRaw(req.OldObject, previous); err != nil {
		return ctrladmission.Errored(http.StatusBadRequest, fmt.Errorf("decode old Teammate: %w", err))
	}
	if !controller {
		if !reflect.DeepEqual(previous.Status, teammate.Status) {
			return ctrladmission.Denied("only the Orka controller may write Teammate status")
		}
		if removesOrkaFinalizer(previous.Finalizers, teammate.Finalizers) {
			return ctrladmission.Denied("only the Orka controller may remove a Teammate cleanup finalizer")
		}
	}
	if fields := changedTeammateIdentityFields(previous, teammate); len(fields) > 0 {
		return ctrladmission.Denied("Teammate identity is immutable: " + strings.Join(fields, ", "))
	}
	if reflect.DeepEqual(previous.Spec, teammate.Spec) {
		return ctrladmission.Allowed("Teammate spec is unchanged")
	}
	if changesOnlySuspend(previous, teammate) && (teammate.Spec.Suspend || controller) {
		return ctrladmission.Allowed("Teammate suspension does not depend on its references")
	}
	if !teammate.DeletionTimestamp.IsZero() {
		return ctrladmission.Denied("a deleting Teammate accepts no spec change except suspension")
	}
	return v.admitSpec(ctx, req, teammate)
}

func (v *TeammateValidator) admitSpec(
	ctx context.Context,
	req ctrladmission.Request,
	teammate *corev1alpha1.Teammate,
) ctrladmission.Response {
	namespace := requestNamespace(req.Namespace, teammate.Namespace)
	if response := v.verifyOwner(ctx, teammate); !response.Allowed {
		return response
	}
	for _, access := range []authorizationv1.ResourceAttributes{
		{
			Verb: "use", Group: corev1alpha1.GroupVersion.Group, Version: corev1alpha1.GroupVersion.Version,
			Resource: "agents", Namespace: namespace, Name: teammate.Spec.AgentRef.Name,
		},
		{
			Verb: "impersonate", Version: "v1",
			Resource: "serviceaccounts", Namespace: namespace, Name: teammate.Spec.ServiceAccountName,
		},
	} {
		if err := v.authorize(ctx, access, req.UserInfo); err != nil {
			return ctrladmission.Denied("Teammate reference authorization failed: " + err.Error())
		}
	}
	return v.verifyReferences(ctx, namespace, teammate)
}

func (v *TeammateValidator) verifyOwner(ctx context.Context, teammate *corev1alpha1.Teammate) ctrladmission.Response {
	owner := teammate.Spec.Owner
	for _, value := range []string{owner.Issuer, owner.Subject} {
		if value == "" || strings.TrimSpace(value) != value {
			return ctrladmission.Denied("Teammate owner requires an exact issuer and subject")
		}
	}
	if v.owners == nil {
		return ctrladmission.Denied("Teammate owner registry is unavailable")
	}
	enrolled, err := v.owners.TeammateOwnerEnrolled(ctx, owner.Issuer, owner.Subject)
	if err != nil {
		return ctrladmission.Errored(http.StatusInternalServerError, fmt.Errorf("read Teammate owner enrollment: %w", err))
	}
	if !enrolled {
		return ctrladmission.Denied("Teammate owner is not enrolled as a personal account")
	}
	return ctrladmission.Allowed("Teammate owner is enrolled")
}

func (v *TeammateValidator) authorize(
	ctx context.Context,
	access authorizationv1.ResourceAttributes,
	caller authenticationv1.UserInfo,
) error {
	if v.reviews == nil {
		return errors.New("access review client is unavailable")
	}
	if access.Namespace == "" || access.Name == "" || caller.Username == "" {
		return fmt.Errorf("%s %s requires a caller, namespace, and name", access.Verb, access.Resource)
	}
	extra := make(map[string]authorizationv1.ExtraValue, len(caller.Extra))
	for key, values := range caller.Extra {
		extra[key] = slices.Clone(authorizationv1.ExtraValue(values))
	}
	review := &authorizationv1.SubjectAccessReview{Spec: authorizationv1.SubjectAccessReviewSpec{
		User: caller.Username, UID: caller.UID, Groups: slices.Clone(caller.Groups), Extra: extra,
		ResourceAttributes: &access,
	}}
	if err := v.reviews.Create(ctx, review); err != nil {
		return fmt.Errorf("review %s on %s: %w", access.Verb, access.Resource, err)
	}
	if !review.Status.Allowed || review.Status.Denied || review.Status.EvaluationError != "" {
		return fmt.Errorf("caller may not %s %s %s/%s", access.Verb, access.Resource, access.Namespace, access.Name)
	}
	return nil
}

func (v *TeammateValidator) verifyReferences(
	ctx context.Context,
	namespace string,
	teammate *corev1alpha1.Teammate,
) ctrladmission.Response {
	if v.reader == nil {
		return ctrladmission.Errored(http.StatusInternalServerError, errors.New("live admission reader is unavailable"))
	}
	spec := teammate.Spec
	agent := &corev1alpha1.Agent{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.AgentRef.Name}, agent); err != nil {
		return admissionReadError("read Teammate Agent", err)
	}
	account := &corev1.ServiceAccount{}
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: spec.ServiceAccountName}, account); err != nil {
		return admissionReadError("read Teammate ServiceAccount", err)
	}
	if !liveAndDedicated(agent) {
		return ctrladmission.Denied("InUse: the Agent must be live and created with " + TeammateOnlyAnnotation)
	}
	if !liveAndDedicated(account) {
		return ctrladmission.Denied("InUse: the ServiceAccount must be live and created with " + TeammateOnlyAnnotation)
	}
	if mountsTokenByDefault(account) {
		return ctrladmission.Denied("the Teammate ServiceAccount must set automountServiceAccountToken to false")
	}

	charter := &corev1.ConfigMap{}
	reference := spec.Charter.ConfigMapRef
	if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: reference.Name}, charter); err != nil {
		return admissionReadError("read Teammate charter", err)
	}
	digest, found := configMapKeyDigest(charter, reference.Key)
	if !found {
		return ctrladmission.Denied("the Teammate charter ConfigMap has no such key")
	}
	if digest != spec.Charter.Digest {
		return ctrladmission.Denied("the Teammate charter digest does not match the referenced content")
	}

	for _, name := range spec.Purview.Monitors {
		monitor := &corev1alpha1.RepositoryMonitor{}
		if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, monitor); err != nil {
			return admissionReadError("read purview RepositoryMonitor "+name, err)
		}
	}
	for _, name := range spec.Purview.Tools {
		tool := &corev1alpha1.Tool{}
		if err := v.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, tool); err != nil {
			return admissionReadError("read purview Tool "+name, err)
		}
		if tool.Spec.BrokeredToolClass != corev1alpha1.AgentRuntimeBrokeredToolClassRead {
			return ctrladmission.Denied("purview Tool " + name + " must declare brokeredToolClass read")
		}
	}
	return ctrladmission.Allowed("Teammate references verified")
}

func changedTeammateIdentityFields(previous, teammate *corev1alpha1.Teammate) []string {
	fields := []string{}
	if !reflect.DeepEqual(previous.Spec.Owner, teammate.Spec.Owner) {
		fields = append(fields, "spec.owner")
	}
	if !reflect.DeepEqual(previous.Spec.AgentRef, teammate.Spec.AgentRef) {
		fields = append(fields, "spec.agentRef")
	}
	if previous.Spec.ServiceAccountName != teammate.Spec.ServiceAccountName {
		fields = append(fields, "spec.serviceAccountName")
	}
	return fields
}

func changesOnlySuspend(previous, teammate *corev1alpha1.Teammate) bool {
	spec := previous.Spec
	spec.Suspend = teammate.Spec.Suspend
	return reflect.DeepEqual(spec, teammate.Spec)
}

func removesOrkaFinalizer(previous, current []string) bool {
	return slices.ContainsFunc(previous, func(finalizer string) bool {
		domain, _, qualified := strings.Cut(finalizer, "/")
		orkaOwned := qualified && (domain == "orka.ai" || strings.HasSuffix(domain, ".orka.ai"))
		return orkaOwned && !slices.Contains(current, finalizer)
	})
}

func configMapKeyDigest(configMap *corev1.ConfigMap, key string) (string, bool) {
	text, found := configMap.Data[key]
	if !found {
		return "", false
	}
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:]), true
}

func dedicatedToTeammate(object metav1.Object) bool {
	return object.GetAnnotations()[TeammateOnlyAnnotation] == teammateOnlyValue
}

func liveAndDedicated(object metav1.Object) bool {
	return object.GetDeletionTimestamp().IsZero() && dedicatedToTeammate(object)
}

func mountsTokenByDefault(account *corev1.ServiceAccount) bool {
	return account.AutomountServiceAccountToken == nil || *account.AutomountServiceAccountToken
}
