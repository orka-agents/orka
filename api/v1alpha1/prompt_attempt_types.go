/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// PromptAttemptExecutionState is the durable prompt execution state.
// +kubebuilder:validation:Enum=Queued;Reserved;SessionStarting;Planned;Submitting;SubmittedUnknown;Accepted;Running;Settling;Succeeded;Failed;Cancelled;OutcomeUnknown
type PromptAttemptExecutionState string

// PromptAttemptDeliveryState is the durable delivery state for one prompt.
// +kubebuilder:validation:Enum=NotRequested;Validating;Preparing;Prepared;Publishing;Verifying;VerifiedExact;DeliveredSuperseded;ReadValidated;NoChange;CancelledBeforePublish;ReadOnlyWorkspaceModified;DeliveryConflict;CredentialBlocked;PublicationOutcomeUnknown
type PromptAttemptDeliveryState string

// PromptCredentialBinding freezes one role-specific Secret identity without
// storing credential material.
// +kubebuilder:validation:XValidation:rule="has(self.scheme) || (!has(self.materialFingerprint) && !has(self.authority))",message="materialFingerprint and authority require a binding scheme"
type PromptCredentialBinding struct {
	// +kubebuilder:validation:Enum=SourceRead;TargetRead;TargetWrite;Forge;CommitSign
	Role string `json:"role"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Namespace string `json:"namespace"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretKey string `json:"secretKey"`

	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretUID string `json:"secretUid"`

	// ResourceVersion is the Secret version read when the attempt was queued.
	// A binding without a scheme requires this exact version on every use. A
	// binding with a scheme but no materialFingerprint requires it too, except
	// that a bearer role also accepts a new value bound to its unchanged
	// verified authority.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	ResourceVersion string `json:"resourceVersion"`

	// Scheme specifies how the binding is verified. Bindings without a scheme
	// require the exact resourceVersion.
	// +optional
	// +kubebuilder:validation:Enum=v1
	Scheme string `json:"scheme,omitempty"`

	// MaterialFingerprint is a keyed, non-reversible fingerprint of the
	// credential value under a controller-held key. A rewrite of the Secret
	// with the same value keeps the same fingerprint.
	// +optional
	// +kubebuilder:validation:Pattern=`^hmac-sha256:[a-f0-9]{64}$`
	MaterialFingerprint string `json:"materialFingerprint,omitempty"`

	// Authority is the verified orka.ai/credential-authority annotation of the
	// Secret when the attempt was queued. A bearer credential may later carry
	// different material only if the annotation is unchanged and the Secret's
	// orka-credential-binding key binds the new material to it.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Authority string `json:"authority,omitempty"`
}

// PromptAttemptSpec is the immutable identity and request binding for one
// Task prompt attempt.
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="prompt attempt spec is immutable"
// +kubebuilder:validation:XValidation:rule="has(self.bindingDigest) == has(self.snapshotDigest)",message="bindingDigest and snapshotDigest must be recorded together"
type PromptAttemptSpec struct {
	// ID is the canonical DurableControlStore prompt-attempt ID.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	ID string `json:"id"`

	// TaskUID is the immutable Kubernetes UID of the Task.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	TaskUID string `json:"taskUid"`

	// Attempt is the one-based Task attempt number.
	// +kubebuilder:validation:Minimum=1
	Attempt int64 `json:"attempt"`

	// PromptID is the immutable prompt identity within the attempt.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=1024
	PromptID string `json:"promptId"`

	// RequestDigest binds the prompt identity to exact canonical input.
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	RequestDigest string `json:"requestDigest"`

	// BindingDigest identifies the immutable Task-lifetime v2 execution
	// binding. It is optional only so existing v2 records remain readable;
	// all PromptAttempts newly created through DurableControlStore require it.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	BindingDigest string `json:"bindingDigest,omitempty"`

	// SnapshotDigest identifies the immutable encrypted execution snapshot.
	// It is optional only so existing v2 records remain readable; all
	// PromptAttempts newly created through DurableControlStore require it.
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	SnapshotDigest string `json:"snapshotDigest,omitempty"`

	// CredentialBindings is the immutable, role-separated Secret identity set.
	// +optional
	// +listType=map
	// +listMapKey=role
	// +kubebuilder:validation:MaxItems=5
	CredentialBindings []PromptCredentialBinding `json:"credentialBindings,omitempty"`
}

// PromptAttemptStatus holds the exact execution and delivery state machines.
// +kubebuilder:validation:XValidation:rule="!has(self.executionState) || self.executionState != 'OutcomeUnknown' || (has(self.outcomeMarker) && size(self.outcomeMarker) > 0)",message="OutcomeUnknown requires an explicit outcome marker"
type PromptAttemptStatus struct {
	// SessionUID is immutable after first binding.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	SessionUID string `json:"sessionUid,omitempty"`

	// SessionLeaseGeneration is immutable after first binding.
	// +optional
	// +kubebuilder:validation:Minimum=1
	SessionLeaseGeneration int64 `json:"sessionLeaseGeneration,omitempty"`

	// RuntimeInstanceID is immutable after first binding.
	// +optional
	// +kubebuilder:validation:MaxLength=1024
	RuntimeInstanceID string `json:"runtimeInstanceId,omitempty"`

	// +optional
	ExecutionState PromptAttemptExecutionState `json:"executionState,omitempty"`

	// +optional
	DeliveryState PromptAttemptDeliveryState `json:"deliveryState,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxLength=16384
	TerminalReason string `json:"terminalReason,omitempty"`

	// +optional
	// +kubebuilder:validation:MaxLength=16384
	OutcomeMarker string `json:"outcomeMarker,omitempty"`

	ControlRecordMutationStatus `json:",inline"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=pattempt
// +kubebuilder:printcolumn:name="Execution",type=string,JSONPath=`.status.executionState`
// +kubebuilder:printcolumn:name="Delivery",type=string,JSONPath=`.status.deliveryState`
// +kubebuilder:printcolumn:name="Attempt",type=integer,JSONPath=`.spec.attempt`
// +kubebuilder:printcolumn:name="Version",type=integer,JSONPath=`.status.version`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// PromptAttempt is the Kubernetes-authoritative prompt execution and delivery
// control record.
type PromptAttempt struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   PromptAttemptSpec   `json:"spec"`
	Status PromptAttemptStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// PromptAttemptList contains a list of PromptAttempt.
type PromptAttemptList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []PromptAttempt `json:"items"`
}

func init() {
	SchemeBuilder.Register(&PromptAttempt{}, &PromptAttemptList{})
}
