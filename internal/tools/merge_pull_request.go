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
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type MergePullRequestTool struct {
	k8sClient  client.Client
	apiBaseURL string
}

type MergePullRequestArgs struct {
	TaskName      string `json:"task_name"`
	PRNumber      int    `json:"pr_number"`
	MergeMethod   string `json:"merge_method,omitempty"`
	CommitTitle   string `json:"commit_title,omitempty"`
	CommitMessage string `json:"commit_message,omitempty"`
}

type MergePullRequestResult struct {
	SHA          string `json:"sha"`
	Merged       bool   `json:"merged"`
	Message      string `json:"message"`
	ChecksPassed bool   `json:"checks_passed"`
}

var errPullRequestHeadChanged = errors.New("the pull request head changed after its checks were read")

func NewMergePullRequestTool(k8sClient client.Client) *MergePullRequestTool {
	return &MergePullRequestTool{
		k8sClient: k8sClient,
	}
}

func (t *MergePullRequestTool) Name() string {
	return mergePullRequestToolName
}

func (t *MergePullRequestTool) Description() string {
	return "Merge a GitHub pull request after verifying all CI checks have passed. " +
		"Takes a PR number and task name to read git credentials from the task's workspace configuration."
}

func (t *MergePullRequestTool) Parameters() json.RawMessage {
	schema := map[string]any{jsonSchemaTypeField: jsonSchemaTypeObject, jsonSchemaPropertiesField: map[string]any{taskNameField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: childWorkspaceTaskDescription}, githubPRNumberField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeInteger, jsonSchemaDescriptionField: "GitHub pull request number to merge"}, mergeMethodField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "Merge method: 'merge', 'squash', or 'rebase'. Defaults to 'squash'",
		jsonSchemaEnumField: []string{mergeMethodMerge, defaultMergeMethod, mergeMethodRebase},
	}, githubCommitTitleField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "Custom merge commit title"},
		githubCommitMessageField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "Custom merge commit message"},
	}, jsonSchemaRequiredField: []string{taskNameField, githubPRNumberField},
	}
	data, _ := json.Marshal(schema)
	return data
}

func (t *MergePullRequestTool) Execute(ctx context.Context, argsJSON json.RawMessage) (string, error) {
	var args MergePullRequestArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	if args.TaskName == "" || args.PRNumber == 0 {
		return "", fmt.Errorf("task_name and pr_number are required")
	}

	if args.MergeMethod == "" {
		args.MergeMethod = defaultMergeMethod
	}
	if err := validateMergeMethod(args.MergeMethod); err != nil {
		return "", err
	}

	ns := os.Getenv(envOrkaTaskNamespace)
	if ns == "" {
		ns = defaultNamespace
	}

	var task corev1alpha1.Task
	if err := t.k8sClient.Get(ctx, types.NamespacedName{Name: args.TaskName, Namespace: ns}, &task); err != nil {
		return "", fmt.Errorf("failed to get task %s: %w", args.TaskName, err)
	}

	ws := taskWorkspace(&task)
	if ws == nil {
		return "", fmt.Errorf("task %s does not have workspace configuration", args.TaskName)
	}

	repoURL := ws.GitRepo
	if repoURL == "" {
		return "", fmt.Errorf("task %s workspace has no gitRepo configured", args.TaskName)
	}

	owner, repo, err := parseGitHubRepo(repoURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse GitHub repo from %s: %w", repoURL, err)
	}

	if ws.ForgeCredentialRef == nil {
		return "", fmt.Errorf("task %s workspace has no forgeCredentialRef configured", args.TaskName)
	}

	token, err := resolveForgeCredentialToken(ctx, t.k8sClient, ns, ws.ForgeCredentialRef)
	if err != nil {
		return "", err
	}

	baseURL := githubAPIBaseURL
	if t.apiBaseURL != "" {
		baseURL = t.apiBaseURL
	}

	headSHA, _, _, err := getGitHubPRDetails(ctx, token, owner, repo, args.PRNumber, baseURL)
	if err != nil {
		return "", fmt.Errorf("failed to get PR head SHA: %w", err)
	}

	ciResult, err := checkCIStatusDetailed(ctx, token, owner, repo, headSHA, baseURL)
	if errors.Is(err, errNoCIChecksConfigured) {
		ciResult = CICheckResult{Details: "no CI checks configured"}
	} else if err != nil {
		return "", fmt.Errorf("failed to check CI status: %w", err)
	}

	if !ciResult.Passed {
		result := MergePullRequestResult{
			Merged:       false,
			ChecksPassed: false,
			Message:      fmt.Sprintf("CI checks have not all passed: %s", ciResult.Details),
		}
		resultJSON, _ := json.Marshal(result)
		return string(resultJSON), nil
	}

	sha, err := mergeGitHubPR(ctx, token, owner, repo, args.PRNumber, headSHA, args.MergeMethod, args.CommitTitle, args.CommitMessage, baseURL)
	if errors.Is(err, errPullRequestHeadChanged) {
		resultJSON, _ := json.Marshal(MergePullRequestResult{
			Message: fmt.Sprintf("not merged: %v; call again to check the new head", err),
		})
		return string(resultJSON), nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to merge pull request: %w", err)
	}

	result := MergePullRequestResult{
		SHA:          sha,
		Merged:       true,
		ChecksPassed: true,
		Message:      pullRequestMergedMessage,
	}
	resultJSON, _ := json.Marshal(result)
	return string(resultJSON), nil
}

func resolveForgeCredentialToken(
	ctx context.Context,
	k8sClient client.Client,
	namespace string,
	credentialRef *corev1alpha1.WorkspaceCredentialReference,
) (string, error) {
	if credentialRef == nil {
		return "", fmt.Errorf("forgeCredentialRef is required")
	}

	if tc := GetToolContext(ctx); tc != nil {
		if tc.AuthorizeSecretRead == nil {
			if tc.RequireSecretReadAuthorization {
				return "", fmt.Errorf("forge credential secret %s/%s requires a secret credential authorizer", namespace, credentialRef.Name)
			}
		} else if authzErr := tc.AuthorizeSecretRead(ctx, namespace, credentialRef.Name); authzErr != nil {
			return "", fmt.Errorf("not authorized to read forge credential secret %s/%s: %s", namespace, credentialRef.Name, authzErr.Message)
		}
	}

	var secret corev1.Secret
	if err := k8sClient.Get(ctx, types.NamespacedName{Name: credentialRef.Name, Namespace: namespace}, &secret); err != nil {
		return "", fmt.Errorf("failed to get forge credential secret %s: %w", credentialRef.Name, err)
	}

	key := strings.TrimSpace(credentialRef.Key)
	if key == "" {
		key = tokenKey
	}
	value, ok := secret.Data[key]
	if !ok {
		return "", fmt.Errorf("forge credential secret %s does not contain configured key %q", credentialRef.Name, key)
	}
	token := strings.TrimSpace(string(value))
	if token == "" {
		return "", fmt.Errorf("forge credential secret %s contains an empty configured key %q", credentialRef.Name, key)
	}
	return token, nil
}

func validateMergeMethod(method string) error {
	switch method {
	case mergeMethodMerge, defaultMergeMethod, mergeMethodRebase:
		return nil
	}
	return fmt.Errorf("invalid merge_method %q: must be %s, %s, or %s", method, mergeMethodMerge, defaultMergeMethod, mergeMethodRebase)
}

func mergeGitHubPR(ctx context.Context, token, owner, repo string, prNumber int, headSHA, mergeMethod, commitTitle, commitMessage, baseURL string) (string, error) {
	if headSHA == "" {
		return "", errors.New("the pull request head SHA is unknown")
	}
	url := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/merge", baseURL, owner, repo, prNumber)

	payload := map[string]any{mergeMethodField: mergeMethod, "sha": headSHA}
	if commitTitle != "" {
		payload[githubCommitTitleField] = commitTitle
	}
	if commitMessage != "" {
		payload[githubCommitMessageField] = commitMessage
	}
	payloadBytes, _ := json.Marshal(payload)

	resp, err := githubDo(ctx, githubHTTPClient, http.MethodPut, url, token, githubAcceptJSON, payloadBytes)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close() //nolint:errcheck

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode == http.StatusConflict {
		return "", fmt.Errorf("%w: GitHub API returned %d: %s", errPullRequestHeadChanged, resp.StatusCode, boundedNote(string(respBody)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, boundedNote(string(respBody)))
	}

	var mergeResp struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(respBody, &mergeResp); err != nil {
		return "", fmt.Errorf("failed to parse merge response: %w", err)
	}

	return mergeResp.SHA, nil
}
