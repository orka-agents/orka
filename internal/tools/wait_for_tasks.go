/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/labels"
	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/store"
	"github.com/orka-agents/orka/internal/taskwait"
	"github.com/orka-agents/orka/internal/workerenv"
	"github.com/orka-agents/orka/workers/common"
)

type WaitForTasksTool struct {
	k8sClient client.Client
	maxWait   time.Duration
}

type WaitForTasksArgs struct {
	Tasks   []string `json:"tasks"`
	Timeout string   `json:"timeout,omitempty"`
}

type WaitForTasksResult struct {
	Completed bool             `json:"completed"`
	Results   []TaskResultInfo `json:"results"`
}

type TaskResultInfo struct {
	Task             string                                     `json:"task"`
	Agent            string                                     `json:"agent,omitempty"`
	Phase            string                                     `json:"phase"`
	Result           string                                     `json:"result,omitempty"`
	Summary          string                                     `json:"summary,omitempty"`
	Verdict          string                                     `json:"verdict,omitempty"`
	Feedback         string                                     `json:"feedback,omitempty"`
	Files            []string                                   `json:"files,omitempty"`
	Data             map[string]any                             `json:"data,omitempty"`
	Artifacts        []common.ArtifactRef                       `json:"artifacts,omitempty"`
	BaseSHA          string                                     `json:"baseSHA,omitempty"`
	HeadSHA          string                                     `json:"headSHA,omitempty"`
	PushBranch       string                                     `json:"pushBranch,omitempty"`
	WorkspaceRef     string                                     `json:"workspaceRef,omitempty"`
	WorkspaceBranch  string                                     `json:"workspaceBranch,omitempty"`
	Iteration        string                                     `json:"iteration,omitempty"`
	FailureDetails   *FailureDetails                            `json:"failureDetails,omitempty"`
	Retried          bool                                       `json:"retried,omitempty"`
	RetryTaskName    string                                     `json:"retryTaskName,omitempty"`
	ExecutionOutcome *corev1alpha1.TaskWorkloadExecutionOutcome `json:"executionOutcome,omitempty"`
	WorkspaceStatus  *corev1alpha1.ExecutionWorkspaceStatus     `json:"workspaceStatus,omitempty"`
	Delivery         *corev1alpha1.TaskDeliveryStatus           `json:"delivery,omitempty"`
	ContinuationTask string                                     `json:"continuationTask,omitempty"`
	WaitState        string                                     `json:"waitState,omitempty"`
}

type FailureDetails struct {
	Message    string `json:"message"`
	RetryCount int    `json:"retryCount"`
	MaxRetries int    `json:"maxRetries"`
}

const (
	maxWaitTaskSummaryChars = 4096
	maxWaitTaskDataBytes    = 32 * 1024
)

func NewWaitForTasksTool(k8sClient client.Client) *WaitForTasksTool {
	return &WaitForTasksTool{
		k8sClient: k8sClient,
	}
}

const waitForTasksDeadlineGrace = 2 * time.Second

var waitForTasksPollInterval = 5 * time.Second

func (t *WaitForTasksTool) Name() string {
	return waitForTasksToolName
}

func (t *WaitForTasksTool) Description() string {
	return "Wait for one or more child tasks to complete and return their results. " +
		"For write workspaces, delivery is the controller's publication receipt and headSHA is set only for a verified exact publication. " +
		"Read these fields after the child finishes; the child cannot report its own post-execution publication receipt."
}

func (t *WaitForTasksTool) Parameters() json.RawMessage {
	timeoutDefault := "10m"
	timeoutDescription := "Max wait duration, e.g. '5m' (default: '10m')"
	if t.maxWait > 0 {
		timeoutDefault = t.maxWait.String()
		timeoutDescription = fmt.Sprintf(
			"Max wait duration (default and maximum: %s; a runtime whose MCP tool-call timeout is not raised clamps waits to 30s). Longer waits are clamped. The call returns as soon as every task is terminal, so prefer one long wait over repeated short polls. Repeat for the same tasks while completed is false.",
			timeoutDefault,
		)
	}
	return json.RawMessage(fmt.Sprintf(`{
		"type": "object",
		"properties": {
			"tasks": {
				"type": "`+jsonSchemaTypeArray+`",
				"items": {"type": "string"},
				"description": "Child task names to wait for"
			},
			"timeout": {
				"type": "string",
				"description": %q,
				"default": %q
			}
		},
		"required": ["tasks"]
	}`, timeoutDescription, timeoutDefault))
}

func (t *WaitForTasksTool) resolveTimeout(toolCtx *ToolContext, requested string) (time.Duration, error) {
	limit := t.maxWait
	if limit > 0 {
		providerKind := ""
		if toolCtx != nil {
			providerKind = toolCtx.RuntimeProviderKind
		}
		limit = min(limit, harnessv2.BrokeredWaitTimeoutFor(providerKind))
	}
	if requested == "" {
		requested = "10m"
		if limit > 0 {
			requested = limit.String()
		}
	}
	timeout, err := time.ParseDuration(requested)
	if err != nil {
		return 0, fmt.Errorf("invalid timeout %q: %w", requested, err)
	}
	if limit > 0 {
		timeout = min(timeout, limit)
	}
	return timeout, nil
}

//nolint:gocyclo // Task observation, timeout, cancellation, and result assembly share one wait loop.
func (t *WaitForTasksTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	var waitArgs WaitForTasksArgs
	if err := json.Unmarshal(args, &waitArgs); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}

	if len(waitArgs.Tasks) == 0 {
		return "", fmt.Errorf("at least one task name is required")
	}

	toolCtx := GetToolContext(ctx)
	timeout, err := t.resolveTimeout(toolCtx, waitArgs.Timeout)
	if err != nil {
		return "", err
	}
	if ctxDeadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(ctxDeadline) - waitForTasksDeadlineGrace; remaining < timeout {
			timeout = max(remaining, 0)
		}
	}

	brokered := toolCtx != nil && toolCtx.Brokered
	ns, err := waitTaskNamespace(toolCtx)
	if err != nil {
		return "", err
	}
	parent, err := t.validateBrokeredCaller(ctx, toolCtx, ns)
	if err != nil {
		return "", err
	}

	deadline := time.Now().Add(timeout)
	pollInterval := waitForTasksPollInterval
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	results := make(map[string]*TaskResultInfo)
	for _, taskName := range waitArgs.Tasks {
		results[taskName] = &TaskResultInfo{
			Task:  taskName,
			Phase: "Unknown",
		}
	}

	allTerminal := false
	observer := waitTaskObserver{
		k8sClient:           t.k8sClient,
		toolCtx:             toolCtx,
		namespace:           ns,
		parent:              parent,
		brokered:            brokered,
		missingContinuation: make(map[string]bool, len(waitArgs.Tasks)),
	}
	if toolCtx != nil {
		observer.authoritative = toolCtx.PolicyReader
	}
	for {
		allTerminal = true
		for _, taskName := range waitArgs.Tasks {
			terminal, err := observer.observe(ctx, taskName, results[taskName])
			if err != nil {
				return "", err
			}
			if !terminal {
				allTerminal = false
			}
		}

		if allTerminal {
			break
		}

		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}

		wait := min(remaining, pollInterval)

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait):
		}
	}

	return renderWaitTaskResults(waitArgs.Tasks, results, allTerminal, brokered)
}

func waitTaskNamespace(toolCtx *ToolContext) (string, error) {
	ns := ""
	if toolCtx != nil {
		ns = strings.TrimSpace(toolCtx.Namespace)
	}
	if ns == "" {
		ns = os.Getenv(envOrkaTaskNamespace)
	}
	if ns == "" {
		return "", fmt.Errorf("%s environment variable is not set", envOrkaTaskNamespace)
	}
	return ns, nil
}

type waitTaskObserver struct {
	k8sClient           client.Client
	authoritative       client.Reader
	toolCtx             *ToolContext
	namespace           string
	parent              *corev1alpha1.Task
	brokered            bool
	missingContinuation map[string]bool
}

func (o *waitTaskObserver) observe(ctx context.Context, taskName string, result *TaskResultInfo) (bool, error) {
	var task corev1alpha1.Task
	err := o.k8sClient.Get(ctx, types.NamespacedName{Name: taskName, Namespace: o.namespace}, &task)
	if err != nil {
		result.Phase = taskPhaseErrorString
		result.Result = fmt.Sprintf("error: %v", err)
		return false, nil
	}
	if err := validateBrokeredWaitTarget(ctx, o.toolCtx, o.parent, &task); err != nil {
		return false, err
	}
	tail, confirmedBroken := o.resolveTail(ctx, taskName, &task, result)
	if tail == nil {
		return confirmedBroken, nil
	}
	recordWaitTaskStatus(result, &task, tail)

	if !tail.Status.Phase.IsTerminal() || taskwait.Active(tail.Status.Wait) {
		return false, nil
	}

	o.recordOutcome(ctx, result, tail)
	return true, nil
}

func (o *waitTaskObserver) resolveTail(
	ctx context.Context,
	taskName string,
	task *corev1alpha1.Task,
	result *TaskResultInfo,
) (tail *corev1alpha1.Task, confirmedBroken bool) {
	tail, chainErr := taskwait.ResolveTail(ctx, o.k8sClient, task)
	verified := false
	if chainErr != nil && o.authoritative != nil && waitChainUnfollowable(chainErr) {
		tail, verified, chainErr = resolveWaitTailAuthoritatively(ctx, o.authoritative, task)
	}
	if chainErr != nil {
		missing := apierrors.IsNotFound(chainErr)
		confirmed := waitChainUnfollowable(chainErr) && (!missing || verified || o.missingContinuation[taskName])
		o.missingContinuation[taskName] = missing
		reportBrokenWaitChain(result, task, chainErr, confirmed)
		return nil, confirmed
	}
	o.missingContinuation[taskName] = false
	return tail, false
}

func recordWaitTaskStatus(result *TaskResultInfo, task, tail *corev1alpha1.Task) {
	result.ContinuationTask, result.WaitState = "", ""
	if result.Phase == taskPhaseErrorString {
		result.Result = ""
	}
	if tail.Name != task.Name {
		result.ContinuationTask = tail.Name
	}
	if tail.Status.Wait != nil {
		result.WaitState = string(tail.Status.Wait.State)
	}

	if result.Phase != "Retried" {
		result.Phase = string(tail.Status.Phase)
	}

	if tail.Spec.AgentRef != nil {
		result.Agent = tail.Spec.AgentRef.Name
	}
	if ws := taskWorkspace(tail); ws != nil {
		result.WorkspaceRef = ws.Ref
		result.WorkspaceBranch = ws.Branch
	}

	result.ExecutionOutcome = tail.Status.ExecutionOutcome
	result.WorkspaceStatus = tail.Status.ExecutionWorkspace
	result.Delivery = tail.Status.Delivery
}

func (o *waitTaskObserver) recordOutcome(ctx context.Context, result *TaskResultInfo, task *corev1alpha1.Task) {
	if task.Status.Phase == corev1alpha1.TaskPhaseFailed {
		if task.Annotations[labels.AnnotationAutoRetry] == trueStr {
			retryCount, maxRetries := getRetryInfo(task)
			result.FailureDetails = &FailureDetails{
				Message:    task.Status.Message,
				RetryCount: retryCount,
				MaxRetries: maxRetries,
			}
		}
	}

	if task.Status.ResultRef != nil && task.Status.ResultRef.Available {
		resultStr, fetchErr := fetchTaskResultForNamespace(ctx, o.namespace, task.Name)
		if fetchErr == nil {
			sr := common.ParseStructuredResult(resultStr)
			summaryText := sr.Summary
			if o.brokered {
				summaryText = redact.SensitiveText(summaryText)
			}
			summary := common.TruncateSummary(summaryText, maxWaitTaskSummaryChars)
			result.Summary = summary
			result.Verdict = sr.Verdict
			result.Feedback = sr.Feedback
			result.Files = sr.Files
			result.Data = boundWaitTaskData(sr.Data)
			result.Artifacts = sr.Artifacts
			result.BaseSHA = sr.BaseSHA
			result.HeadSHA = sr.HeadSHA
			result.PushBranch = sr.PushBranch
			result.Result = summary
		} else {
			result.Result = fmt.Sprintf("error reading result: %v", fetchErr)
		}
	} else if task.Status.Message != "" {
		result.Result = task.Status.Message
	}
	applyWaitTaskPublication(result, task)

	if iterStr, ok := task.Labels[labels.LabelIteration]; ok {
		result.Iteration = iterStr
	}
}

func renderWaitTaskResults(
	taskNames []string,
	results map[string]*TaskResultInfo,
	allTerminal, brokered bool,
) (string, error) {
	resultList := make([]TaskResultInfo, 0, len(taskNames))
	for _, taskName := range taskNames {
		result := *results[taskName]
		if brokered {
			redactBrokeredWaitTaskResult(&result)
		}
		resultList = append(resultList, result)
	}

	output := WaitForTasksResult{
		Completed: allTerminal,
		Results:   resultList,
	}

	data, err := json.MarshalIndent(output, "", "  ")
	if err != nil {
		return "", fmt.Errorf("failed to marshal result: %w", err)
	}

	return string(data), nil
}

func waitChainUnfollowable(err error) bool {
	return apierrors.IsNotFound(err) || errors.Is(err, taskwait.ErrChainBroken)
}

func resolveWaitTailAuthoritatively(
	ctx context.Context,
	reader client.Reader,
	task *corev1alpha1.Task,
) (tail *corev1alpha1.Task, verified bool, err error) {
	current := &corev1alpha1.Task{}
	if getErr := reader.Get(ctx, client.ObjectKeyFromObject(task), current); getErr != nil {
		return nil, false, fmt.Errorf("re-read task %s/%s: %v", task.Namespace, task.Name, getErr)
	}
	if current.UID != task.UID {
		return nil, false, fmt.Errorf("task %s/%s was replaced while its continuation chain was resolved", task.Namespace, task.Name)
	}
	tail, err = taskwait.ResolveTail(ctx, reader, current)
	if err != nil {
		return nil, true, err
	}
	return tail, true, nil
}

func reportBrokenWaitChain(result *TaskResultInfo, task *corev1alpha1.Task, chainErr error, confirmed bool) {
	result.Phase = taskPhaseErrorString
	if !confirmed {
		result.Result = fmt.Sprintf("error: %v", chainErr)
		return
	}
	result.ContinuationTask, result.WaitState = "", ""
	if wait := task.Status.Wait; wait != nil {
		result.ContinuationTask = wait.ContinuationTaskName
		result.WaitState = string(wait.State)
	}
	result.Result = fmt.Sprintf("the continuation chain is broken (%v): %s parked its turn and resumed, "+
		"but its continuation can no longer be followed, so the work it continued has no reported outcome", chainErr, task.Name)
}

func applyWaitTaskPublication(result *TaskResultInfo, task *corev1alpha1.Task) {
	workspace := taskWorkspace(task)
	if workspace == nil || workspace.Intent != corev1alpha1.WorkspaceIntentWrite {
		return
	}
	result.BaseSHA, result.HeadSHA, result.PushBranch = "", "", ""
	delivery := task.Status.Delivery
	if delivery == nil {
		return
	}
	result.BaseSHA = delivery.StartingSHA
	result.PushBranch = delivery.Branch
	if delivery.State == corev1alpha1.TaskDeliveryStateVerifiedExact &&
		delivery.Outcome == corev1alpha1.TaskDeliveryOutcomeVerifiedExact &&
		delivery.ExpectedCommitSHA != "" && delivery.ExpectedCommitSHA == delivery.VerifiedRemoteSHA {
		result.HeadSHA = delivery.VerifiedRemoteSHA
	}
}

func (t *WaitForTasksTool) validateBrokeredCaller(ctx context.Context, toolCtx *ToolContext, namespace string) (*corev1alpha1.Task, error) {
	if toolCtx == nil || !toolCtx.Brokered {
		return nil, nil
	}
	if t == nil || t.k8sClient == nil {
		return nil, fmt.Errorf("brokered wait requires a Kubernetes client")
	}
	parentName := strings.TrimSpace(toolCtx.TaskID)
	parentUID := strings.TrimSpace(toolCtx.TaskUID)
	if parentName == "" || parentUID == "" || namespace != strings.TrimSpace(toolCtx.Namespace) {
		return nil, fmt.Errorf("brokered wait requires authenticated task identity")
	}
	parent := &corev1alpha1.Task{}
	if err := t.k8sClient.Get(ctx, types.NamespacedName{Name: parentName, Namespace: namespace}, parent); err != nil {
		return nil, fmt.Errorf("load authenticated parent task: %w", err)
	}
	if string(parent.UID) != parentUID {
		return nil, fmt.Errorf("authenticated parent task identity no longer matches the current Task")
	}
	return parent, nil
}

func validateBrokeredWaitTarget(ctx context.Context, toolCtx *ToolContext, parent, task *corev1alpha1.Task) error {
	err := validateBrokeredWaitTargetForParent(ctx, toolCtx, parent, task)
	if err == nil || toolCtx == nil || !toolCtx.Brokered {
		return err
	}
	var reader = toolCtx.PolicyReader
	if reader == nil && toolCtx.Client != nil {
		reader = toolCtx.Client
	}
	current := parent
	for range taskwait.MaxChainLength {
		previous, ok, lookupErr := taskwait.Predecessor(ctx, reader, current)
		if lookupErr != nil {
			return fmt.Errorf("verify continuation predecessor: %w", lookupErr)
		}
		if !ok {
			break
		}
		if validateBrokeredWaitTargetForParent(ctx, toolCtx, previous, task) == nil {
			return nil
		}
		current = previous
	}
	return err
}

func validateBrokeredWaitTargetForParent(ctx context.Context, toolCtx *ToolContext, parent, task *corev1alpha1.Task) error {
	if toolCtx == nil || !toolCtx.Brokered {
		return nil
	}
	if parent == nil || task == nil || task.Namespace != parent.Namespace ||
		parent.Namespace != strings.TrimSpace(toolCtx.Namespace) {
		return fmt.Errorf("task is not an authorized child of the authenticated parent task")
	}
	owner := metav1.GetControllerOf(task)
	if toolCtx.TaskProvenanceProtected &&
		strings.TrimSpace(task.Annotations[labels.AnnotationParentTaskUID]) == string(parent.UID) &&
		owner != nil && owner.APIVersion == corev1alpha1.GroupVersion.String() &&
		owner.Kind == taskKindString && owner.Name == parent.Name && owner.UID == parent.UID {
		return nil
	}
	if authorized, err := brokeredDelegationReceiptAuthorizes(ctx, toolCtx, parent, task); err != nil {
		return err
	} else if authorized {
		return nil
	}
	if task.Name != RepositoryValidationTaskName(parent) {
		return fmt.Errorf("task is not an authorized child of the authenticated parent task")
	}

	binding, err := FindRepositoryValidationCommandBinding(ctx, toolCtx.RepositoryValidationBindings, task.Namespace, task.Name)
	if err != nil {
		return fmt.Errorf("verify durable repository validation child binding: %w", err)
	}
	if binding == nil || binding.MonitorNamespace != task.Namespace ||
		binding.ReviewTaskName != parent.Name || binding.ReviewTaskUID != string(parent.UID) ||
		binding.ValidationTaskName != task.Name {
		return fmt.Errorf("task is not an authorized child of the authenticated parent task")
	}
	return nil
}

func brokeredDelegationReceiptAuthorizes(
	ctx context.Context,
	toolCtx *ToolContext,
	parent, task *corev1alpha1.Task,
) (bool, error) {
	if toolCtx == nil || toolCtx.ExternalEffects == nil || parent == nil || task == nil {
		return false, nil
	}
	effectID := strings.TrimSpace(task.Annotations[labels.AnnotationDelegationEffectID])
	if effectID == "" {
		return false, nil
	}
	effect, err := toolCtx.ExternalEffects.GetExternalEffect(ctx, effectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("verify durable delegated child receipt: %w", err)
	}
	if effect.ID != effectID || effect.State != store.ExternalEffectSucceeded ||
		effect.Identity.Kind != "acp-mcp-tool" || effect.Identity.Namespace != parent.Namespace {
		return false, nil
	}
	var receipt DelegateTaskResult
	if len(effect.Response) == 0 || json.Unmarshal(effect.Response, &receipt) != nil {
		return false, nil
	}
	return receipt.TaskName == task.Name && receipt.TaskUID == string(task.UID) &&
		receipt.ParentTaskUID == string(parent.UID), nil
}

func fetchTaskResultForNamespace(ctx context.Context, namespace, taskName string) (string, error) {
	if toolCtx := GetToolContext(ctx); toolCtx != nil && toolCtx.ResultStore != nil {
		result, err := toolCtx.ResultStore.GetResult(ctx, namespace, taskName)
		if err != nil {
			return "", err
		}
		return string(result), nil
	}
	return fetchTaskResult(ctx, taskName)
}

func boundWaitTaskData(data map[string]any) map[string]any {
	if len(data) == 0 {
		return nil
	}
	encoded, err := json.Marshal(data)
	if err != nil {
		return map[string]any{"error": "data payload could not be encoded"}
	}
	if len(encoded) <= maxWaitTaskDataBytes {
		return data
	}
	return map[string]any{
		"truncated":     true,
		"originalBytes": len(encoded),
		"message":       "structured data payload exceeded wait_for_tasks inline limit; use artifact references for large outputs",
	}
}

func redactBrokeredWaitTaskResult(result *TaskResultInfo) {
	if result == nil {
		return
	}
	result.Result = redact.SensitiveText(result.Result)
	result.Summary = redact.SensitiveText(result.Summary)
	result.Verdict = redact.SensitiveText(result.Verdict)
	result.Feedback = redact.SensitiveText(result.Feedback)
	for i := range result.Files {
		result.Files[i] = redact.SensitiveText(result.Files[i])
	}
	result.Data = redactBrokeredWaitTaskData(result.Data)
	for i := range result.Artifacts {
		result.Artifacts[i].Filename = redact.SensitiveText(result.Artifacts[i].Filename)
		result.Artifacts[i].ContentType = redact.SensitiveText(result.Artifacts[i].ContentType)
		result.Artifacts[i].Description = redact.SensitiveText(result.Artifacts[i].Description)
	}
	result.BaseSHA = redact.SensitiveText(result.BaseSHA)
	result.HeadSHA = redact.SensitiveText(result.HeadSHA)
	result.PushBranch = redact.SensitiveText(result.PushBranch)
	result.WorkspaceRef = redact.SensitiveText(result.WorkspaceRef)
	result.WorkspaceBranch = redact.SensitiveText(result.WorkspaceBranch)
	result.Iteration = redact.SensitiveText(result.Iteration)
	result.RetryTaskName = redact.SensitiveText(result.RetryTaskName)
	if result.FailureDetails != nil {
		failure := *result.FailureDetails
		failure.Message = redact.SensitiveText(failure.Message)
		result.FailureDetails = &failure
	}
	if result.ExecutionOutcome != nil {
		outcome := result.ExecutionOutcome.DeepCopy()
		outcome.Message = redact.SensitiveText(outcome.Message)
		result.ExecutionOutcome = outcome
	}
	if result.WorkspaceStatus != nil {
		workspace := result.WorkspaceStatus.DeepCopy()
		workspace.Message = redact.SensitiveText(workspace.Message)
		for i := range workspace.Conditions {
			workspace.Conditions[i].Message = redact.SensitiveText(workspace.Conditions[i].Message)
		}
		result.WorkspaceStatus = workspace
	}
	if result.Delivery != nil {
		delivery := result.Delivery.DeepCopy()
		delivery.Message = redact.SensitiveText(delivery.Message)
		delivery.Branch = redact.SensitiveText(delivery.Branch)
		if delivery.SourceRepository != nil {
			delivery.SourceRepository.ID = redact.SensitiveText(delivery.SourceRepository.ID)
		}
		if delivery.PublicationRepository != nil {
			delivery.PublicationRepository.ID = redact.SensitiveText(delivery.PublicationRepository.ID)
		}
		if delivery.PRReceipt != nil {
			delivery.PRReceipt.URL = redact.SensitiveText(delivery.PRReceipt.URL)
			delivery.PRReceipt.BaseBranch = redact.SensitiveText(delivery.PRReceipt.BaseBranch)
			delivery.PRReceipt.HeadBranch = redact.SensitiveText(delivery.PRReceipt.HeadBranch)
		}
		result.Delivery = delivery
	}
}

func redactBrokeredWaitTaskData(data map[string]any) map[string]any {
	if len(data) == 0 {
		return data
	}
	redacted := make(map[string]any, len(data))
	for key, value := range data {
		redacted[redact.SensitiveText(key)] = redactBrokeredWaitTaskValue(key, value)
	}
	return redacted
}

func redactBrokeredWaitTaskValue(key string, value any) any {
	if brokeredWaitTaskValueIsSensitive(key, value) {
		return "[REDACTED]"
	}
	switch typed := value.(type) {
	case string:
		return redact.SensitiveText(typed)
	case map[string]any:
		return redactBrokeredWaitTaskData(typed)
	case []any:
		redacted := make([]any, len(typed))
		for i := range typed {
			redacted[i] = redactBrokeredWaitTaskValue("", typed[i])
		}
		return redacted
	default:
		return value
	}
}

func brokeredWaitTaskValueIsSensitive(key string, value any) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	probe := fmt.Sprintf("%s=%v", key, value)
	return redact.SensitiveText(probe) != probe
}

var _ Tool = (*WaitForTasksTool)(nil)

func getRetryInfo(task *corev1alpha1.Task) (retryCount, maxRetries int) {
	if countStr, ok := task.Annotations[labels.AnnotationRetryCount]; ok {
		retryCount, _ = strconv.Atoi(countStr)
	}
	maxRetries = 2
	if maxStr, ok := task.Annotations[labels.AnnotationMaxRetries]; ok {
		maxRetries, _ = strconv.Atoi(maxStr)
	}
	return
}

const saTokenPath = "/var/run/secrets/kubernetes.io/serviceaccount/token"

const maxTaskResultResponseBytes = 6*store.MaxResultBytes + 1024

func fetchTaskResult(ctx context.Context, taskName string) (string, error) {
	controllerURL := os.Getenv(envOrkaControllerURL)
	if controllerURL == "" {
		return "", fmt.Errorf("%s is not set", envOrkaControllerURL)
	}

	controllerURL = strings.TrimRight(controllerURL, "/")
	url := fmt.Sprintf("%s/api/v1/tasks/%s/result", controllerURL, taskName)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	if token, readErr := os.ReadFile(saTokenPath); readErr == nil {
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(token)))
	}

	httpClient := workerenv.ControllerHTTPClient(30 * time.Second)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTaskResultResponseBytes+1))
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}
	if len(body) > maxTaskResultResponseBytes {
		return "", fmt.Errorf("the controller response exceeds %d bytes", maxTaskResultResponseBytes)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(body))
	}

	var result struct {
		Result string `json:"result"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to parse result JSON: %w", err)
	}

	return result.Result, nil
}
