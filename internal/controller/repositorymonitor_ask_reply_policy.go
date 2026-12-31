package controller

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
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
	repositoryMonitorAskPolicyUnusableReason = "spec.policy.askReplyPolicySecretRef does not name a usable reply policy Secret"
	repositoryMonitorAskPolicyRuntimeReason  = "spec.agents.researcher must use the built-in claude or opencode runtime when an ask reply policy is set"
	repositoryMonitorAskPolicyToolsReason    = "spec.agents.researcher must limit asks to read-only file tools when an ask reply policy is set"
	repositoryMonitorAskPolicyConfigReason   = "the researcher has a system prompt, soul or skills, so the reply policy Secret must set " + replypolicy.AgentConfigurationKey
)

type repositoryMonitorAskReply struct {
	target     *repositoryMonitorAskTarget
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

func repositoryMonitorAskPolicyPin(monitor *corev1alpha1.RepositoryMonitor) string {
	return store.CanonicalBytesDigest([]byte(localObjectReferenceName(monitor.Spec.Policy.AskReplyPolicySecretRef)))
}

func repositoryMonitorAskReplyGated(monitor *corev1alpha1.RepositoryMonitor) bool {
	return monitor.Spec.Policy.AskReplyPolicySecretRef != nil
}

func (r *RepositoryMonitorReconciler) checkRepositoryMonitorAskReplyPolicy(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, planned *corev1alpha1.Task) error {
	if !repositoryMonitorAskReplyGated(monitor) {
		return nil
	}
	policy, _, err := r.loadRepositoryMonitorAskReplyPolicy(ctx, monitor)
	if apierrors.IsNotFound(err) || errors.Is(err, replypolicy.ErrInvalid) {
		return &errRepositoryMonitorAskTarget{reason: repositoryMonitorAskPolicyUnusableReason}
	}
	if err != nil {
		return err
	}
	agent, reason, err := r.repositoryMonitorGatedAskAgent(ctx, monitor, planned)
	switch {
	case err != nil:
		return err
	case reason != "":
		return &errRepositoryMonitorAskTarget{reason: reason}
	case repositoryMonitorAskAgentConfigured(agent) && !policy.LabelsAgentConfiguration():
		return &errRepositoryMonitorAskTarget{reason: repositoryMonitorAskPolicyConfigReason}
	default:
		return nil
	}
}

func (r *RepositoryMonitorReconciler) loadRepositoryMonitorAskReplyPolicy(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor) (*replypolicy.Policy, string, error) {
	name := localObjectReferenceName(monitor.Spec.Policy.AskReplyPolicySecretRef)
	if name == "" {
		return nil, "", replypolicy.ErrInvalid
	}
	var secret corev1.Secret
	if err := uncachedReader(r.APIReader, r.Client).Get(ctx, types.NamespacedName{Namespace: monitor.Namespace, Name: name}, &secret); err != nil {
		return nil, "", err
	}
	digest, err := repositoryMonitorAskReplyPolicyDigest(&secret)
	if err != nil {
		return nil, "", err
	}
	policy, err := replypolicy.Parse(secret.Data)
	return policy, digest, err
}

func (r *RepositoryMonitorReconciler) repositoryMonitorGatedAskAgent(ctx context.Context, monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task) (*corev1alpha1.Agent, string, error) {
	configured, actual := monitor.Spec.Agents.Researcher, task.Spec.AgentRef
	if configured == nil || actual == nil || configured.Name != actual.Name || effectiveAskAgentNamespace(configured, monitor.Namespace) != effectiveAskAgentNamespace(actual, task.Namespace) {
		return nil, "ask Task no longer matches the configured researcher", nil
	}
	agent, reason, message, err := r.resolveRepositoryMonitorAgent(ctx, monitor, "researcher", task.Spec.AgentRef)
	if err != nil {
		return nil, "", err
	}
	if reason != "" {
		return nil, message, nil
	}
	if unproven := repositoryMonitorAskRuntimeReason(task, agent); unproven != "" {
		return nil, unproven, nil
	}
	return agent, "", nil
}

func effectiveAskAgentNamespace(ref *corev1alpha1.AgentReference, namespace string) string {
	if ref.Namespace != "" {
		return ref.Namespace
	}
	return namespace
}

func repositoryMonitorAskAgentConfigured(agent *corev1alpha1.Agent) bool {
	return agent.Spec.SystemPrompt != nil || agent.Spec.Soul != nil || len(agent.Spec.Skills) > 0 || len(agent.Spec.Runtime.Skills) > 0
}

func repositoryMonitorAskRuntimeReason(task *corev1alpha1.Task, agent *corev1alpha1.Agent) string {
	if agent == nil {
		return repositoryMonitorAskPolicyRuntimeReason
	}
	cli := agent.Spec.Runtime
	if cli == nil || cli.RuntimeRef != nil || (cli.Type != corev1alpha1.AgentRuntimeClaude && cli.Type != corev1alpha1.AgentRuntimeOpencode) {
		return repositoryMonitorAskPolicyRuntimeReason
	}
	if validateACPAgentTools(agent) != nil {
		return repositoryMonitorAskPolicyToolsReason
	}
	allowed, bash := resolvedCeilingRuntimeTools(task, agent, effectiveACPAllowedTools(task, agent))
	fileTools := teammateBrokerFileTools(cli.Type)
	outside := slices.ContainsFunc(allowed, func(tool string) bool {
		return !slices.ContainsFunc(fileTools, func(name string) bool { return strings.EqualFold(name, tool) })
	})
	if allowed == nil || bash || outside {
		return repositoryMonitorAskPolicyToolsReason
	}
	return ""
}

func repositoryMonitorAskRanOnAgent(task *corev1alpha1.Task, agent *corev1alpha1.Agent) bool {
	binding := executionBinding(task)
	if binding == nil || binding.Agent == nil || binding.RuntimeRef != nil ||
		binding.Backend != corev1alpha1.AgentExecutionBackendRuntimePool || binding.RuntimeType != agent.Spec.Runtime.Type ||
		binding.Task.UID != task.UID || binding.Task.BoundSpecGeneration != task.Generation ||
		binding.Agent.Namespace != agent.Namespace || binding.Agent.Name != agent.Name ||
		binding.Agent.UID != agent.UID || binding.Agent.Generation != agent.Generation {
		return false
	}
	digest, err := canonicalAgentExecutionBindingDigest(*binding)
	return err == nil && digest == binding.BindingDigest
}

func repositoryMonitorAskReplyPolicyRequired(monitor *corev1alpha1.RepositoryMonitor, task *corev1alpha1.Task) bool {
	_, pinned := task.Annotations[repositoryMonitorAnnotationAskReplyPolicy]
	return pinned || repositoryMonitorAskReplyGated(monitor)
}

func (r *RepositoryMonitorReconciler) decideRepositoryMonitorAskReply(ctx context.Context, reply repositoryMonitorAskReply) (repositoryMonitorAskReplyDecision, error) {
	monitor := reply.monitor
	if !repositoryMonitorAskReplyPolicyRequired(monitor, reply.task) {
		return repositoryMonitorAskReplyDecision{allowed: true}, nil
	}
	withheld, _, err := r.Store.ListMonitorEvents(ctx, store.MonitorEventFilter{
		Namespace: monitor.Namespace, MonitorName: monitor.Name, ID: repositoryMonitorAskReplyWithheldEventID(monitor, reply.command), Limit: 1,
	})
	if err != nil {
		return repositoryMonitorAskReplyDecision{}, err
	}
	evaluation := r.evaluateRepositoryMonitorAskReply(ctx, reply)
	if err := ctx.Err(); err != nil {
		return repositoryMonitorAskReplyDecision{}, err
	}
	if len(withheld) > 0 && evaluation.decision.Allowed {
		evaluation.decision = replypolicy.Decision{Version: evaluation.decision.Version, Rules: []replypolicy.Rule{replypolicy.RuleGateError}}
	}
	provenance, err := evaluation.provenanceJSON(reply)
	if err != nil {
		return repositoryMonitorAskReplyDecision{}, err
	}
	return repositoryMonitorAskReplyDecision{allowed: evaluation.decision.Allowed, provenance: provenance}, nil
}

func (r *RepositoryMonitorReconciler) evaluateRepositoryMonitorAskReply(ctx context.Context, reply repositoryMonitorAskReply) repositoryMonitorAskReplyEvaluation {
	input := replypolicy.Input{Raw: reply.raw, Posted: reply.posted, AuthorAssociation: reply.command.AuthorAssociation}
	if !repositoryMonitorAskReplyGated(reply.monitor) || reply.task.Annotations[repositoryMonitorAnnotationAskReplyPolicy] != repositoryMonitorAskPolicyPin(reply.monitor) {
		return repositoryMonitorAskReplyEvaluation{input: input, decision: replypolicy.Evaluate(nil, input)}
	}
	policy, policyDigest, err := r.loadRepositoryMonitorAskReplyPolicy(ctx, reply.monitor)
	if err != nil {
		return repositoryMonitorAskReplyEvaluation{input: input, policyDigest: policyDigest, decision: replypolicy.Evaluate(nil, input)}
	}
	if repositoryMonitorAskReplyInScope(reply) {
		agent, reason, agentErr := r.repositoryMonitorGatedAskAgent(ctx, reply.monitor, reply.task)
		if agentErr == nil && reason == "" {
			input.InScope = repositoryMonitorAskRanOnAgent(reply.task, agent)
			input.AgentConfigured = repositoryMonitorAskAgentConfigured(agent)
		}
	}
	input.RepositoryVisibility = r.repositoryMonitorAskRepositoryVisibility(ctx, reply.owner, reply.repository, reply.token)
	return repositoryMonitorAskReplyEvaluation{input: input, policyDigest: policyDigest, decision: replypolicy.Evaluate(policy, input)}
}

func repositoryMonitorAskReplyInScope(reply repositoryMonitorAskReply) bool {
	command, action, task := reply.command, reply.action, reply.task
	if command.Intent != repositoryMonitorCommandIntentAsk || action.DesiredAction != repositoryMonitorCommandIntentAsk ||
		action.CommandEventID != command.ID || action.TargetKind != command.Kind || action.TargetNumber != command.Number {
		return false
	}
	commentURL := repositoryMonitorAskCommentURL(command.CommentURL, reply.owner, reply.repository)
	if !strings.Contains(commentURL, fmt.Sprintf("/%d#issuecomment-", command.Number)) || !repositoryMonitorAskReadLabelledSource(reply) {
		return false
	}
	expected := expectedRepositoryMonitorAskTask(reply.monitor, command, reply.owner, reply.repository, task)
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

func repositoryMonitorAskReadLabelledSource(reply repositoryMonitorAskReply) bool {
	target, workspace := reply.target, reply.task.Spec.Workspace
	if target == nil || workspace == nil || target.Kind != reply.command.Kind || target.Number != reply.command.Number ||
		target.GitRepo == "" || workspace.GitRepo != target.GitRepo || workspace.Ref != reply.action.TargetSHA {
		return false
	}
	switch target.Kind {
	case repositoryMonitorIssueKind:
		if target.pr != nil || target.BaseBranch == "" || workspace.Ref != "" {
			return false
		}
	case repositoryMonitorPullRequestKind:
		if target.pr == nil || workspace.Ref == "" {
			return false
		}
	default:
		return false
	}
	expected := repositoryMonitorAskWorkspace(reply.monitor, target, reply.owner, reply.repository)
	if workspace.Branch != expected.Branch {
		return false
	}
	got, want := workspace.ReadCredentialRef, expected.ReadCredentialRef
	if got == nil || want == nil {
		return got == want
	}
	return got.Name == want.Name && (got.Key == "" || got.Key == repositoryMonitorTokenKey)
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
		(response.Visibility == replypolicy.VisibilityPublic && *response.Private) ||
		(response.Visibility == replypolicy.VisibilityPrivate && !*response.Private) {
		return ""
	}
	return response.Visibility
}
