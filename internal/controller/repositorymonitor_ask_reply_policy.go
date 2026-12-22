package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/replypolicy"
	"github.com/orka-agents/orka/internal/store"
)

const (
	repositoryMonitorEventAskReplyWithheld   = "ask_reply_withheld"
	repositoryMonitorAskReplyWithheldReason  = "reply withheld by the ask reply policy"
	repositoryMonitorAskPolicyUnusableReason = "spec.policy.askReplyPolicySecretRef does not name a usable reply policy Secret"
	repositoryMonitorAskPolicyRuntimeReason  = "spec.agents.researcher must use the built-in claude or opencode runtime when an ask reply policy is set"
	repositoryMonitorAskPolicyConfigReason   = "the researcher has a system prompt, soul or skills, so the reply policy Secret must set " + replypolicy.AgentConfigurationKey
)

type repositoryMonitorAskReply struct {
	monitor    *corev1alpha1.RepositoryMonitor
	command    *store.CommandEvent
	action     *store.WorkAction
	task       *corev1alpha1.Task
	owner      string
	repository string
	token      string
	raw        string
	posted     string
}

func repositoryMonitorAskReplyGated(monitor *corev1alpha1.RepositoryMonitor) bool {
	return monitor.Spec.Policy.AskReplyPolicySecretRef != nil
}

func (r *RepositoryMonitorReconciler) checkRepositoryMonitorAskReplyPolicy(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, ref *corev1alpha1.AgentReference) error {
	if !repositoryMonitorAskReplyGated(monitor) {
		return nil
	}
	policy, err := r.loadRepositoryMonitorAskReplyPolicy(ctx, monitor)
	if apierrors.IsNotFound(err) || errors.Is(err, replypolicy.ErrInvalid) {
		return &errRepositoryMonitorAskTarget{reason: repositoryMonitorAskPolicyUnusableReason}
	}
	if err != nil {
		return err
	}
	configured, reason, err := r.repositoryMonitorGatedAskAgent(ctx, monitor, ref)
	switch {
	case err != nil:
		return err
	case reason != "":
		return &errRepositoryMonitorAskTarget{reason: reason}
	case configured && !policy.LabelsAgentConfiguration():
		return &errRepositoryMonitorAskTarget{reason: repositoryMonitorAskPolicyConfigReason}
	default:
		return nil
	}
}

func (r *RepositoryMonitorReconciler) loadRepositoryMonitorAskReplyPolicy(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (*replypolicy.Policy, error) {
	name := localObjectReferenceName(monitor.Spec.Policy.AskReplyPolicySecretRef)
	if name == "" {
		return nil, replypolicy.ErrInvalid
	}
	var secret corev1.Secret
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: name}, &secret); err != nil {
		return nil, err
	}
	return replypolicy.Parse(secret.Data)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGatedAskAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, ref *corev1alpha1.AgentReference) (bool, string, error) {
	agent, reason, message, err := r.resolveRepositoryMonitorAgent(ctx, monitor, "researcher", ref)
	if err != nil {
		return false, "", err
	}
	if reason != "" {
		return false, message, nil
	}
	cli := agent.Spec.Runtime
	if cli == nil || cli.RuntimeRef != nil || (cli.Type != corev1alpha1.AgentRuntimeClaude && cli.Type != corev1alpha1.AgentRuntimeOpencode) {
		return false, repositoryMonitorAskPolicyRuntimeReason, nil
	}
	return agent.Spec.SystemPrompt != nil || agent.Spec.Soul != nil || len(agent.Spec.Skills) > 0 || len(cli.Skills) > 0, "", nil
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAskReplyAllowed(ctx context.Context, reply repositoryMonitorAskReply) (bool, error) {
	monitor, command := reply.monitor, reply.command
	if !repositoryMonitorAskReplyGated(monitor) {
		return true, nil
	}
	eventID := store.RepositoryMonitorEventID(monitor.Namespace, monitor.Name, command.Kind, command.Number, "", repositoryMonitorEventAskReplyWithheld, command.ID)
	withheld, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: eventID, Limit: 1})
	if err != nil || len(withheld) > 0 {
		return false, err
	}
	decision := r.evaluateRepositoryMonitorAskReply(ctx, reply)
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if decision.Allowed {
		return true, nil
	}
	return false, r.createMonitorEventWithID(ctx, eventID, monitor, "", command.Kind, command.Number, reply.action.TargetSHA, repositoryMonitorEventAskReplyWithheld,
		fmt.Sprintf("Ask reply on %s #%d was withheld", command.Kind, command.Number),
		map[string]any{
			commandEventIDField:                       command.ID,
			store.RepositoryMonitorEventDecisionField: store.RepositoryMonitorDecisionBlocked,
		})
}

func (r *RepositoryMonitorReconciler) evaluateRepositoryMonitorAskReply(ctx context.Context, reply repositoryMonitorAskReply) replypolicy.Decision {
	input := replypolicy.Input{Raw: reply.raw, Posted: reply.posted, AuthorAssociation: reply.command.AuthorAssociation}
	policy, err := r.loadRepositoryMonitorAskReplyPolicy(ctx, reply.monitor)
	if err != nil {
		return replypolicy.Evaluate(nil, input)
	}
	if repositoryMonitorAskReplyInScope(reply) {
		configured, reason, agentErr := r.repositoryMonitorGatedAskAgent(ctx, reply.monitor, reply.task.Spec.AgentRef)
		input.InScope = agentErr == nil && reason == ""
		input.AgentConfigured = configured
	}
	input.RepositoryVisibility = r.repositoryMonitorAskRepositoryVisibility(ctx, reply.owner, reply.repository, reply.token)
	return replypolicy.Evaluate(policy, input)
}

func repositoryMonitorAskReplyInScope(reply repositoryMonitorAskReply) bool {
	command, action, task := reply.command, reply.action, reply.task
	if command.Intent != repositoryMonitorCommandIntentAsk || action.DesiredAction != repositoryMonitorCommandIntentAsk ||
		action.CommandEventID != command.ID || action.TargetKind != command.Kind || action.TargetNumber != command.Number {
		return false
	}
	commentURL := repositoryMonitorAskCommentURL(command.CommentURL, reply.owner, reply.repository)
	if !strings.Contains(commentURL, fmt.Sprintf("/%d#issuecomment-", command.Number)) {
		return false
	}
	expected := (&RepositoryMonitorReconciler{}).buildRepositoryMonitorAskTask(reply.monitor, command, &repositoryMonitorAskTarget{Kind: command.Kind, Number: command.Number}, reply.owner, reply.repository, corev1alpha1.AgentReference{}, nil)
	for key, value := range expected.Labels {
		if task.Labels[key] != value {
			return false
		}
	}
	for key, value := range expected.Annotations {
		if task.Annotations[key] != value {
			return false
		}
	}
	candidate := task.DeepCopy()
	candidate.Labels, candidate.Annotations = expected.Labels, expected.Annotations
	return repositoryMonitorAskTaskKeepsContract(reply.monitor, command, reply.owner, reply.repository, candidate)
}

func (r *RepositoryMonitorReconciler) repositoryMonitorAskRepositoryVisibility(ctx context.Context, owner, repository, token string) string {
	baseURL := strings.TrimRight(r.GitHubAPIBaseURL, "/")
	if baseURL == "" {
		baseURL = repositoryMonitorDefaultGitHubAPIBaseURL
	}
	endpoint := fmt.Sprintf("%s/repos/%s/%s", baseURL, url.PathEscape(owner), url.PathEscape(repository))
	var response struct {
		FullName   string `json:"full_name"`
		Visibility string `json:"visibility"`
		Private    *bool  `json:"private"`
	}
	if err := r.fetchRepositoryMonitorGitHubJSON(ctx, endpoint, token, repositoryMonitorGitHubRead{operation: "repository request"}, &response); err != nil {
		return ""
	}
	if !strings.EqualFold(response.FullName, owner+"/"+repository) || response.Private == nil ||
		*response.Private == (response.Visibility == replypolicy.VisibilityPublic) {
		return ""
	}
	return response.Visibility
}
