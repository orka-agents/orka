/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ListPullRequestsTool struct {
	k8sClient  client.Client
	apiBaseURL string
}

type ListPullRequestsArgs struct {
	TaskName string `json:"task_name"`
	RepoURL  string `json:"repo_url"`
	PerPage  int    `json:"per_page"`
	Page     int    `json:"page"`
}

type PRSummary struct {
	Number     int      `json:"number"`
	Title      string   `json:"title"`
	Body       string   `json:"body"`
	Author     string   `json:"author"`
	BaseBranch string   `json:"base_branch"`
	HeadBranch string   `json:"head_branch"`
	Labels     []string `json:"labels"`
	CreatedAt  string   `json:"created_at"`
	HTMLURL    string   `json:"html_url"`
	Draft      bool     `json:"draft"`
}

type ListPullRequestsResult struct {
	PullRequests []PRSummary `json:"pull_requests"`
	TotalCount   int         `json:"total_count"`
	HasNextPage  bool        `json:"has_next_page"`
}

func NewListPullRequestsTool(k8sClient client.Client) *ListPullRequestsTool {
	return &ListPullRequestsTool{
		k8sClient: k8sClient,
	}
}

func (t *ListPullRequestsTool) Name() string {
	return "list_pull_requests"
}

func (t *ListPullRequestsTool) Description() string {
	return "List open pull requests in a GitHub repository. " +
		"Returns one page of PR numbers, titles, authors, branches, labels, and URLs; total_count counts that page, " +
		"and has_next_page says whether to request the next one. " +
		"Use this to scan a repo for PRs that need review or to find specific pull requests."
}

func (t *ListPullRequestsTool) Parameters() json.RawMessage {
	schema := map[string]any{jsonSchemaTypeField: jsonSchemaTypeObject, jsonSchemaPropertiesField: map[string]any{taskNameField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "Name of the task whose workspace config has the repo and git credentials"}, repoURLField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeString, jsonSchemaDescriptionField: "GitHub repository URL (for example, https://github.com/owner/repo). Requires task_name or current task context and must match that task's repository scope."}, perPageField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeInteger, jsonSchemaDescriptionField: "Number of results per page", jsonSchemaDefaultField: 30, jsonSchemaMinimumField: 1, jsonSchemaMaximumField: 100}, pageField: map[string]any{jsonSchemaTypeField: jsonSchemaTypeInteger, jsonSchemaDescriptionField: "Page number for pagination (default: 1)"}}}
	data, _ := json.Marshal(schema)
	return data
}

func (t *ListPullRequestsTool) Execute(ctx context.Context, argsJSON json.RawMessage) (string, error) {
	var args ListPullRequestsArgs
	if err := json.Unmarshal(argsJSON, &args); err != nil {
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	if args.PerPage <= 0 {
		args.PerPage = 30
	}
	if args.PerPage > 100 {
		args.PerPage = 100
	}
	if args.Page <= 0 {
		args.Page = 1
	}

	owner, repo, token, baseURL, err := resolveScopedReadRepoAndToken(ctx, t.k8sClient, t.Name(), args.TaskName, args.RepoURL, t.apiBaseURL)
	if err != nil {
		return "", err
	}

	url := fmt.Sprintf("%s/repos/%s/%s/pulls?state=open&per_page=%d&page=%d", baseURL, owner, repo, args.PerPage, args.Page)

	req, err := newGitHubRequest(ctx, http.MethodGet, url, token, githubAcceptJSON, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := githubHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("HTTP request failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck

	respBody, err := readGitHubResponse(resp.Body, githubResponseLimit)
	if err != nil {
		return "", err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("GitHub API returned %d: %s", resp.StatusCode, boundedNote(string(respBody)))
	}

	var pullsResp []struct {
		Number  int    `json:"number"`
		Title   string `json:"title"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Draft   bool   `json:"draft"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
		Head struct {
			Ref string `json:"ref"`
		} `json:"head"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		CreatedAt string `json:"created_at"`
	}
	if err := json.Unmarshal(respBody, &pullsResp); err != nil {
		return "", fmt.Errorf("failed to parse GitHub response: %w", err)
	}

	summaries := make([]PRSummary, len(pullsResp))
	for i, pr := range pullsResp {
		body := pr.Body
		runes := []rune(body)
		if len(runes) > 500 {
			body = string(runes[:500]) + "..."
		}

		labels := make([]string, len(pr.Labels))
		for j, l := range pr.Labels {
			labels[j] = l.Name
		}

		summaries[i] = PRSummary{
			Number:     pr.Number,
			Title:      pr.Title,
			Body:       body,
			Author:     pr.User.Login,
			BaseBranch: pr.Base.Ref,
			HeadBranch: pr.Head.Ref,
			Labels:     labels,
			CreatedAt:  pr.CreatedAt,
			HTMLURL:    pr.HTMLURL,
			Draft:      pr.Draft,
		}
	}

	result := ListPullRequestsResult{
		PullRequests: summaries,
		TotalCount:   len(summaries),
		HasNextPage:  strings.Contains(strings.Join(resp.Header.Values("Link"), ","), `rel="next"`),
	}
	resultJSON, _ := json.Marshal(result)
	return string(resultJSON), nil
}
