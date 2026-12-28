/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package labels

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"
)

const (
	maxLabelValueLength = 63
)

const (
	TaskFinalizer = "orka.ai/cleanup"

	LabelTask                      = "orka.ai/task"
	LabelTaskType                  = "orka.ai/task-type"
	LabelAgentName                 = "orka.ai/agent-name"
	LabelAgentUID                  = "orka.ai/agent-uid"
	LabelParentTask                = "orka.ai/parent-task"
	LabelScheduledRun              = "orka.ai/scheduled-run"
	LabelCreatedBy                 = "orka.ai/created-by"
	LabelAgentRole                 = "orka.ai/agent-role"
	LabelCoordinator               = "orka.ai/coordinator"
	LabelDelegatedAgent            = "orka.ai/delegated-agent"
	LabelIteration                 = "orka.ai/iteration"
	LabelIterationGroup            = "orka.ai/iteration-group"
	LabelPurpose                   = "orka.ai/purpose"
	LabelManaged                   = "orka.ai/managed"
	LabelChatSession               = "orka.ai/chat-session"
	LabelSecurityTarget            = "orka.ai/security-target"
	LabelSecurityScanID            = "orka.ai/security-scan-id"
	LabelSecurityMode              = "orka.ai/security-scan-mode"
	LabelSecurityStage             = "orka.ai/security-stage"
	LabelSecurityScope             = "orka.ai/security-scope"
	LabelSecuritySliceID           = "orka.ai/security-slice-id"
	LabelSecurityFindingID         = "orka.ai/security-finding-id"
	LabelPlatformIdentity          = "orka.ai/platform-identity"
	PlatformIdentityValue          = "true"
	LabelGitHubEvent               = "orka.ai/github-event"
	LabelGitHubAction              = "orka.ai/github-action"
	LabelGitHubRepository          = "orka.ai/github-repository"
	LabelGitHubTarget              = "orka.ai/github-target"
	LabelGitHubNumber              = "orka.ai/github-number"
	LabelRepositoryMonitor         = "orka.ai/repository-monitor"
	LabelMonitorRun                = "orka.ai/monitor-run"
	LabelReviewSupersessionPending = "orka.ai/review-supersession-pending"
	LabelTransactionID             = "orka.ai/transaction-id"
	LabelAuthProfile               = "orka.ai/auth-profile"

	AnnotationCoordinationDepth               = "orka.ai/coordination-depth"
	AnnotationTransactionID                   = "orka.ai/transaction-id"
	AnnotationContextTokenProfile             = "orka.ai/context-token-profile"
	AnnotationTransactionIssuer               = "orka.ai/transaction-issuer"
	AnnotationTransactionSubject              = "orka.ai/transaction-subject"
	AnnotationTransactionRequestingWorkload   = "orka.ai/transaction-requesting-workload"
	AnnotationTransactionScope                = "orka.ai/transaction-scope"
	AnnotationTransactionContextDigest        = "orka.ai/transaction-context-digest"
	AnnotationRequesterContextDigest          = "orka.ai/requester-context-digest"
	AnnotationTransactionTokenSecret          = "orka.ai/transaction-token-secret"
	AnnotationTransactionTokenPending         = "orka.ai/transaction-token-pending"
	AnnotationTransactionTokenPendingSince    = "orka.ai/transaction-token-pending-since"
	AnnotationAutoRetry                       = "orka.ai/auto-retry"
	AnnotationMaxRetries                      = "orka.ai/max-retries"
	AnnotationRetryCount                      = "orka.ai/retry-count"
	AnnotationOriginalPrompt                  = "orka.ai/original-prompt"
	AnnotationParentTaskName                  = "orka.ai/parent-task-name"
	AnnotationParentTaskUID                   = "orka.ai/parent-task-uid"
	AnnotationParentTaskNamespace             = "orka.ai/parent-task-namespace"
	AnnotationCancelRequested                 = "orka.ai/cancel-requested"
	AnnotationNativeSessionCapture            = "orka.ai/native-session-capture"
	AnnotationNativeSessionInstallUnresolved  = "orka.ai/native-session-install-unresolved"
	AnnotationACPQueuedAt                     = "orka.ai/acp-queued-at"
	AnnotationReviewSupersessionHead          = "orka.ai/review-supersession-head"
	AnnotationReviewSupersessionRun           = "orka.ai/review-supersession-run"
	AnnotationReviewSupersessionRecovered     = "orka.ai/review-supersession-recovered"
	AnnotationReviewSupersessionCleanupWake   = "orka.ai/review-supersession-cleanup-wake"
	AnnotationRequestedBySource               = "orka.ai/requested-by-source"
	AnnotationRequestedByStamp                = "orka.ai/requested-by-stamp"
	AnnotationDelegationEffectID              = "orka.ai/delegation-effect-id"
	AnnotationForkSourceTask                  = "orka.ai/fork-source-task"
	AnnotationForkSourceSeq                   = "orka.ai/fork-source-seq"
	AnnotationForkContextTruncated            = "orka.ai/fork-context-truncated"
	AnnotationGitHubDelivery                  = "orka.ai/github-delivery"
	AnnotationGitHubLabel                     = "orka.ai/github-label"
	AnnotationGitHubAction                    = "orka.ai/github-action"
	AnnotationGitHubRepository                = "orka.ai/github-repository"
	AnnotationGitHubNumber                    = "orka.ai/github-number"
	AnnotationGitHubURL                       = "orka.ai/github-url"
	AnnotationGitHubSender                    = "orka.ai/github-sender"
	AnnotationPRMonitorName                   = "orka.ai/pr-monitor-name"
	AnnotationRepositoryMonitorName           = "orka.ai/repository-monitor-name"
	AnnotationMonitorCommandID                = "orka.ai/monitor-command-id"
	AnnotationMonitorReviewCreated            = "orka.ai/monitor-review-created"
	AnnotationMonitorRunID                    = "orka.ai/monitor-run-id"
	AnnotationMonitorReviewLabelRequest       = "orka.ai/review-label-request"
	AnnotationMonitorItemKind                 = "orka.ai/monitor-item-kind"
	AnnotationMonitorItemNumber               = "orka.ai/monitor-item-number"
	AnnotationMonitorHeadSHA                  = "orka.ai/monitor-head-sha"
	AnnotationRepositoryValidationImage       = "orka.ai/repository-validation-image"
	AnnotationRepositoryValidationSettings    = "orka.ai/repository-validation-settings"
	AnnotationValidationBaselineDigest        = "orka.ai/validation-baseline-digest"
	AnnotationValidationBaselineSize          = "orka.ai/validation-baseline-size"
	AnnotationValidationBaselineRequestDigest = "orka.ai/validation-baseline-request-digest"
	AnnotationValidationDeltaDigest           = "orka.ai/validation-delta-digest"
	AnnotationValidationDeltaSize             = "orka.ai/validation-delta-size"
	AnnotationValidationDeltaRelativeRoot     = "orka.ai/validation-delta-relative-root"
	AnnotationValidationDeltaRequestDigest    = "orka.ai/validation-delta-request-digest"
	AnnotationValidationDeltaCapabilitySecret = "orka.ai/validation-delta-capability-secret"
	AnnotationDependencyBundleClaim           = "orka.ai/dependency-bundle-claim"
	AnnotationDependencyBundleDigest          = "orka.ai/dependency-bundle-digest"
	AnnotationDependencyBundleEcosystem       = "orka.ai/dependency-bundle-ecosystem"
	AnnotationDependencyResolverMirrorURL     = "orka.ai/dependency-resolver-mirror-url"
	AnnotationVerificationBackend             = "orka.ai/verification-backend"
	AnnotationAgentReadOnly                   = "orka.ai/agent-read-only"
	AnnotationAgentRuntimeAuthOnly            = "orka.ai/agent-runtime-auth-only"
	AnnotationSecurityReviewAttempt           = "orka.ai/security-review-attempt"
	AnnotationSecurityValidationAttempt       = "orka.ai/security-validation-attempt"
	AnnotationWorkspaceInitContainer          = "orka.ai/workspace-init-container"
	AnnotationDisableCoordinationToolInject   = "orka.ai/disable-coordination-tool-injection"
	AnnotationApprovalDecidedAt               = "orka.ai/approval-decided-at"
	AnnotationApprovalDecisionID              = "orka.ai/approval-decision-id"
	AnnotationApprovalDecisionStatus          = "orka.ai/approval-decision-status"
	AnnotationApprovalDecisionSeq             = "orka.ai/approval-decision-seq"
	AnnotationApprovalResumedSeq              = "orka.ai/approval-resumed-seq"
	AnnotationTraceParent                     = "orka.ai/traceparent"
	AnnotationTraceState                      = "orka.ai/tracestate"
	AnnotationTraceBaggage                    = "orka.ai/baggage"
)

const AnnotationRepositoryValidationCommandDigest = "orka.ai/repository-validation-command-digest"

const (
	LabelContinuationOf                 = "orka.ai/continuation-of"
	AnnotationContinuationOfName        = "orka.ai/continuation-of-name"
	AnnotationContinuationOfUID         = "orka.ai/continuation-of-uid"
	AnnotationContinuationIndex         = "orka.ai/continuation-index"
	AnnotationContinuationChainDeadline = "orka.ai/continuation-chain-deadline"
	ContinuationLinkFinalizer           = "orka.ai/continuation-link"
	AnnotationCancelWait                = "orka.ai/cancel-wait"
)

const LabelDependencyBundles = "orka.ai/dependency-bundles"

const LabelWorkspaceAttachment = "workspace.orka.ai/attachment-for"

const ACPSuspendQuotaLeaseNamePrefix = "acp-suspend-quota-"

const ACPWorkspaceRetentionFenceLeaseNamePrefix = "acp-retention-fence-"

const (
	TaskAdmissionNamespaceLedgerNamePrefix = "orka-task-admission-"
	TaskAdmissionChildrenLedgerNamePrefix  = "orka-child-admission-"
)

func SelectorValue(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}

	if len(value) <= maxLabelValueLength && isValidLabelValue(value) {
		return value
	}

	normalized := normalizeLabelValue(value)
	if len(normalized) <= maxLabelValueLength && isValidLabelValue(normalized) {
		return normalized
	}

	hash := shortHash(value)
	maxPrefixLength := max(1, maxLabelValueLength-len(hash)-1)
	prefix := normalized
	if len(prefix) > maxPrefixLength {
		prefix = prefix[:maxPrefixLength]
	}
	prefix = trimLabelValueEdges(prefix)
	if prefix == "" {
		prefix = "label"
	}

	return prefix + "-" + hash
}

func ParentTaskName(labelSet, annotationSet map[string]string) string {
	if annotationSet != nil {
		if parentName := strings.TrimSpace(annotationSet[AnnotationParentTaskName]); parentName != "" {
			return parentName
		}
	}
	if labelSet == nil {
		return ""
	}
	return strings.TrimSpace(labelSet[LabelParentTask])
}

func shortHash(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:12]
}

func normalizeLabelValue(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	var out strings.Builder
	out.Grow(len(value))

	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out.WriteRune(r)
		case r == '-', r == '_', r == '.':
			out.WriteRune(r)
		default:
			out.WriteRune('-')
		}
	}

	result := trimLabelValueEdges(out.String())
	if result == "" {
		return "label"
	}
	return result
}

func trimLabelValueEdges(value string) string {
	return strings.TrimFunc(value, func(r rune) bool {
		return !isAlphaNum(r)
	})
}

func isValidLabelValue(value string) bool {
	if len(value) > maxLabelValueLength {
		return false
	}
	if value == "" {
		return true
	}

	for i, r := range value {
		if i == 0 || i == len(value)-1 {
			if !isAlphaNum(r) {
				return false
			}
			continue
		}

		if !isAlphaNum(r) && r != '-' && r != '_' && r != '.' {
			return false
		}
	}

	return true
}

func isAlphaNum(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
}

const RequestedBySourceAPI = "api"

const AHPNamePrefix = "ahp-"

const (
	LabelAHPTurn      = "orka.ai/ahp-turn"
	LabelAHPTurnValue = "true"
)

const LabelChatSessionEpoch = "orka.ai/chat-session-epoch"

const LabelChatSessionNamespace = "orka.ai/chat-session-namespace"

func SessionEpoch(createdAt time.Time) string {
	return strconv.FormatInt(createdAt.UTC().UnixNano(), 10)
}
