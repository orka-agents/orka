package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorAskReplyProvenanceVersion = "orka.askReplyDecision.v1"
	repositoryMonitorAskReplyResultAllowed     = "allowed"
	repositoryMonitorAskReplyResultDenied      = "denied"
)

var errRepositoryMonitorAskReplyDecisionNotStored = errors.New("ask reply decision was not stored; the reply is not sent")

type repositoryMonitorAskReplyProvenance struct {
	SchemaVersion  string             `json:"schemaVersion"`
	GateVersion    string             `json:"gateVersion"`
	Result         string             `json:"result"`
	Rules          []replypolicy.Rule `json:"rules"`
	CommandEventID string             `json:"commandEventID"`
	TaskUID        types.UID          `json:"taskUID"`
	BindingDigest  string             `json:"bindingDigest,omitempty"`
	InputDigest    string             `json:"inputDigest"`
	PolicyDigest   string             `json:"policyDigest,omitempty"`
	LabelDigest    string             `json:"labelDigest"`
	ReplyDigest    string             `json:"replyDigest"`
}

type repositoryMonitorAskReplyLabels struct {
	RepositoryVisibility string `json:"repositoryVisibility"`
	AuthorAssociation    string `json:"authorAssociation"`
}

type repositoryMonitorAskReplyInput struct {
	Raw             string                          `json:"raw"`
	Posted          string                          `json:"posted"`
	InScope         bool                            `json:"inScope"`
	AgentConfigured bool                            `json:"agentConfigured"`
	Labels          repositoryMonitorAskReplyLabels `json:"labels"`
}

type repositoryMonitorAskReplyPolicyIdentity struct {
	Namespace       string    `json:"namespace"`
	Name            string    `json:"name"`
	UID             types.UID `json:"uid"`
	ResourceVersion string    `json:"resourceVersion"`
}

type repositoryMonitorAskReplyEvaluation struct {
	input        replypolicy.Input
	policyDigest string
	decision     replypolicy.Decision
}

type repositoryMonitorAskReplyDecision struct {
	allowed    bool
	provenance string
}

func repositoryMonitorAskReplyDigest(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", errors.New("could not digest the ask reply decision")
	}
	return store.CanonicalBytesDigest(encoded), nil
}

func repositoryMonitorAskReplyPolicyDigest(secret *corev1.Secret) (string, error) {
	return repositoryMonitorAskReplyDigest(repositoryMonitorAskReplyPolicyIdentity{
		Namespace: secret.Namespace, Name: secret.Name, UID: secret.UID, ResourceVersion: secret.ResourceVersion,
	})
}

func (e repositoryMonitorAskReplyEvaluation) provenanceJSON(reply repositoryMonitorAskReply) (string, error) {
	replyLabels := repositoryMonitorAskReplyLabels{RepositoryVisibility: e.input.RepositoryVisibility, AuthorAssociation: e.input.AuthorAssociation}
	labelDigest, err := repositoryMonitorAskReplyDigest(replyLabels)
	if err != nil {
		return "", err
	}
	inputDigest, err := repositoryMonitorAskReplyDigest(repositoryMonitorAskReplyInput{
		Raw: e.input.Raw, Posted: e.input.Posted, InScope: e.input.InScope, AgentConfigured: e.input.AgentConfigured, Labels: replyLabels,
	})
	if err != nil {
		return "", err
	}
	provenance := repositoryMonitorAskReplyProvenance{
		SchemaVersion:  repositoryMonitorAskReplyProvenanceVersion,
		GateVersion:    e.decision.Version,
		Result:         repositoryMonitorAskReplyResultDenied,
		Rules:          append([]replypolicy.Rule{}, e.decision.Rules...),
		CommandEventID: reply.command.ID,
		TaskUID:        reply.task.UID,
		InputDigest:    inputDigest,
		PolicyDigest:   e.policyDigest,
		LabelDigest:    labelDigest,
		ReplyDigest:    repositoryMonitorCommandContextDigest(reply.posted),
	}
	if e.decision.Allowed {
		provenance.Result = repositoryMonitorAskReplyResultAllowed
	}
	if binding := executionBinding(reply.task); binding != nil {
		provenance.BindingDigest = binding.BindingDigest
	}
	encoded, err := json.Marshal(provenance)
	if err != nil {
		return "", errors.New("could not encode the ask reply decision")
	}
	return string(encoded), nil
}

func (r *RepositoryMonitorReconciler) beginRepositoryMonitorAskDecision(ctx context.Context, action *store.WorkAction) error {
	action.Phase = repositoryMonitorAskPhaseRecording
	return r.Store.UpdateWorkAction(ctx, action)
}

func (r *RepositoryMonitorReconciler) withholdInterruptedAskReply(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, action *store.WorkAction) (bool, error) {
	encoded, err := json.Marshal(repositoryMonitorAskReplyProvenance{
		SchemaVersion:  repositoryMonitorAskReplyProvenanceVersion,
		GateVersion:    replypolicy.Version,
		Result:         repositoryMonitorAskReplyResultDenied,
		Rules:          []replypolicy.Rule{replypolicy.RuleGateError},
		CommandEventID: command.ID,
	})
	if err != nil {
		return false, err
	}
	return r.withholdRepositoryMonitorAskReply(ctx, monitor, command, action, string(encoded))
}

func newRepositoryMonitorAskReplyMutation(command *store.CommandEvent, action *store.WorkAction, status, provenance string) *store.GitHubMutationRecord {
	return &store.GitHubMutationRecord{
		Status: status,
		ID:     repositoryMonitorAskReplyMutationID(command), CommandEventID: command.ID, Operation: repositoryMonitorAskReplyOperation,
		TargetKind: command.Kind, TargetNumber: command.Number, TargetSHA: action.TargetSHA, Reason: repositoryMonitorAskReplyReason,
		ProvenanceJSON: provenance,
	}
}

func (r *RepositoryMonitorReconciler) startRepositoryMonitorAskReply(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, mutation *store.GitHubMutationRecord) (*store.GitHubMutationRecord, error) {
	provenance, requestDigest := mutation.ProvenanceJSON, mutation.RequestDigest
	if err := r.recordRepositoryMonitorGitHubMutation(ctx, monitor, mutation); err != nil {
		return nil, err
	}
	if provenance == "" || mutation.Status != repositoryMonitorAutomergeStateStarted {
		return mutation, nil
	}
	stored, err := r.Store.GetGitHubMutationRecord(ctx, monitor.Namespace, mutation.ID)
	if err != nil {
		return nil, err
	}
	if stored.Status != repositoryMonitorAutomergeStateStarted || stored.ProvenanceJSON != provenance || stored.RequestDigest != requestDigest {
		return nil, errRepositoryMonitorAskReplyDecisionNotStored
	}
	return stored, nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAskApprovalCurrent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, mutation *store.GitHubMutationRecord) bool {
	var live corev1alpha1.RepositoryMonitor
	key := types.NamespacedName{Namespace: monitor.Namespace, Name: monitor.Name}
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, key, &live); err != nil {
		return false
	}
	if live.UID != monitor.UID || live.Generation != monitor.Generation || live.DeletionTimestamp != nil ||
		repositoryMonitorSuspended(&live) || !live.Spec.Triggers.GitHub.Comments.Enabled {
		return false
	}
	if !repositoryMonitorAskReplyGated(&live) {
		return !repositoryMonitorAskReplyGated(monitor) && mutation.ProvenanceJSON == ""
	}
	if !repositoryMonitorAskReplyGated(monitor) || repositoryMonitorAskPolicyPin(&live) != repositoryMonitorAskPolicyPin(monitor) {
		return false
	}
	var approval repositoryMonitorAskReplyProvenance
	if json.Unmarshal([]byte(mutation.ProvenanceJSON), &approval) != nil || approval.Result != repositoryMonitorAskReplyResultAllowed || approval.PolicyDigest == "" {
		return false
	}
	_, digest, err := r.loadRepositoryMonitorAskReplyPolicy(ctx, &live)
	return err == nil && digest == approval.PolicyDigest
}

func (r *RepositoryMonitorReconciler) withholdRepositoryMonitorAskReply(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, action *store.WorkAction, provenance string) (bool, error) {
	mutation := newRepositoryMonitorAskReplyMutation(command, action, repositoryMonitorAutomergeStateBlocked, provenance)
	if err := r.recordRepositoryMonitorGitHubMutation(ctx, monitor, mutation); err != nil {
		return false, err
	}
	return r.settleRepositoryMonitorAskReply(ctx, monitor, command, action, mutation)
}

func (r *RepositoryMonitorReconciler) settleRepositoryMonitorAskReply(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, action *store.WorkAction, mutation *store.GitHubMutationRecord) (bool, error) {
	switch mutation.Status {
	case repositoryMonitorRunPhaseSucceeded:
		return true, r.finishRepositoryMonitorAskCommand(ctx, command, action, repositoryMonitorWorkActionStatusSucceeded, "")
	case repositoryMonitorAutomergeStateBlocked:
		if err := r.recordRepositoryMonitorAskReplyWithheld(ctx, monitor, command, action); err != nil {
			return false, err
		}
		return true, r.finishRepositoryMonitorAskCommand(ctx, command, action, repositoryMonitorWorkActionStatusBlocked, "")
	default:
		return true, r.finishRepositoryMonitorAskCommand(ctx, command, action, repositoryMonitorWorkActionStatusFailed, "an earlier reply attempt did not finish; it is not retried")
	}
}

func repositoryMonitorAskReplyWithheldEventID(monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent) string {
	return store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, command.Kind, command.Number, "", repositoryMonitorEventAskReplyWithheld, command.ID)
}

func (r *RepositoryMonitorReconciler) recordRepositoryMonitorAskReplyWithheld(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, command *store.CommandEvent, action *store.WorkAction) error {
	return r.createMonitorEventWithID(ctx, repositoryMonitorAskReplyWithheldEventID(monitor, command), monitor, "", command.Kind, command.Number, action.TargetSHA, repositoryMonitorEventAskReplyWithheld,
		fmt.Sprintf("Ask reply on %s #%d was withheld", command.Kind, command.Number),
		map[string]any{
			commandEventIDField:                       command.ID,
			store.RepositoryMonitorEventDecisionField: store.RepositoryMonitorDecisionBlocked,
		})
}
