/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// PolicyConfigMapKeyRef references a key in a same-namespace ConfigMap that contains scanner policy text.
type PolicyConfigMapKeyRef struct {
	// Name is the ConfigMap name.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key is the ConfigMap data key. Defaults to "policy" when omitted.
	// +optional
	Key string `json:"key,omitempty"`
}

// RepositoryScanDependencyResolutionSpec configures an optional separate, hook-free
// dependency resolver Job that fetches lockfile-pinned dependencies from an operator-owned
// mirror into an immutable tenant-scoped bundle before offline verification runs.
type RepositoryScanDependencyResolutionSpec struct {
	// Ecosystem selects the lockfile dependency ecosystem resolved by the separate Job.
	// +kubebuilder:validation:Enum=gomod;cargohome
	Ecosystem string `json:"ecosystem"`

	// MirrorURL is the operator-owned read-only registry or module mirror URL.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^(sparse\+)?https?://[^\s]+$`
	MirrorURL string `json:"mirrorURL"`

	// ResolverImage is the digest-pinned OCI container image used for the separate
	// hook-free dependency resolver Job.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^[^\s@]+@sha256:[a-f0-9]{64}$`
	ResolverImage string `json:"resolverImage"`

	// BundleClaimName is the tenant-scoped PVC name where immutable resolved
	// dependency bundles are stored by commit and mirror digest and mounted
	// read-only into offline verification Pods. The PVC must be dedicated to bundles and
	// labelled orka.ai/dependency-bundles=true. Setting or changing dependencyResolution
	// requires the use verb on this PVC.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`
	BundleClaimName string `json:"bundleClaimName"`

	// Timeout bounds the separate dependency resolver Job. Defaults to 10m when omitted.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// RepositoryScanPatchVerificationSpec configures controller-executed patch verification.
// +kubebuilder:validation:XValidation:rule="(has(self.profile) && size(self.profile) > 0) ? ((!has(self.image) || size(self.image) == 0) && (!has(self.command) || size(self.command) == 0)) : (has(self.image) && size(self.image) > 0 && has(self.command) && size(self.command) > 0)",message="patchVerification must specify either profile or both image and command, not both"
type RepositoryScanPatchVerificationSpec struct {
	// Profile selects an operator-approved offline verification profile from the catalog
	// (mutually exclusive with image and command).
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[a-z0-9][a-z0-9.-]*$`
	// +optional
	Profile string `json:"profile,omitempty"`

	// Image is the digest-pinned OCI container image used to execute patch verification tests.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^[^\s@]+@sha256:[a-f0-9]{64}$`
	// +optional
	Image string `json:"image,omitempty"`

	// Command is the shell command executed inside the verification container
	// against the checked-out workspace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=4096
	// +optional
	Command string `json:"command,omitempty"`

	// RequireFailBeforePass requires the verification command to fail on the
	// unpatched base commit before passing on the patched commit (fail->pass gate).
	// +optional
	RequireFailBeforePass bool `json:"requireFailBeforePass,omitempty"`

	// DependencyResolution configures an optional separate hook-free dependency resolver
	// Job that hydrates an immutable lockfile-verified bundle from an operator mirror
	// without granting any network egress to the offline verification Pod.
	// +optional
	DependencyResolution *RepositoryScanDependencyResolutionSpec `json:"dependencyResolution,omitempty"`
}

// RepositoryScanPoCExecutionSpec configures controller-replayed proof-of-concept
// execution for validated findings in an egress-denied container.
type RepositoryScanPoCExecutionSpec struct {
	// Image is the digest-pinned OCI container image used to replay validator PoCs.
	// When omitted, PatchVerification.Image is reused if configured.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^[^\s@]+@sha256:[a-f0-9]{64}$`
	// +optional
	Image string `json:"image,omitempty"`

	// AllowedHarnesses restricts which PoC harness types the controller will replay.
	// Defaults to ["go-test", "pytest", "sh"] when omitted.
	// +optional
	AllowedHarnesses []string `json:"allowedHarnesses,omitempty"`

	// Timeout bounds each controller-replayed PoC execution. Defaults to 5m when omitted.
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`

	// SandboxWorkspaceClassRef optionally binds an isolated ExecutionWorkspaceClass
	// (e.g. gVisor/agent-sandbox) to validation agent Tasks for iterative PoC authoring.
	// Exported PoCs are still replayed by the controller in a clean confined container.
	// +optional
	SandboxWorkspaceClassRef *WorkspaceClassReference `json:"sandboxWorkspaceClassRef,omitempty"`
}

// RepositoryScanSpec defines the desired state of RepositoryScan.
// +kubebuilder:validation:XValidation:rule="self.repoURL == oldSelf.repoURL",message="repoURL is immutable; create a new RepositoryScan for a different repository"
type RepositoryScanSpec struct {
	// Provider is the source control provider. GitHub is the only supported v1 provider.
	// +kubebuilder:validation:Enum=github
	// +kubebuilder:default=github
	// +optional
	Provider string `json:"provider,omitempty"`

	// RepoURL is the repository URL to scan.
	// +kubebuilder:validation:Required
	RepoURL string `json:"repoURL"`

	// Owner is the repository owner or organization.
	// +optional
	Owner string `json:"owner,omitempty"`

	// Repository is the repository name.
	// +optional
	Repository string `json:"repository,omitempty"`

	// Branch is the base branch to scan. Defaults to the literal main branch when omitted.
	// +optional
	Branch string `json:"branch,omitempty"`

	// Ref is a specific git ref, tag, or commit SHA to checkout for scan tasks.
	// +optional
	Ref string `json:"ref,omitempty"`

	// SubPath scopes scanning to a subdirectory in a monorepo.
	// +optional
	SubPath string `json:"subPath,omitempty"`

	// GitSecretRef is the backward-compatible source-read credential reference.
	// ReadCredentialRef takes precedence when both are set. GitSecretRef is never
	// used for publication writes or forge mutations.
	// +optional
	GitSecretRef *corev1.LocalObjectReference `json:"gitSecretRef,omitempty"`

	// ReadCredentialRef references the source-repository clone/read credential.
	// It is resolved only by the clean-room workspace boundary. When omitted,
	// GitSecretRef remains the backward-compatible read-only fallback.
	// +optional
	ReadCredentialRef *corev1.LocalObjectReference `json:"readCredentialRef,omitempty"`

	// PublicationReadCredentialRef references the target-repository read
	// credential used only for publication preflight and independent verification.
	// Patch workflows require this explicit reference.
	// +optional
	PublicationReadCredentialRef *corev1.LocalObjectReference `json:"publicationReadCredentialRef,omitempty"`

	// PublicationCredentialRef references the target-repository write credential
	// used only for exact compare-and-swap publication. Patch workflows require
	// this explicit reference.
	// +optional
	PublicationCredentialRef *corev1.LocalObjectReference `json:"publicationCredentialRef,omitempty"`

	// ForgeCredentialRef references the GitHub API credential used only for
	// controller-owned pull request reconciliation. Patch workflows require this
	// explicit reference.
	// +optional
	ForgeCredentialRef *corev1.LocalObjectReference `json:"forgeCredentialRef,omitempty"`

	// ForkRepo is the writable fork repository URL used for patch proposals.
	// +optional
	ForkRepo string `json:"forkRepo,omitempty"`

	// PRBaseBranch is the pull request base branch for remediation.
	// +optional
	PRBaseBranch string `json:"prBaseBranch,omitempty"`

	// Schedule is the cron expression for incremental scans.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// TimeZone is the IANA time zone for the schedule.
	// +optional
	TimeZone *string `json:"timeZone,omitempty"`

	// HistoryDays controls how far back the initial scan should inspect repository history.
	// +optional
	HistoryDays *int32 `json:"historyDays,omitempty"`

	// ValidationMode controls how aggressively findings are validated.
	// +kubebuilder:validation:Enum=off;light;full
	// +kubebuilder:default=light
	// +optional
	ValidationMode string `json:"validationMode,omitempty"`

	// ValidationMaxFindingsPerRun bounds automatic validation tasks for light mode.
	// +kubebuilder:validation:Minimum=0
	// +optional
	ValidationMaxFindingsPerRun *int32 `json:"validationMaxFindingsPerRun,omitempty"`

	// ValidationMinSeverity is the minimum severity eligible for automatic validation.
	// +kubebuilder:validation:Enum=critical;high;medium;low
	// +optional
	ValidationMinSeverity string `json:"validationMinSeverity,omitempty"`

	// ValidationMinConfidence is the minimum confidence eligible for automatic validation.
	// +kubebuilder:validation:Enum=high;medium;low
	// +optional
	ValidationMinConfidence string `json:"validationMinConfidence,omitempty"`

	// CustomScanInstructionsRef references additive scanner instructions in a same-namespace ConfigMap.
	// +optional
	CustomScanInstructionsRef *PolicyConfigMapKeyRef `json:"customScanInstructionsRef,omitempty"`

	// FalsePositivePolicyRef references additive false-positive policy in a same-namespace ConfigMap.
	// +optional
	FalsePositivePolicyRef *PolicyConfigMapKeyRef `json:"falsePositivePolicyRef,omitempty"`

	// AnalysisAgentRef is the agent used for scan runs.
	AnalysisAgentRef AgentReference `json:"analysisAgentRef"`

	// ScoutAgentRef is the optional lightweight agent used for broad component-slice
	// triage while cross-component investigations and baseline audits stay on AnalysisAgentRef.
	// Defaults to AnalysisAgentRef when omitted.
	// +optional
	ScoutAgentRef *AgentReference `json:"scoutAgentRef,omitempty"`

	// ValidationAgentRef is the optional agent used for finding validation runs.
	// Defaults to AnalysisAgentRef when omitted.
	// +optional
	ValidationAgentRef *AgentReference `json:"validationAgentRef,omitempty"`

	// PatchAgentRef is the agent used for patch proposal runs.
	// +optional
	PatchAgentRef *AgentReference `json:"patchAgentRef,omitempty"`

	// PatchVerification configures optional controller-executed test verification
	// for remediation patches. When configured with a digest-pinned image and
	// test command, Orka runs the test command against both the base commit
	// (expecting failure when RequireFailBeforePass is true) and the patched
	// commit (expecting success) before opening or accepting a verified fix.
	// +optional
	PatchVerification *RepositoryScanPatchVerificationSpec `json:"patchVerification,omitempty"`

	// PoCExecution configures optional controller-replayed PoC verification for
	// validated findings in an egress-denied container.
	// +optional
	PoCExecution *RepositoryScanPoCExecutionSpec `json:"pocExecution,omitempty"`

	// MaxFindingsPerRun bounds scan output volume.
	// +optional
	MaxFindingsPerRun *int32 `json:"maxFindingsPerRun,omitempty"`

	// Suspend pauses scheduled incremental scans.
	// +optional
	Suspend *bool `json:"suspend,omitempty"`
}

// FindingCountsStatus summarizes open findings by severity.
type FindingCountsStatus struct {
	Total    int32 `json:"total,omitempty"`
	Critical int32 `json:"critical,omitempty"`
	High     int32 `json:"high,omitempty"`
	Medium   int32 `json:"medium,omitempty"`
	Low      int32 `json:"low,omitempty"`
}

// RepositoryScanStatus defines the observed state of RepositoryScan.
type RepositoryScanStatus struct {
	// Phase describes the high-level repository scan lifecycle state.
	// +optional
	Phase string `json:"phase,omitempty"`

	// LastScanID is the most recent scan run identifier stored in SQLite.
	// +optional
	LastScanID string `json:"lastScanID,omitempty"`

	// LastScanTaskName is the most recent scan task name.
	// +optional
	LastScanTaskName string `json:"lastScanTaskName,omitempty"`

	// LastScanAt is the completion time of the most recent scan run, regardless of success or failure.
	// +optional
	LastScanAt *metav1.Time `json:"lastScanAt,omitempty"`

	// LastSuccessfulScanAt is the completion time of the most recent successful scan.
	// +optional
	LastSuccessfulScanAt *metav1.Time `json:"lastSuccessfulScanAt,omitempty"`

	// LastObservedHeadSHA is the latest repository head SHA seen by a completed scan.
	// +optional
	LastObservedHeadSHA string `json:"lastObservedHeadSHA,omitempty"`

	// LastProcessedCommit is the latest commit fully processed by a completed scan.
	// +optional
	LastProcessedCommit string `json:"lastProcessedCommit,omitempty"`

	// ThreatModelVersion is the latest persisted threat model version.
	// +optional
	ThreatModelVersion int64 `json:"threatModelVersion,omitempty"`

	// FindingCounts summarizes open findings.
	// +optional
	FindingCounts FindingCountsStatus `json:"findingCounts,omitempty"`

	// Conditions represent the current state of the repository scan.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repository`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Findings",type=integer,JSONPath=`.status.findingCounts.total`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// RepositoryScan is the Schema for the repository security scanning API.
type RepositoryScan struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RepositoryScanSpec   `json:"spec,omitempty"`
	Status RepositoryScanStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RepositoryScanList contains a list of RepositoryScan resources.
type RepositoryScanList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RepositoryScan `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RepositoryScan{}, &RepositoryScanList{})
}
