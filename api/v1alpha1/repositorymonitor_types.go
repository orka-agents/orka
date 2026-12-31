/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RepositoryMonitorSpec defines the desired state of RepositoryMonitor.
// +kubebuilder:validation:XValidation:rule="!has(self.review) || !has(self.review.requesters) || (has(self.targets) && has(self.targets.pullRequests) && has(self.targets.pullRequests.includeLabels) && size(self.targets.pullRequests.includeLabels) > 0)",message="spec.review.requesters needs spec.targets.pullRequests.includeLabels; without review labels every pull request is reviewed and no request can be gated"
type RepositoryMonitorSpec struct {
	// Provider is the source control provider. GitHub is the only supported v1 provider.
	// +kubebuilder:validation:Enum=github
	// +kubebuilder:default=github
	// +optional
	Provider string `json:"provider,omitempty"`

	// RepoURL is the repository URL to monitor.
	// +kubebuilder:validation:Required
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^(https://github[.]com/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+([.]git)?/?|git@github[.]com:[A-Za-z0-9._-]+/[A-Za-z0-9._-]+([.]git)?)$`
	RepoURL string `json:"repoURL"`

	// Owner is the repository owner or organization.
	// +optional
	Owner string `json:"owner,omitempty"`

	// Repository is the repository name.
	// +optional
	Repository string `json:"repository,omitempty"`

	// Branch is the default base branch for repository-wide monitoring decisions.
	// +kubebuilder:default=main
	// +optional
	Branch string `json:"branch,omitempty"`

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
	// Write workflows require this explicit reference.
	// +optional
	PublicationReadCredentialRef *corev1.LocalObjectReference `json:"publicationReadCredentialRef,omitempty"`

	// PublicationCredentialRef references the target-repository write credential
	// used only for exact compare-and-swap publication. Write workflows require
	// this explicit reference.
	// +optional
	PublicationCredentialRef *corev1.LocalObjectReference `json:"publicationCredentialRef,omitempty"`

	// ForgeCredentialRef references the GitHub API credential used only for
	// controller-owned forge reads and mutations. Write workflows and GitHub label
	// triggers require this explicit reference.
	// +optional
	ForgeCredentialRef *corev1.LocalObjectReference `json:"forgeCredentialRef,omitempty"`

	// Commit configures Git commit author identity, DCO sign-off trailers, and
	// optional SSH commit signing for commits published by this monitor.
	// +optional
	Commit RepositoryMonitorCommitSpec `json:"commit,omitempty"`

	// Schedule is the cron expression for background monitor runs.
	// +optional
	Schedule string `json:"schedule,omitempty"`

	// TimeZone is the IANA time zone for the schedule.
	// +optional
	TimeZone *string `json:"timeZone,omitempty"`

	// Suspend pauses scheduled monitor runs.
	// +optional
	Suspend *bool `json:"suspend,omitempty"`

	// Targets selects the repository item types covered by this monitor.
	// +optional
	Targets RepositoryMonitorTargets `json:"targets,omitempty"`

	// Triggers configures external events that create durable monitor commands.
	// +optional
	Triggers RepositoryMonitorTriggers `json:"triggers,omitempty"`

	// Agents configures the agents used by monitor review, issue, and repair tasks.
	// +optional
	Agents RepositoryMonitorAgents `json:"agents,omitempty"`

	// IssueWorkflow controls issue triage, research, planning, and implementation behavior.
	// +optional
	IssueWorkflow RepositoryMonitorIssueWorkflowSpec `json:"issueWorkflow,omitempty"`

	// Review controls pull-request review behavior.
	// +optional
	Review RepositoryMonitorReviewSpec `json:"review,omitempty"`

	// Repair controls bounded repair behavior.
	// +optional
	Repair RepositoryMonitorRepairSpec `json:"repair,omitempty"`

	// Policy contains authorization and safety policy for monitor operations.
	// +optional
	Policy RepositoryMonitorPolicySpec `json:"policy,omitempty"`

	// Validation configures isolated validation for pull request reviews.
	// +optional
	Validation RepositoryMonitorValidationSpec `json:"validation,omitempty"`
}

// RepositoryMonitorCommitSpec configures Git commit author identity, DCO
// sign-off trailers, and clean-room SSH commit signing for commits created by
// monitor repair and implementation workflows.
type RepositoryMonitorCommitSpec struct {
	// AuthorName overrides the Git author and committer name on commits created
	// by this monitor. Defaults to "Orka Publisher".
	// +kubebuilder:validation:MaxLength=256
	// +optional
	AuthorName string `json:"authorName,omitempty"`

	// AuthorEmail overrides the Git author and committer email on commits
	// created by this monitor. Defaults to "publisher@orka.ai".
	// +kubebuilder:validation:MaxLength=256
	// +optional
	AuthorEmail string `json:"authorEmail,omitempty"`

	// SignOff appends a DCO "Signed-off-by: <authorName> <<authorEmail>>"
	// trailer to every commit message created by this monitor.
	// +optional
	SignOff bool `json:"signOff,omitempty"`

	// SigningCredentialRef references a Kubernetes Secret in the monitor's
	// namespace containing an unencrypted OpenSSH private key (key "signingKey"
	// or "key" or "id_ed25519") used inside the clean-room publisher to produce
	// Git SSH signatures (SSHSIG). Must be distinct from SCM/forge Secrets.
	// +optional
	SigningCredentialRef *corev1.LocalObjectReference `json:"signingCredentialRef,omitempty"`
}

// RepositoryMonitorTargets configures monitored repository item types.
type RepositoryMonitorTargets struct {
	// PullRequests configures pull request monitoring.
	// +optional
	PullRequests RepositoryMonitorPullRequestTarget `json:"pullRequests,omitempty"`

	// Issues configures issue monitoring.
	// +optional
	Issues RepositoryMonitorIssueTarget `json:"issues,omitempty"`

	// Commits configures commit monitoring.
	// +optional
	Commits RepositoryMonitorCommitTarget `json:"commits,omitempty"`
}

// RepositoryMonitorPullRequestTarget configures pull request monitoring.
type RepositoryMonitorPullRequestTarget struct {
	// Enabled enables pull request monitoring.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// IncludeDrafts allows draft pull requests to be selected for review.
	// +optional
	IncludeDrafts bool `json:"includeDrafts,omitempty"`

	// MaxPerRun limits pull requests selected by one background run.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +kubebuilder:default=20
	// +optional
	MaxPerRun *int32 `json:"maxPerRun,omitempty"`

	// IncludeLabels optionally restricts pull request inventory to pull requests
	// with any of these labels. Other pull requests get no review, repair, or
	// readiness status. It cannot be combined with issue implementation, whose
	// pull requests would not carry the label. Pull requests with a
	// spec.repair.includeLabels or spec.repair.ciOnlyLabels label are also
	// included.
	// +listType=set
	// +optional
	IncludeLabels []string `json:"includeLabels,omitempty"`

	// Authors optionally restricts pull request inventory to pull requests
	// opened by one of these GitHub logins, matched case-insensitively. A
	// "[bot]" suffix names a GitHub App account, and an underscore allows an
	// enterprise managed user login. Other pull requests get no
	// review, repair, or readiness status, and a targeted command or event for
	// one is refused. When includeLabels or repair labels are also set, a pull
	// request must satisfy both. MaxPerRun counts only pull requests that
	// pass this filter. It cannot be combined with issue implementation,
	// whose pull requests are opened by the implementer.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=44
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9]([A-Za-z0-9_-]{0,37}[A-Za-z0-9])?(\[bot\])?$`
	// +listType=set
	// +optional
	Authors []string `json:"authors,omitempty"`
}

// RepositoryMonitorIssueTarget configures issue monitoring.
type RepositoryMonitorIssueTarget struct {
	// Enabled enables issue monitoring.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MaxPerRun limits issues selected by one background run.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxPerRun *int32 `json:"maxPerRun,omitempty"`

	// IncludeLabels optionally restricts issue inventory to issues with any of these labels.
	// +listType=set
	// +optional
	IncludeLabels []string `json:"includeLabels,omitempty"`

	// ExcludeLabels excludes matching issues from actionable inventory.
	// +listType=set
	// +optional
	ExcludeLabels []string `json:"excludeLabels,omitempty"`
}

// RepositoryMonitorCommitTarget configures commit monitoring.
type RepositoryMonitorCommitTarget struct {
	// Enabled enables commit monitoring.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MaxPerRun limits commits selected by one background run.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	MaxPerRun *int32 `json:"maxPerRun,omitempty"`
}

// RepositoryMonitorTriggers configures external RepositoryMonitor triggers.
type RepositoryMonitorTriggers struct {
	// GitHub configures GitHub webhook triggers.
	// +optional
	GitHub RepositoryMonitorGitHubTriggers `json:"github,omitempty"`
}

// RepositoryMonitorGitHubTriggers configures GitHub-specific monitor triggers.
type RepositoryMonitorGitHubTriggers struct {
	// Labels maps GitHub labels to durable RepositoryMonitor commands.
	// +optional
	Labels RepositoryMonitorGitHubLabelTriggers `json:"labels,omitempty"`

	// Comments maps issue comments that start with a fixed command grammar to
	// durable RepositoryMonitor commands.
	// +optional
	Comments RepositoryMonitorGitHubCommentTriggers `json:"comments,omitempty"`
}

// RepositoryMonitorGitHubCommentTriggers configures issue comment command intake.
//
// Only newly created issue and pull request comments are commands; edited and
// deleted comments are ignored. Comments on pull requests can only start ask.
// A comment is a command only when its first line is
// "<prefix> <command>", where the prefix and command match this spec exactly.
// The remaining text is stored, sanitized and bounded, as untrusted context
// for the run the command starts. It never selects the intent, the agent, the
// tools, or the repository scope.
type RepositoryMonitorGitHubCommentTriggers struct {
	// Enabled enables durable command intake for issue comments.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Prefix is the first word of a command comment, for example /orka or
	// @my-bot. It is matched case-insensitively. Required when enabled.
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[^\s]+$`
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// RequireActorPermission is the minimum GitHub repository permission the
	// comment author needs for every comment command, including read-only
	// ones. Supported values are write, maintain, and admin. Defaults to
	// maintain. spec.policy.allowedRepositoryPermissions also applies.
	// +kubebuilder:validation:Enum=write;maintain;admin
	// +kubebuilder:default=maintain
	// +optional
	RequireActorPermission string `json:"requireActorPermission,omitempty"`

	// Commands maps command words to intents. When empty, each supported
	// intent is available under its own name; ask is available only when
	// spec.agents.researcher is set.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Commands []RepositoryMonitorGitHubCommentCommand `json:"commands,omitempty"`

	// Requesters restricts all comment commands to named team members or
	// repository code owners who also pass the permission check. A lookup
	// failure blocks admission. Label commands use separate settings.
	Requesters *RepositoryMonitorReviewRequestersSpec `json:"requesters,omitempty"`
}

// RepositoryMonitorGitHubCommentCommand maps one comment command word to an intent.
type RepositoryMonitorGitHubCommentCommand struct {
	// Name is the command word that follows the prefix. It is matched
	// case-insensitively.
	// +kubebuilder:validation:Pattern=`^[a-z][a-z0-9-]{0,31}$`
	Name string `json:"name"`

	// Intent is the intent the command starts: an issue workflow intent, or
	// ask, which answers the comment with a reply on the issue or pull
	// request from a read-only Task run by spec.agents.researcher.
	// +kubebuilder:validation:Enum=ask;triage;research;plan;implement;decompose;stop;resume
	Intent string `json:"intent"`
}

// RepositoryMonitorGitHubLabelTriggers configures orka:* label command intake.
type RepositoryMonitorGitHubLabelTriggers struct {
	// Enabled enables durable command intake for configured GitHub labels.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// ConsumeCommandLabels removes accepted one-shot command labels after durable intake.
	// +optional
	ConsumeCommandLabels bool `json:"consumeCommandLabels,omitempty"`

	// RequireActorPermission is the minimum GitHub permission for mutating/code-executing commands.
	// Supported values are write, maintain, and admin. Defaults to write.
	// +kubebuilder:validation:Enum=write;maintain;admin
	// +kubebuilder:default=write
	// +optional
	RequireActorPermission string `json:"requireActorPermission,omitempty"`

	// Issues maps issue command intents to label names. Empty fields use the default orka:* labels.
	// +optional
	Issues RepositoryMonitorIssueCommandLabels `json:"issues,omitempty"`
}

// RepositoryMonitorIssueCommandLabels configures the issue workflow entrypoint.
type RepositoryMonitorIssueCommandLabels struct {
	// Implement starts the complete issue workflow. Defaults to orka:implement.
	// +optional
	Implement string `json:"implement,omitempty"`
}

// RepositoryMonitorAgents configures task agents for monitor workflows.
type RepositoryMonitorAgents struct {
	// Reviewer is the agent used for pull-request review tasks.
	// +optional
	Reviewer *AgentReference `json:"reviewer,omitempty"`

	// Triager is the agent used for issue triage tasks.
	// +optional
	Triager *AgentReference `json:"triager,omitempty"`

	// Researcher is the agent used for issue research tasks.
	// +optional
	Researcher *AgentReference `json:"researcher,omitempty"`

	// Planner is the agent used for issue planning tasks.
	// +optional
	Planner *AgentReference `json:"planner,omitempty"`

	// Repairer is the agent used for repair tasks.
	// +optional
	Repairer *AgentReference `json:"repairer,omitempty"`

	// Implementer is the agent used for guarded issue implementation tasks.
	// +optional
	Implementer *AgentReference `json:"implementer,omitempty"`
}

// RepositoryMonitorIssueWorkflowSpec configures issue workflow phases.
type RepositoryMonitorIssueWorkflowSpec struct {
	// Triage controls read-only issue classification.
	// +optional
	Triage RepositoryMonitorIssueWorkflowPhaseSpec `json:"triage,omitempty"`

	// Research controls read-only issue research.
	// +optional
	Research RepositoryMonitorIssueWorkflowPhaseSpec `json:"research,omitempty"`

	// Planning controls read-only implementation plan generation.
	// +optional
	Planning RepositoryMonitorIssuePlanningSpec `json:"planning,omitempty"`

	// Implementation controls bounded implementation tasks.
	// +optional
	Implementation RepositoryMonitorIssueImplementationSpec `json:"implementation,omitempty"`
}

// RepositoryMonitorIssueWorkflowPhaseSpec configures a read-only issue phase.
type RepositoryMonitorIssueWorkflowPhaseSpec struct {
	// Enabled enables this phase. Defaults to true when the corresponding agent is configured and a command requests it.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// RepositoryMonitorIssuePlanningSpec configures planning behavior.
type RepositoryMonitorIssuePlanningSpec struct {
	// Enabled enables planning. Defaults to true when a planner agent is configured and a command requests it.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// RepositoryMonitorIssueImplementationSpec configures implementation behavior.
type RepositoryMonitorIssueImplementationSpec struct {
	// Enabled enables implementation. Defaults to true when an implementer agent is configured and a command requests it.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// RequirePlan requires a current ready plan before implementation. Defaults to true.
	// +optional
	RequirePlan *bool `json:"requirePlan,omitempty"`

	// BranchPrefix is the branch prefix for implementation push branches. Defaults to orka/issue.
	// +optional
	BranchPrefix string `json:"branchPrefix,omitempty"`

	// MaxActive bounds concurrently active issue implementation/mutation jobs per monitor. Defaults to 2.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxActive *int32 `json:"maxActive,omitempty"`

	// MaxAttemptsPerIssue bounds implementation attempts for one issue. Defaults to 2.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxAttemptsPerIssue *int32 `json:"maxAttemptsPerIssue,omitempty"`

	// MaxChangedFiles bounds changed files in an implementation patch. Defaults to 12.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxChangedFiles *int32 `json:"maxChangedFiles,omitempty"`

	// AllowedPaths optionally restricts implementation and pull request repair
	// patch files to these path globs/prefixes. Repository control paths are
	// always denied.
	// Examples: api/**, internal/**, docs/**.
	// +listType=set
	// +optional
	AllowedPaths []string `json:"allowedPaths,omitempty"`
}

// RepositoryMonitorReviewSpec configures review behavior.
// +kubebuilder:validation:XValidation:rule="(has(self.maxFailedAttemptBackoff) ? duration(self.maxFailedAttemptBackoff) : duration('1h')) >= (has(self.failedAttemptBackoff) ? duration(self.failedAttemptBackoff) : duration('1m'))",message="maxFailedAttemptBackoff (default 1h) must not be less than failedAttemptBackoff (default 1m)"
type RepositoryMonitorReviewSpec struct {
	// Event is the legacy/default GitHub review event value included in review task input.
	// It does not control RepositoryMonitor GitHub publishing; use Publish.Event.
	// +kubebuilder:validation:Enum=COMMENT;APPROVE;REQUEST_CHANGES
	// +kubebuilder:default=COMMENT
	// +optional
	Event string `json:"event,omitempty"`

	// RequireGreenCI requires acceptable CI before background review selection.
	// +optional
	RequireGreenCI bool `json:"requireGreenCI,omitempty"`

	// Trigger controls which pull request heads are reviewed automatically.
	// push reviews every new head: after a pull request's first review, a head
	// that builds on the last reviewed head gets a follow-up review of the new
	// changes and the open findings, and any other head a full review. open
	// reviews each pull request once and later heads only on a review command
	// or, with Requesters set, when an admitted account applies a review label
	// again; pull requests that automatic repair may fix are still reviewed on
	// every push. Defaults to push.
	// +kubebuilder:validation:Enum=open;push
	// +kubebuilder:default=push
	// +optional
	Trigger string `json:"trigger,omitempty"`

	// BlockingPriority is the lowest finding priority that keeps a pull
	// request at needs_changes while the finding is open. Orka derives the
	// verdict from the open findings, so the reviewer's own passed or
	// needs_changes verdict does not decide it. A follow-up finding outside the
	// changes it reviewed blocks only at P1 or above. Defaults to P1.
	// +kubebuilder:validation:Enum=P0;P1;P2;P3
	// +kubebuilder:default=P1
	// +optional
	BlockingPriority string `json:"blockingPriority,omitempty"`

	// Exhaustive repeats the full review of a pull request head until a pass
	// finds nothing new, at most three passes, so later follow-up reviews
	// start from every finding. Only full reviews (a pull request's first
	// review, or a head that rewrote history) repeat; intermediate passes are
	// not published.
	// +optional
	Exhaustive bool `json:"exhaustive,omitempty"`

	// IncrementalContext controls how much of the pull request a follow-up
	// review carries. full embeds the patches of the whole pull request next
	// to the changes since the last review. deltaOnly embeds patches for files
	// changed since the last review and files with deleted lines. It lists
	// other previously reviewed files by path, status and line counts with
	// patchOmitted set to incremental; the reviewer reads them from its checkout. The
	// review still embeds the whole pull request when the changes since the
	// last review are large, either context is truncated or unavailable, or
	// the review is not a follow-up. Defaults to full.
	// +kubebuilder:validation:Enum=full;deltaOnly
	// +optional
	IncrementalContext string `json:"incrementalContext,omitempty"`

	// MaxRounds bounds how many pull request heads in a row may be reviewed
	// without a passed review. When the review of the MaxRounds-th such head
	// would be needs_changes, Orka records needs_human instead and asks the
	// author to reconsider the approach, which stops automatic repair of
	// review findings. Reviews of the same head count once. Unset means no
	// limit.
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxRounds *int32 `json:"maxRounds,omitempty"`

	// MaxFailedAttempts bounds how many review attempts in a row may fail on
	// one pull request head. A failed attempt is a review Task that failed,
	// was cancelled, or produced no usable result. After this many, Orka
	// records needs_human with reason review_failed_repeatedly, reports it in
	// the readiness status, and stops starting reviews of that head
	// automatically. A new head, an explicit review command, or a fresh
	// admitted review request starts the count again. Defaults to 3; at
	// most 20.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=20
	// +optional
	MaxFailedAttempts *int32 `json:"maxFailedAttempts,omitempty"`

	// FailedAttemptBackoff is the delay before Orka retries the review of a
	// head after its first failed attempt. The delay doubles after each
	// further failure, up to MaxFailedAttemptBackoff, with up to 25%
	// jitter that stays within that cap. Defaults to 1m; at most 168h.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s') && duration(self) <= duration('168h')",message="failedAttemptBackoff must be positive and at most 168h"
	// +optional
	FailedAttemptBackoff *metav1.Duration `json:"failedAttemptBackoff,omitempty"`

	// MaxFailedAttemptBackoff caps the delay between failed review attempts
	// on one head. It bounds when a retry becomes due; the retry itself runs
	// on the first inventory poll or repository event after that. Defaults to
	// 1h; at most 168h.
	// +kubebuilder:validation:XValidation:rule="duration(self) > duration('0s') && duration(self) <= duration('168h')",message="maxFailedAttemptBackoff must be positive and at most 168h"
	// +optional
	MaxFailedAttemptBackoff *metav1.Duration `json:"maxFailedAttemptBackoff,omitempty"`

	// StaleReviewTTL bounds how long an unchanged head review remains fresh.
	// +optional
	StaleReviewTTL *metav1.Duration `json:"staleReviewTTL,omitempty"`

	// CarryForward controls whether a pull request head that only brings in
	// base branch changes keeps the last review instead of getting a new one.
	// mergeOnly carries the last accepted passed or needs_changes review to a
	// head whose new commit merges the current base tip into the last
	// reviewed head, when the pull request's own diff matches the reviewed
	// diff file by file with the same complete patches, hunk line numbers
	// included, and the base changes touch no file the pull request changes.
	// A merge that shifts a hunk, resolves a conflict, or changes a file the
	// pull request touches gets a review.
	// Security-sensitive or needs_human reviews, reviews that did not see
	// every change, review commands and admitted review requests, and
	// monitors with StaleReviewTTL set are never carried. With a validation
	// image, Orka still validates the new head with a validation-only Task.
	// CI and readiness apply to a carried head as to any reviewed head. none
	// reviews every head. Defaults to mergeOnly.
	// +kubebuilder:validation:Enum=none;mergeOnly
	// +kubebuilder:default=mergeOnly
	// +optional
	CarryForward string `json:"carryForward,omitempty"`

	// Requesters limits who may request a pull request review by applying a
	// spec.targets.pullRequests.includeLabels or spec.repair.includeLabels
	// label. When set, a labelled pull request is reviewed only while the
	// account that last applied one of its present labels is admitted by
	// CodeOwners or Teams, and that account applying the label again reviews
	// the current head once more. Orka reads labellers from the GitHub issue
	// events API and checks them on every run, so a webhook sender is never
	// trusted. Lookups that fail or are refused admit nobody and are reported
	// in the ReviewRequestersReady condition. It requires
	// spec.targets.pullRequests.includeLabels, because without review labels
	// every pull request is reviewed. Unset keeps label-only review selection.
	// +optional
	Requesters *RepositoryMonitorReviewRequestersSpec `json:"requesters,omitempty"`

	// ExactEventEnabled enables exact-head review from repository events.
	// +optional
	ExactEventEnabled bool `json:"exactEventEnabled,omitempty"`

	// Publish controls deterministic GitHub pull request review publishing after review ingestion.
	// Publishing is disabled by default and V1 only supports neutral COMMENT reviews.
	// +optional
	Publish RepositoryMonitorReviewPublishSpec `json:"publish,omitempty"`
}

// RepositoryMonitorReviewRequestersSpec names the GitHub accounts allowed to
// request pull request reviews. An account is admitted when any configured
// source admits it.
// +kubebuilder:validation:XValidation:rule="has(self.codeOwners) || (has(self.teams) && size(self.teams) > 0)",message="requesters must set codeOwners or at least one team"
type RepositoryMonitorReviewRequestersSpec struct {
	// CodeOwners reads CODEOWNERS on the monitored base branch for pull
	// requests and the repository default branch for issue comments. It
	// checks .github/CODEOWNERS, CODEOWNERS, then docs/CODEOWNERS. Repository admits an account named as an owner on any
	// rule, or an active member of a team named as an owner on any rule, when
	// that account has write, maintain or admin permission on the repository.
	// Email owners are ignored. Reading the file requires Contents read
	// permission, and team owners require organization Members read permission.
	// +kubebuilder:validation:Enum=Repository
	// +optional
	CodeOwners string `json:"codeOwners,omitempty"`

	// Teams admits active members of these GitHub teams, written as
	// org/team-slug. Membership checks require organization Members read
	// permission, and the team must be visible to the monitor credential.
	// +listType=set
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Pattern=`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`
	// +optional
	Teams []string `json:"teams,omitempty"`
}

// RepositoryMonitorReviewPublishSpec configures safe GitHub review publishing.
type RepositoryMonitorReviewPublishSpec struct {
	// Enabled enables GitHub pull request review publishing. Defaults to false.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Mode selects whether Orka publishes only a deterministic summary or also eligible inline findings.
	// +kubebuilder:validation:Enum=summary_only;summary_with_inline_findings
	// +kubebuilder:default=summary_only
	// +optional
	Mode string `json:"mode,omitempty"`

	// Event is the GitHub review event to submit. V1 only supports COMMENT.
	// +kubebuilder:validation:Enum=COMMENT
	// +kubebuilder:default=COMMENT
	// +optional
	Event string `json:"event,omitempty"`

	// PostPassed controls whether clean/passed reviews are posted. Defaults to false.
	// +optional
	PostPassed *bool `json:"postPassed,omitempty"`

	// PostNeedsChanges controls whether needs_changes reviews are posted. Defaults to true.
	// +optional
	PostNeedsChanges *bool `json:"postNeedsChanges,omitempty"`

	// PostNeedsHuman controls whether needs_human reviews are posted. Defaults to true.
	// +optional
	PostNeedsHuman *bool `json:"postNeedsHuman,omitempty"`

	// PostSecuritySensitive allows public publishing of security_sensitive findings when true.
	// Defaults to false.
	// +optional
	PostSecuritySensitive bool `json:"postSecuritySensitive,omitempty"`

	// SameHeadPolicy controls a later review of a pull request head that Orka
	// already published a review for. skip leaves the published review as it
	// is. update rewrites the published review's summary when the later review
	// reaches a different verdict; its inline comments stay as first published.
	// +kubebuilder:validation:Enum=skip;update
	// +kubebuilder:default=skip
	// +optional
	SameHeadPolicy string `json:"sameHeadPolicy,omitempty"`

	// Inline controls optional inline review comments for eligible findings.
	// +optional
	Inline RepositoryMonitorReviewPublishInlineSpec `json:"inline,omitempty"`
}

// RepositoryMonitorReviewPublishInlineSpec configures optional inline GitHub review comments.
type RepositoryMonitorReviewPublishInlineSpec struct {
	// Enabled enables inline comments when Mode is summary_with_inline_findings.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MinPriority is the lowest finding priority eligible for inline comments. Defaults to P2.
	// +kubebuilder:validation:Enum=P0;P1;P2;P3
	// +kubebuilder:default=P2
	// +optional
	MinPriority string `json:"minPriority,omitempty"`

	// MaxComments caps inline comments per review. Defaults to 10.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=50
	// +optional
	MaxComments *int32 `json:"maxComments,omitempty"`
}

// RepositoryMonitorRepairSpec configures bounded repair behavior.
type RepositoryMonitorRepairSpec struct {
	// Enabled enables repair jobs.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// MaxRepairsPerPR bounds total automated repairs per PR.
	// +kubebuilder:default=5
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxRepairsPerPR *int32 `json:"maxRepairsPerPR,omitempty"`

	// MaxRepairsPerHead bounds automated repairs per PR head SHA.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxRepairsPerHead *int32 `json:"maxRepairsPerHead,omitempty"`

	// MaxValidationRetries bounds validation retries for one repair job.
	// +kubebuilder:default=2
	// +kubebuilder:validation:Minimum=0
	// +optional
	MaxValidationRetries *int32 `json:"maxValidationRetries,omitempty"`

	// AllowForkPullRequests lets repairs push to the head branch of a pull
	// request opened from a fork when its author allows edits from maintainers.
	// GitHub reports that permission only when one pull request is read, so a
	// pull request seen only in an inventory list is never repaired as a fork.
	// +optional
	AllowForkPullRequests bool `json:"allowForkPullRequests,omitempty"`
	// IncludeLabels limits automatic repair to pull requests with any of these
	// labels. Such a pull request is also reviewed, and each head is reviewed
	// before it is repaired: findings are fixed first, then CI checks the pull
	// request broke. The account that added the label must have the permission
	// spec.triggers.github.labels.requireActorPermission requires. It cannot
	// be combined with issue implementation.
	// +listType=set
	// +optional
	IncludeLabels []string `json:"includeLabels,omitempty"`
	// CIOnlyLabels marks pull requests whose CI is repaired without a review:
	// only checks the pull request broke are fixed, and no review or readiness
	// status is published unless the pull request is also selected for review.
	// The same label permission check applies. It cannot be combined with
	// issue implementation.
	// +listType=set
	// +optional
	CIOnlyLabels []string `json:"ciOnlyLabels,omitempty"`
	// CIEvidence configures the CI evidence fix_ci repair prompts carry.
	// +optional
	CIEvidence RepositoryMonitorRepairCIEvidenceSpec `json:"ciEvidence,omitempty"`

	// ExternalComments configures reading, repairing, replying to, and
	// optionally resolving unresolved pull request review threads written by
	// human reviewers and allowlisted review bots (such as coderabbitai[bot]).
	// +optional
	ExternalComments RepositoryMonitorRepairExternalCommentsSpec `json:"externalComments,omitempty"`

	// UpdateBranchStrategy selects how update_branch repairs bring a behind PR
	// branch up to date with its base branch.
	// - "merge" (default): calls GitHub's PUT /pulls/{number}/update-branch API.
	// - "rebase": replays the PR's commits cleanly onto the base commit inside
	//   the clean-room publisher (re-signing commits when spec.commit.signingCredentialRef
	//   is configured) and pushes with exact --force-with-lease CAS; aborts fail-closed
	//   if any commit conflicts.
	// +kubebuilder:validation:Enum=merge;rebase
	// +kubebuilder:default=merge
	// +optional
	UpdateBranchStrategy string `json:"updateBranchStrategy,omitempty"`

	// Settle makes automatic repair wait for a pull request head to settle
	// and then repair findings, external threads and broken CI in one round.
	// Unset, or with maxWait 0, repairs and reviews act on whatever has
	// arrived, as before. Commands sent through the API skip settling.
	// +optional
	Settle *RepositoryMonitorRepairSettleSpec `json:"settle,omitempty"`
}

// RepositoryMonitorRepairSettleSpec configures when a pull request head has
// settled. A head is settled when no new head has been pushed for QuietPeriod,
// every check run and commit status on it has completed (not counting the
// monitor's own readiness status), and every login in
// spec.repair.externalComments.allowedBots has submitted a review on it or
// ReviewerGrace has passed since the push. A head is also settled once MaxWait
// has passed since the push, and Orka then goes ahead with whatever has
// arrived. Reviews wait for the quiet period and reviewer grace, not for CI.
type RepositoryMonitorRepairSettleSpec struct {
	// QuietPeriod is how long a head must go without a new push. Defaults to 2m.
	// +optional
	QuietPeriod *metav1.Duration `json:"quietPeriod,omitempty"`

	// ReviewerGrace is how long after a push Orka waits for the allowlisted
	// review bots to review the head. Defaults to 10m.
	// +optional
	ReviewerGrace *metav1.Duration `json:"reviewerGrace,omitempty"`

	// MaxWait bounds the whole wait after a push. Defaults to 45m. Zero turns
	// settling off.
	// +optional
	MaxWait *metav1.Duration `json:"maxWait,omitempty"`
}

// RepositoryMonitorRepairExternalCommentsSpec configures trust-gated ingestion
// and reply/resolution for external pull request review threads.
type RepositoryMonitorRepairExternalCommentsSpec struct {
	// Enabled enables reading unresolved external review threads, triggering
	// fix repairs when eligible threads exist, and posting replies after the
	// repair commit is verified.
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// RequireAuthorPermission is the minimum GitHub repository permission a
	// human review-thread author must hold for their thread to enter repair
	// prompts. Supported values are write, maintain, and admin. Defaults to write.
	// +kubebuilder:validation:Enum=write;maintain;admin
	// +kubebuilder:default=write
	// +optional
	RequireAuthorPermission string `json:"requireAuthorPermission,omitempty"`

	// AllowedBots lists exact GitHub logins of review bots whose unresolved
	// review threads are trusted as repair input (for example, "coderabbitai[bot]").
	// Bot accounts do not have collaborator permissions and are admitted only
	// when explicitly listed here.
	// +listType=set
	// +kubebuilder:validation:MaxItems=32
	// +optional
	AllowedBots []string `json:"allowedBots,omitempty"`

	// ReplyOnFix posts a reply on each addressed review thread after the repair
	// commit is verified on the PR branch. Defaults to true when Enabled is true.
	// +optional
	ReplyOnFix *bool `json:"replyOnFix,omitempty"`

	// ResolveBots resolves allowlisted bot review threads after replying when
	// the repairer reports them fixed. Defaults to false.
	// +optional
	ResolveBots bool `json:"resolveBots,omitempty"`

	// ResolveOnFix resolves human reviewer threads after replying when the
	// repairer reports them fixed. Defaults to false so humans verify fixes
	// themselves unless explicitly opted in.
	// +optional
	ResolveOnFix bool `json:"resolveOnFix,omitempty"`
}

// RepositoryMonitorRepairCIEvidenceSpec configures the CI evidence fix_ci
// repair prompts carry. By default, evidence is structured only: check
// names, apps, statuses, conclusions, and IDs; annotation paths, lines, and
// levels; commit status contexts and states; and links to the monitored
// repository's GitHub check runs and Actions jobs.
type RepositoryMonitorRepairCIEvidenceSpec struct {
	// Text adds the free text of failing checks to fix_ci repair prompts:
	// check run output titles and summaries, annotation titles and messages,
	// and commit status descriptions. Orka redacts credential-shaped text,
	// but redaction cannot recognize every credential, and CI tools may print
	// values GitHub does not mask. The text is stored in the repair Task's
	// spec.prompt, which anyone who can read Tasks in the monitor namespace
	// can see, and is sent to the model provider, so it is off by default.
	// +kubebuilder:default=false
	// +optional
	Text bool `json:"text,omitempty"`

	// JobLogs fetches bounded, sanitized tail excerpts from failing GitHub
	// Actions job logs (GET /repos/{owner}/{repo}/actions/jobs/{job_id}/logs)
	// when Text is also true. Requires Actions read permission on
	// spec.forgeCredentialRef. Off by default because job logs can contain
	// unmasked CI output.
	// +kubebuilder:default=false
	// +optional
	JobLogs bool `json:"jobLogs,omitempty"`
}

// RepositoryMonitorPolicySpec configures monitor safety policy.
type RepositoryMonitorPolicySpec struct {
	// ProtectedLabels block automated review, repair, or merge according to policy.
	// +listType=set
	// +optional
	ProtectedLabels []string `json:"protectedLabels,omitempty"`

	// PauseLabels block further automation while present. Removing them permits fresh reconciliation.
	// +kubebuilder:default={"orka:pause"}
	// +listType=set
	// +optional
	PauseLabels []string `json:"pauseLabels,omitempty"`

	// AllowedRepositoryPermissions lists GitHub permissions allowed to issue write commands.
	// +kubebuilder:validation:items:Enum=admin;maintain;write
	// +listType=set
	// +optional
	AllowedRepositoryPermissions []string `json:"allowedRepositoryPermissions,omitempty"`

	// +kubebuilder:validation:XValidation:rule="has(self.name) && size(self.name) > 0",message="askReplyPolicySecretRef.name is required"
	// +optional
	AskReplyPolicySecretRef *corev1.LocalObjectReference `json:"askReplyPolicySecretRef,omitempty"`
}

// RepositoryMonitorValidationSpec configures isolated validation.
// +kubebuilder:validation:XValidation:rule="!has(self.unavailableExitCodes) || size(self.unavailableExitCodes) == 0 || (has(self.image) && size(self.image) > 0)",message="unavailableExitCodes requires image"
// +kubebuilder:validation:XValidation:rule="!has(self.unavailableExitCodes) || !self.unavailableExitCodes.exists(c, c == 125)",message="unavailableExitCodes cannot include 125, which the validation wrapper reports as exit 1"
type RepositoryMonitorValidationSpec struct {
	// Image is the digest-pinned repository-specific container image used for validation.
	// The reviewer chooses the validation command from the checked-out code.
	// The image must contain /bin/sh and every tool the repository expects the
	// reviewer to run.
	// +kubebuilder:validation:MaxLength=2048
	// +kubebuilder:validation:Pattern=`^[^\s@]+@sha256:[a-f0-9]{64}$`
	// +optional
	Image string `json:"image,omitempty"`

	// Mode is retained only so upgraded clusters preserve the legacy field.
	// Deprecated: validation scope is selected by the reviewer from repository evidence.
	// +kubebuilder:validation:Enum=off;changed;full
	// +optional
	Mode string `json:"mode,omitempty"`

	// Commands is retained only so upgraded clusters can detect and reject legacy
	// validation policies instead of silently treating them as disabled.
	// Deprecated: configure a digest-pinned image and let the reviewer select one command.
	// +optional
	Commands []string `json:"commands,omitempty"`

	// UnavailableExitCodes lists exit codes that the validation image uses for
	// environment failures, such as setup problems, stale caches or missing
	// tools. A validation command that exits with one of these codes, or whose
	// container is OOMKilled, ends as environment_failed and does not count
	// against the change. Codes 0-2 are reserved for ordinary tool failures, 125
	// is reserved for the validation wrapper, and 128 and above encode signals,
	// so none of them may be listed.
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:Minimum=3
	// +kubebuilder:validation:items:Maximum=127
	// +listType=set
	// +optional
	UnavailableExitCodes []int32 `json:"unavailableExitCodes,omitempty"`

	// OutputTailBytes keeps the last N bytes of the validation command's
	// combined stdout and stderr, redacted inside the validation container and
	// again by the controller, as untrusted review evidence. The reviewer, the
	// review record and repair Tasks can read it. 0 (the default) discards all
	// output. When enabled, the capturing process and its threads count
	// against the validation process limit, leaving the command a few fewer.
	// The capturing process reaps orphaned descendants of the command.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=4096
	// +optional
	OutputTailBytes *int32 `json:"outputTailBytes,omitempty"`

	// Resources sets CPU and memory for the validation container. Omitted values
	// keep the defaults: requests 100m CPU and 512Mi memory, limits 1 CPU and 2Gi memory.
	// +optional
	Resources *RepositoryMonitorValidationResources `json:"resources,omitempty"`

	// Timeout bounds one validation Task, including its checkout. Default 45m.
	// +kubebuilder:validation:XValidation:rule="duration(self) >= duration('1m') && duration(self) <= duration('90m')",message="timeout must be between 1m and 90m"
	// +optional
	Timeout *metav1.Duration `json:"timeout,omitempty"`
}

// RepositoryMonitorValidationResources sets the CPU and memory of a validation container.
type RepositoryMonitorValidationResources struct {
	// Requests are the CPU and memory the validation container reserves.
	// +optional
	Requests *RepositoryMonitorValidationResourceList `json:"requests,omitempty"`

	// Limits are the CPU and memory the validation container may use.
	// +optional
	Limits *RepositoryMonitorValidationResourceList `json:"limits,omitempty"`
}

// RepositoryMonitorValidationResourceList holds the resources a validation container may set.
type RepositoryMonitorValidationResourceList struct {
	// CPU is the CPU quantity.
	// +optional
	CPU *resource.Quantity `json:"cpu,omitempty"`

	// Memory is the memory quantity.
	// +optional
	Memory *resource.Quantity `json:"memory,omitempty"`
}

// RepositoryMonitorStatus defines the observed state of RepositoryMonitor.
type RepositoryMonitorStatus struct {
	// Phase describes the high-level monitor lifecycle state.
	// +optional
	Phase string `json:"phase,omitempty"`

	// LastRunID is the most recent monitor run identifier stored in SQLite.
	// +optional
	LastRunID string `json:"lastRunID,omitempty"`

	// LastRunTime is the completion time of the most recent run, regardless of success.
	// +optional
	LastRunTime *metav1.Time `json:"lastRunTime,omitempty"`

	// LastSuccessfulRunTime is the completion time of the most recent successful run.
	// +optional
	LastSuccessfulRunTime *metav1.Time `json:"lastSuccessfulRunTime,omitempty"`

	// ObservedGeneration is the latest spec generation reflected in status.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// OpenPullRequests is the current count of open pull requests seen by the monitor.
	// +optional
	OpenPullRequests int32 `json:"openPullRequests,omitempty"`

	// PendingReviews is the count of items waiting for review.
	// +optional
	PendingReviews int32 `json:"pendingReviews,omitempty"`

	// ActiveRepairs is the count of repair jobs currently active.
	// +optional
	ActiveRepairs int32 `json:"activeRepairs,omitempty"`

	// BlockedItems is the count of items blocked by policy, failures, or human action.
	// +optional
	BlockedItems int32 `json:"blockedItems,omitempty"`

	// MergeReadyItems is the count of items ready for merge.
	// +optional
	MergeReadyItems int32 `json:"mergeReadyItems,omitempty"`

	// OpenIssues is the current count of open issues seen by the monitor.
	// +optional
	OpenIssues int32 `json:"openIssues,omitempty"`

	// PendingIssueActions is the count of issues waiting for a queued workflow action.
	// +optional
	PendingIssueActions int32 `json:"pendingIssueActions,omitempty"`

	// BlockedIssues is the count of issues blocked by guard labels or workflow policy.
	// +optional
	BlockedIssues int32 `json:"blockedIssues,omitempty"`

	// Conditions represent the current state of the repository monitor.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Repo",type=string,JSONPath=`.spec.repository`
// +kubebuilder:printcolumn:name="Branch",type=string,JSONPath=`.spec.branch`
// +kubebuilder:printcolumn:name="Schedule",type=string,JSONPath=`.spec.schedule`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Pending",type=integer,JSONPath=`.status.pendingReviews`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// RepositoryMonitor is the Schema for repository maintainer automation.
type RepositoryMonitor struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RepositoryMonitorSpec   `json:"spec,omitempty"`
	Status RepositoryMonitorStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RepositoryMonitorList contains a list of RepositoryMonitor resources.
type RepositoryMonitorList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RepositoryMonitor `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RepositoryMonitor{}, &RepositoryMonitorList{})
}
