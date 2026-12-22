/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"k8s.io/apimachinery/pkg/api/equality"
	apivalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
)

const (
	TeammateOnlyAnnotation      = "orka.ai/teammate-only"
	TeammateOnlyAnnotationValue = "true"

	TeammateConditionReady     = "Ready"
	TeammateConditionSuspended = "Suspended"

	TeammateReasonReady                 = "Ready"
	TeammateReasonInUse                 = "InUse"
	TeammateReasonReferenceNotResolved  = "ReferenceNotResolved"
	TeammateReasonReferenceChanged      = "ReferenceChanged"
	TeammateReasonCharterDigestMismatch = "CharterDigestMismatch"
	TeammateReasonOwnerNotEnrolled      = "OwnerNotEnrolled"
	TeammateReasonStoreUnsupported      = "StoreUnsupported"
	TeammateReasonRuntimeIncompatible   = "RuntimeIncompatible"
	TeammateReasonSuspending            = "Suspending"
	TeammateReasonSuspended             = "Suspended"
	TeammateReasonResumed               = "Resumed"

	DefaultTeammateMaxMessagesPerSenderPerHour int32 = 30
	DefaultTeammateMaxTurnsPerHour             int32 = 6
	DefaultTeammateMaxTurnsPerDay              int32 = 48
	DefaultTeammateRotateAtMessages            int32 = 40
	DefaultTeammateRetainEpochs                int32 = 4

	DefaultTeammateTimeZone    = "UTC"
	DefaultTeammateTurnTimeout = 15 * time.Minute
	DefaultTeammateMaxAge      = 168 * time.Hour

	teammateMaxNameLength        = 63
	teammateMaxDisplayNameLength = 128
	teammateMaxIdentityLength    = 512
	teammateMaxUsernameLength    = 256
	teammateMaxScheduleLength    = 128
	teammateMaxTimeZoneLength    = 64
	teammateMaxMonitors          = 32
	teammateMaxTools             = 64
	teammateMaxEvents            = 8
)

var (
	teammateIssuerPattern   = regexp.MustCompile(`^[^\s]+$`)
	teammateDigestPattern   = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
	teammateSchedulePattern = regexp.MustCompile(`^[0-9A-Za-z*/,?-]+( +[0-9A-Za-z*/,?-]+){4}$`)
	teammateTimeZonePattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
	teammateScheduleParser  = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)
)

// TeammateReserved is the shape of a field reserved for a later release. Every
// value is rejected, so a request never appears to grant unsupported authority.
type TeammateReserved struct{}

// TeammateOwner is the verified person who owns a Teammate.
type TeammateOwner struct {
	// Issuer is the identity issuer that verifies the owner.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^[^\s]+$`
	Issuer string `json:"issuer"`

	// Subject is the issuer-scoped stable subject identifier.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	Subject string `json:"subject"`

	// Username is shown to people. It never establishes ownership.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Username string `json:"username,omitempty"`
}

// TeammateAgentReference names an Agent in the Teammate's namespace.
type TeammateAgentReference struct {
	// Name is the Agent name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`
}

// TeammateConfigMapReference selects one key of a ConfigMap in the Teammate's
// namespace.
type TeammateConfigMapReference struct {
	// Name is the ConfigMap name.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Name string `json:"name"`

	// Key is the ConfigMap key that holds the charter.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[-._a-zA-Z0-9]+$`
	// +kubebuilder:validation:XValidation:rule="self != '.' && !self.startsWith('..')",message="key must be a valid ConfigMap key"
	Key string `json:"key"`
}

// TeammateCharter pins the instructions that explain what a Teammate should do.
type TeammateCharter struct {
	// ConfigMapRef selects the charter text.
	// +kubebuilder:validation:Required
	ConfigMapRef TeammateConfigMapReference `json:"configMapRef"`

	// Digest is the SHA-256 digest of the referenced bytes. A mismatch blocks
	// new turns.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MaxLength=71
	// +kubebuilder:validation:Pattern=`^sha256:[a-f0-9]{64}$`
	Digest string `json:"digest"`
}

// TeammateTurnWorkspace gives a turn read-only file tools on one checkout.
type TeammateTurnWorkspace struct {
	// Monitor names the RepositoryMonitor whose repository is checked out. It
	// must also be listed in spec.purview.monitors.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Monitor string `json:"monitor"`
}

// TeammatePurview bounds what a turn may read. An omitted list grants nothing.
// +kubebuilder:validation:XValidation:rule="!has(self.turnWorkspace) || (has(self.monitors) && self.turnWorkspace.monitor in self.monitors)",message="turnWorkspace.monitor must be listed in monitors"
// +kubebuilder:validation:XValidation:rule="!has(self.taskTemplates)",message="purview.taskTemplates is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.maxActiveTasks)",message="purview.maxActiveTasks is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.commitAuthor)",message="purview.commitAuthor is reserved and must not be set"
type TeammatePurview struct {
	// Monitors lists the RepositoryMonitors in the same namespace that a turn
	// may read.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +listType=set
	// +optional
	Monitors []string `json:"monitors,omitempty"`

	// Tools lists the brokered Tools classified read that a turn may call.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MinLength=1
	// +kubebuilder:validation:items:MaxLength=253
	// +kubebuilder:validation:items:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	// +listType=set
	// +optional
	Tools []string `json:"tools,omitempty"`

	// TurnWorkspace selects the one checkout a turn may read files from.
	// +optional
	TurnWorkspace *TeammateTurnWorkspace `json:"turnWorkspace,omitempty"`

	// TaskTemplates is reserved and must not be set.
	// +optional
	TaskTemplates *TeammateReserved `json:"taskTemplates,omitempty"`

	// MaxActiveTasks is reserved and must not be set.
	// +optional
	MaxActiveTasks *TeammateReserved `json:"maxActiveTasks,omitempty"`

	// CommitAuthor is reserved and must not be set.
	// +optional
	CommitAuthor *TeammateReserved `json:"commitAuthor,omitempty"`
}

// TeammateChannels bounds the messages a Teammate accepts.
// +kubebuilder:validation:XValidation:rule="!has(self.home)",message="channels.home is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.delegates)",message="channels.delegates is reserved and must not be set"
type TeammateChannels struct {
	// MaxMessagesPerSenderPerHour limits new messages accepted from one sender
	// in an hour. Defaults to 30.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=30
	// +optional
	MaxMessagesPerSenderPerHour *int32 `json:"maxMessagesPerSenderPerHour,omitempty"`

	// Home is reserved and must not be set.
	// +optional
	Home *TeammateReserved `json:"home,omitempty"`

	// Delegates is reserved and must not be set.
	// +optional
	Delegates *TeammateReserved `json:"delegates,omitempty"`
}

// TeammateEventSubscription approves one ServiceAccount to wake a Teammate with
// one type of event. The event is a private signal and carries no content.
type TeammateEventSubscription struct {
	// Name identifies the subscription. It is the only part of the event that
	// the Teammate sees.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Source is the exact event source to accept, as a lowercase DNS subdomain.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Source string `json:"source"`

	// Type is the exact event type to accept, as a lowercase DNS subdomain.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	Type string `json:"type"`

	// ServiceAccountName names the ServiceAccount in the Teammate's namespace
	// that may send the event. It also needs permission to create
	// teammates/events for this Teammate, and it must differ from
	// spec.serviceAccountName.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ServiceAccountName string `json:"serviceAccountName"`

	// ActiveUntil is when the subscription stops accepting events. A past time
	// disables it.
	// +kubebuilder:validation:Required
	ActiveUntil metav1.Time `json:"activeUntil"`
}

// TeammateWake configures scheduled and event wakes and bounds turns.
type TeammateWake struct {
	// Schedule is a five-field cron expression for scheduled wakes. When
	// omitted, only messages and subscribed events wake the Teammate.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[0-9A-Za-z*/,?-]+( +[0-9A-Za-z*/,?-]+){4}$`
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// TimeZone is the IANA time zone for the schedule. Defaults to UTC.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`
	// +kubebuilder:validation:XValidation:rule="self != 'Local'",message="timeZone must name an IANA time zone"
	// +kubebuilder:default=UTC
	// +optional
	TimeZone string `json:"timeZone,omitempty"`

	// Events lists the events that may wake the Teammate. When omitted, no
	// event wakes it.
	// +kubebuilder:validation:MaxItems=8
	// +kubebuilder:validation:XValidation:rule="self.all(a, self.exists_one(b, b.serviceAccountName == a.serviceAccountName && b.source == a.source && b.type == a.type))",message="events must not repeat a serviceAccountName, source and type"
	// +listType=map
	// +listMapKey=name
	// +optional
	Events []TeammateEventSubscription `json:"events,omitempty"`

	// MaxTurnsPerHour limits scheduled wakes, event wakes and handover turns in
	// an hour. Defaults to 6, which is also the most allowed.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=6
	// +kubebuilder:default=6
	// +optional
	MaxTurnsPerHour *int32 `json:"maxTurnsPerHour,omitempty"`

	// MaxTurnsPerDay limits scheduled wakes, event wakes and handover turns in
	// a day. Defaults to 48, which is also the most allowed.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=48
	// +kubebuilder:default=48
	// +optional
	MaxTurnsPerDay *int32 `json:"maxTurnsPerDay,omitempty"`

	// TurnTimeout bounds one turn. Defaults to 15m; at most 1h.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s') && duration(self) <= duration('1h')",message="turnTimeout must be positive and at most 1h"
	// +kubebuilder:default="15m"
	// +optional
	TurnTimeout *metav1.Duration `json:"turnTimeout,omitempty"`
}

// TeammateContinuity controls when a conversation starts a new epoch and how
// many earlier epochs keep their text.
type TeammateContinuity struct {
	// RotateAtMessages starts a new epoch after this many messages. Defaults
	// to 40.
	// +kubebuilder:validation:Minimum=2
	// +kubebuilder:validation:Maximum=1000
	// +kubebuilder:default=40
	// +optional
	RotateAtMessages *int32 `json:"rotateAtMessages,omitempty"`

	// MaxAge starts a new epoch when the current one reaches this age.
	// Defaults to 168h; between 1h and 8760h.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1h') && duration(self) <= duration('8760h')",message="maxAge must be between 1h and 8760h"
	// +kubebuilder:default="168h"
	// +optional
	MaxAge *metav1.Duration `json:"maxAge,omitempty"`

	// RetainEpochs is how many prior epochs keep their text. Defaults to 4.
	// Zero purges an epoch's text once it is no longer needed.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=4
	// +optional
	RetainEpochs *int32 `json:"retainEpochs,omitempty"`
}

// TeammateSpec defines one person's private, read-only Teammate.
// +kubebuilder:validation:XValidation:rule="self.owner == oldSelf.owner",message="owner is immutable; create a new Teammate for a different owner"
// +kubebuilder:validation:XValidation:rule="self.agentRef == oldSelf.agentRef",message="agentRef is immutable"
// +kubebuilder:validation:XValidation:rule="self.serviceAccountName == oldSelf.serviceAccountName",message="serviceAccountName is immutable"
// +kubebuilder:validation:XValidation:rule="!has(self.wake) || !has(self.wake.events) || self.wake.events.all(e, e.serviceAccountName != self.serviceAccountName)",message="wake.events must not name the Teammate's own serviceAccountName"
// +kubebuilder:validation:XValidation:rule="!has(self.autonomy)",message="autonomy is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.accountableFor)",message="accountableFor is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.identity)",message="identity is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.notify)",message="notify is reserved and must not be set"
// +kubebuilder:validation:XValidation:rule="!has(self.digest)",message="digest is reserved and must not be set"
type TeammateSpec struct {
	// DisplayName is the name shown to people.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	DisplayName string `json:"displayName,omitempty"`

	// Owner is the one person who may send and read messages. It is immutable.
	// +kubebuilder:validation:Required
	Owner TeammateOwner `json:"owner"`

	// AgentRef names the dedicated Agent that answers. It is immutable.
	// +kubebuilder:validation:Required
	AgentRef TeammateAgentReference `json:"agentRef"`

	// ServiceAccountName names the dedicated ServiceAccount whose permissions
	// bound monitor reads. It is immutable.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	ServiceAccountName string `json:"serviceAccountName"`

	// Charter pins the Teammate's instructions.
	// +kubebuilder:validation:Required
	Charter TeammateCharter `json:"charter"`

	// Purview bounds what a turn may read.
	// +optional
	Purview TeammatePurview `json:"purview,omitempty"`

	// Channels bounds accepted messages.
	// +kubebuilder:default={}
	// +optional
	Channels TeammateChannels `json:"channels,omitempty"`

	// Wake configures scheduled wakes, event wakes and turn limits.
	// +kubebuilder:default={}
	// +optional
	Wake TeammateWake `json:"wake,omitempty"`

	// Continuity controls conversation rotation and retention.
	// +kubebuilder:default={}
	// +optional
	Continuity TeammateContinuity `json:"continuity,omitempty"`

	// Suspend stops new turns, settles active work and drops pending wakes.
	// +kubebuilder:default=false
	// +optional
	Suspend bool `json:"suspend,omitempty"`

	// Autonomy is reserved and must not be set.
	// +optional
	Autonomy *TeammateReserved `json:"autonomy,omitempty"`

	// AccountableFor is reserved and must not be set.
	// +optional
	AccountableFor *TeammateReserved `json:"accountableFor,omitempty"`

	// Identity is reserved and must not be set.
	// +optional
	Identity *TeammateReserved `json:"identity,omitempty"`

	// Notify is reserved and must not be set.
	// +optional
	Notify *TeammateReserved `json:"notify,omitempty"`

	// Digest is reserved and must not be set.
	// +optional
	Digest *TeammateReserved `json:"digest,omitempty"`
}

// TeammateStatus reports observed state. It never authorizes a read, claim or
// write, and it never carries message text.
type TeammateStatus struct {
	// ObservedGeneration is the latest spec generation reflected in status.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Conditions describe the Teammate. Ready reports whether it can admit
	// messages and run turns. Suspended is True once a requested suspension has
	// drained.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// TeammateUID is the UID that clients send as a precondition with each
	// message.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	TeammateUID string `json:"teammateUID,omitempty"`

	// AgentUID is the UID of the claimed Agent.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	AgentUID string `json:"agentUID,omitempty"`

	// ServiceAccountUID is the UID of the claimed ServiceAccount.
	// +kubebuilder:validation:MaxLength=128
	// +optional
	ServiceAccountUID string `json:"serviceAccountUID,omitempty"`

	// ClaimGeneration is the generation of the exclusive resource claim.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ClaimGeneration int64 `json:"claimGeneration,omitempty"`

	// StopGeneration is the latest durable stop generation.
	// +kubebuilder:validation:Minimum=0
	// +optional
	StopGeneration int64 `json:"stopGeneration,omitempty"`

	// Epoch is the current conversation epoch number.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Epoch int64 `json:"epoch,omitempty"`

	// LastWakeTime is the nominal time of the latest admitted scheduled wake.
	// +optional
	LastWakeTime *metav1.Time `json:"lastWakeTime,omitempty"`

	// Queued is the number of entries waiting for a turn.
	// +kubebuilder:validation:Minimum=0
	// +optional
	Queued int64 `json:"queued,omitempty"`

	// ActiveEntryID identifies the entry whose turn is running.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ActiveEntryID string `json:"activeEntryID,omitempty"`
}

// +kubebuilder:validation:XValidation:rule="self.metadata.name.size() <= 63",message="metadata.name must be at most 63 characters: it labels every turn Task"
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Owner",type=string,JSONPath=`.spec.owner.username`
// +kubebuilder:printcolumn:name="Agent",type=string,JSONPath=`.spec.agentRef.name`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Suspended",type=string,JSONPath=`.status.conditions[?(@.type=="Suspended")].status`
// +kubebuilder:printcolumn:name="Queued",type=integer,JSONPath=`.status.queued`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// Teammate is a long-lived agent with one verified human owner and one private
// conversation.
type Teammate struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   TeammateSpec   `json:"spec"`
	Status TeammateStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// TeammateList contains a list of Teammate objects.
type TeammateList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Teammate `json:"items"`
}

func DefaultTeammateSpec(spec *TeammateSpec) {
	defaultTeammateValue(&spec.Channels.MaxMessagesPerSenderPerHour, DefaultTeammateMaxMessagesPerSenderPerHour)
	if spec.Wake.TimeZone == "" {
		spec.Wake.TimeZone = DefaultTeammateTimeZone
	}
	defaultTeammateValue(&spec.Wake.MaxTurnsPerHour, DefaultTeammateMaxTurnsPerHour)
	defaultTeammateValue(&spec.Wake.MaxTurnsPerDay, DefaultTeammateMaxTurnsPerDay)
	defaultTeammateValue(&spec.Wake.TurnTimeout, metav1.Duration{Duration: DefaultTeammateTurnTimeout})
	defaultTeammateValue(&spec.Continuity.RotateAtMessages, DefaultTeammateRotateAtMessages)
	defaultTeammateValue(&spec.Continuity.MaxAge, metav1.Duration{Duration: DefaultTeammateMaxAge})
	defaultTeammateValue(&spec.Continuity.RetainEpochs, DefaultTeammateRetainEpochs)
}

func defaultTeammateValue[T any](target **T, value T) {
	if *target == nil {
		*target = &value
	}
}

func ValidateTeammate(teammate *Teammate) field.ErrorList {
	var errs field.ErrorList
	if len(teammate.Name) > teammateMaxNameLength {
		errs = append(errs, field.TooLong(field.NewPath("metadata", "name"), "", teammateMaxNameLength))
	}
	spec := &teammate.Spec
	path := field.NewPath("spec")
	errs = append(errs, validateTeammateLength(path.Child("displayName"), spec.DisplayName, teammateMaxDisplayNameLength)...)
	errs = append(errs, validateTeammateOwner(path.Child("owner"), spec.Owner)...)
	errs = append(errs, validateTeammateObjectName(path.Child("agentRef", "name"), spec.AgentRef.Name)...)
	errs = append(errs, validateTeammateObjectName(path.Child("serviceAccountName"), spec.ServiceAccountName)...)
	errs = append(errs, validateTeammateCharter(path.Child("charter"), spec.Charter)...)
	errs = append(errs, validateTeammatePurview(path.Child("purview"), spec.Purview)...)
	errs = append(errs, validateTeammateRange(path.Child("channels", "maxMessagesPerSenderPerHour"), spec.Channels.MaxMessagesPerSenderPerHour, 1, 1000)...)
	errs = append(errs, validateTeammateWake(path.Child("wake"), spec.Wake)...)
	errs = append(errs, validateTeammateEvents(path.Child("wake", "events"), spec.Wake.Events, spec.ServiceAccountName)...)
	continuity := path.Child("continuity")
	errs = append(errs, validateTeammateRange(continuity.Child("rotateAtMessages"), spec.Continuity.RotateAtMessages, 2, 1000)...)
	errs = append(errs, validateTeammateDuration(continuity.Child("maxAge"), spec.Continuity.MaxAge, time.Hour, 8760*time.Hour)...)
	errs = append(errs, validateTeammateRange(continuity.Child("retainEpochs"), spec.Continuity.RetainEpochs, 0, 100)...)
	return append(errs, validateTeammateReserved(path, spec)...)
}

func ValidateTeammateUpdate(updated, previous *Teammate) field.ErrorList {
	unchanged := previous.Spec
	unchanged.Suspend = updated.Spec.Suspend
	if equality.Semantic.DeepEqual(unchanged, updated.Spec) {
		return nil
	}
	path := field.NewPath("spec")
	errs := ValidateTeammate(updated)
	errs = append(errs, apivalidation.ValidateImmutableField(updated.Spec.Owner, previous.Spec.Owner, path.Child("owner"))...)
	errs = append(errs, apivalidation.ValidateImmutableField(updated.Spec.AgentRef, previous.Spec.AgentRef, path.Child("agentRef"))...)
	return append(errs, apivalidation.ValidateImmutableField(updated.Spec.ServiceAccountName, previous.Spec.ServiceAccountName, path.Child("serviceAccountName"))...)
}

func validateTeammateOwner(path *field.Path, owner TeammateOwner) field.ErrorList {
	var errs field.ErrorList
	if owner.Issuer == "" {
		errs = append(errs, field.Required(path.Child("issuer"), ""))
	} else if !teammateIssuerPattern.MatchString(owner.Issuer) {
		errs = append(errs, field.Invalid(path.Child("issuer"), owner.Issuer, "must not contain whitespace"))
	}
	if owner.Subject == "" {
		errs = append(errs, field.Required(path.Child("subject"), ""))
	}
	errs = append(errs, validateTeammateLength(path.Child("issuer"), owner.Issuer, teammateMaxIdentityLength)...)
	errs = append(errs, validateTeammateLength(path.Child("subject"), owner.Subject, teammateMaxIdentityLength)...)
	return append(errs, validateTeammateLength(path.Child("username"), owner.Username, teammateMaxUsernameLength)...)
}

func validateTeammateCharter(path *field.Path, charter TeammateCharter) field.ErrorList {
	errs := validateTeammateObjectName(path.Child("configMapRef", "name"), charter.ConfigMapRef.Name)
	keyPath := path.Child("configMapRef", "key")
	if charter.ConfigMapRef.Key == "" {
		errs = append(errs, field.Required(keyPath, ""))
	} else if problems := validation.IsConfigMapKey(charter.ConfigMapRef.Key); len(problems) > 0 {
		errs = append(errs, field.Invalid(keyPath, charter.ConfigMapRef.Key, strings.Join(problems, "; ")))
	}
	if !teammateDigestPattern.MatchString(charter.Digest) {
		errs = append(errs, field.Invalid(path.Child("digest"), charter.Digest, "must be sha256: followed by 64 lowercase hexadecimal characters"))
	}
	return errs
}

func validateTeammatePurview(path *field.Path, purview TeammatePurview) field.ErrorList {
	errs := validateTeammateNames(path.Child("monitors"), purview.Monitors, teammateMaxMonitors)
	errs = append(errs, validateTeammateNames(path.Child("tools"), purview.Tools, teammateMaxTools)...)
	if purview.TurnWorkspace == nil {
		return errs
	}
	monitorPath := path.Child("turnWorkspace", "monitor")
	errs = append(errs, validateTeammateObjectName(monitorPath, purview.TurnWorkspace.Monitor)...)
	if !slices.Contains(purview.Monitors, purview.TurnWorkspace.Monitor) {
		errs = append(errs, field.Invalid(monitorPath, purview.TurnWorkspace.Monitor, "must be listed in spec.purview.monitors"))
	}
	return errs
}

func validateTeammateWake(path *field.Path, wake TeammateWake) field.ErrorList {
	var errs field.ErrorList
	if wake.Schedule != "" {
		errs = append(errs, validateTeammateSchedule(path.Child("schedule"), wake.Schedule)...)
	}
	if wake.TimeZone != "" {
		errs = append(errs, validateTeammateTimeZone(path.Child("timeZone"), wake.TimeZone)...)
	}
	errs = append(errs, validateTeammateRange(path.Child("maxTurnsPerHour"), wake.MaxTurnsPerHour, 1, 6)...)
	errs = append(errs, validateTeammateRange(path.Child("maxTurnsPerDay"), wake.MaxTurnsPerDay, 1, 48)...)
	return append(errs, validateTeammateDuration(path.Child("turnTimeout"), wake.TurnTimeout, time.Nanosecond, time.Hour)...)
}

func validateTeammateEvents(path *field.Path, events []TeammateEventSubscription, dedicatedServiceAccount string) field.ErrorList {
	if len(events) > teammateMaxEvents {
		return field.ErrorList{field.TooMany(path, len(events), teammateMaxEvents)}
	}
	var errs field.ErrorList
	names := make(map[string]struct{}, len(events))
	senders := make(map[[3]string]struct{}, len(events))
	for i, event := range events {
		eventPath := path.Index(i)
		errs = append(errs, validateTeammateEvent(eventPath, event)...)
		if event.ServiceAccountName != "" && event.ServiceAccountName == dedicatedServiceAccount {
			errs = append(errs, field.Invalid(eventPath.Child("serviceAccountName"), event.ServiceAccountName, "must differ from spec.serviceAccountName"))
		}
		if _, duplicate := names[event.Name]; duplicate {
			errs = append(errs, field.Duplicate(eventPath.Child("name"), event.Name))
		}
		names[event.Name] = struct{}{}
		sender := [3]string{event.ServiceAccountName, event.Source, event.Type}
		if _, duplicate := senders[sender]; duplicate {
			errs = append(errs, field.Duplicate(eventPath, strings.Join(sender[:], ", ")))
		}
		senders[sender] = struct{}{}
	}
	return errs
}

func validateTeammateEvent(path *field.Path, event TeammateEventSubscription) field.ErrorList {
	var errs field.ErrorList
	if event.Name == "" {
		errs = append(errs, field.Required(path.Child("name"), ""))
	} else if problems := validation.IsDNS1035Label(event.Name); len(problems) > 0 {
		errs = append(errs, field.Invalid(path.Child("name"), event.Name, strings.Join(problems, "; ")))
	}
	errs = append(errs, validateTeammateObjectName(path.Child("source"), event.Source)...)
	errs = append(errs, validateTeammateObjectName(path.Child("type"), event.Type)...)
	errs = append(errs, validateTeammateObjectName(path.Child("serviceAccountName"), event.ServiceAccountName)...)
	if event.ActiveUntil.IsZero() {
		errs = append(errs, field.Required(path.Child("activeUntil"), ""))
	}
	return errs
}

func validateTeammateSchedule(path *field.Path, schedule string) field.ErrorList {
	if errs := validateTeammateLength(path, schedule, teammateMaxScheduleLength); len(errs) > 0 {
		return errs
	}
	if !teammateSchedulePattern.MatchString(schedule) {
		return field.ErrorList{field.Invalid(path, schedule, "must be a five-field cron expression")}
	}
	parsed, err := teammateScheduleParser.Parse(schedule)
	if err != nil {
		return field.ErrorList{field.Invalid(path, schedule, err.Error())}
	}
	if parsed.Next(time.Unix(0, 0).UTC()).IsZero() {
		return field.ErrorList{field.Invalid(path, schedule, "never matches a date")}
	}
	return nil
}

func validateTeammateTimeZone(path *field.Path, timeZone string) field.ErrorList {
	if errs := validateTeammateLength(path, timeZone, teammateMaxTimeZoneLength); len(errs) > 0 {
		return errs
	}
	if timeZone == "Local" || !teammateTimeZonePattern.MatchString(timeZone) {
		return field.ErrorList{field.Invalid(path, timeZone, "must name an IANA time zone")}
	}
	if _, err := time.LoadLocation(timeZone); err != nil {
		return field.ErrorList{field.Invalid(path, timeZone, "must name an IANA time zone")}
	}
	return nil
}

func validateTeammateReserved(path *field.Path, spec *TeammateSpec) field.ErrorList {
	var errs field.ErrorList
	for _, reserved := range []struct {
		path  *field.Path
		value *TeammateReserved
	}{
		{path.Child("autonomy"), spec.Autonomy},
		{path.Child("accountableFor"), spec.AccountableFor},
		{path.Child("identity"), spec.Identity},
		{path.Child("notify"), spec.Notify},
		{path.Child("digest"), spec.Digest},
		{path.Child("channels", "home"), spec.Channels.Home},
		{path.Child("channels", "delegates"), spec.Channels.Delegates},
		{path.Child("purview", "taskTemplates"), spec.Purview.TaskTemplates},
		{path.Child("purview", "maxActiveTasks"), spec.Purview.MaxActiveTasks},
		{path.Child("purview", "commitAuthor"), spec.Purview.CommitAuthor},
	} {
		if reserved.value != nil {
			errs = append(errs, field.Forbidden(reserved.path, "is reserved and must not be set"))
		}
	}
	return errs
}

func validateTeammateNames(path *field.Path, names []string, limit int) field.ErrorList {
	if len(names) > limit {
		return field.ErrorList{field.TooMany(path, len(names), limit)}
	}
	var errs field.ErrorList
	seen := make(map[string]struct{}, len(names))
	for i, name := range names {
		errs = append(errs, validateTeammateObjectName(path.Index(i), name)...)
		if _, duplicate := seen[name]; duplicate {
			errs = append(errs, field.Duplicate(path.Index(i), name))
		}
		seen[name] = struct{}{}
	}
	return errs
}

func validateTeammateObjectName(path *field.Path, name string) field.ErrorList {
	if name == "" {
		return field.ErrorList{field.Required(path, "")}
	}
	if problems := validation.IsDNS1123Subdomain(name); len(problems) > 0 {
		return field.ErrorList{field.Invalid(path, name, strings.Join(problems, "; "))}
	}
	return nil
}

func validateTeammateLength(path *field.Path, value string, limit int) field.ErrorList {
	if len([]rune(value)) > limit {
		return field.ErrorList{field.TooLong(path, "", limit)}
	}
	return nil
}

func validateTeammateRange(path *field.Path, value *int32, minimum, maximum int32) field.ErrorList {
	if value != nil && (*value < minimum || *value > maximum) {
		return field.ErrorList{field.Invalid(path, *value, fmt.Sprintf("must be between %d and %d", minimum, maximum))}
	}
	return nil
}

func validateTeammateDuration(path *field.Path, value *metav1.Duration, minimum, maximum time.Duration) field.ErrorList {
	if value != nil && (value.Duration < minimum || value.Duration > maximum) {
		return field.ErrorList{field.Invalid(path, value.Duration.String(), fmt.Sprintf("must be between %s and %s", minimum, maximum))}
	}
	return nil
}

func init() {
	SchemeBuilder.Register(&Teammate{}, &TeammateList{})
}
