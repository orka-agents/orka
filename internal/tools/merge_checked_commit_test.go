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
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

type fakePullRequest struct {
	head            string
	conclusions     map[string][]string
	headAfterChecks string
	mergedHeads     []string
}

func (f *fakePullRequest) serve(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, f.head)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			parts := strings.Split(r.URL.Path, "/")
			f.serveCheckRuns(w, r, f.conclusions[parts[len(parts)-2]])
			if f.headAfterChecks != "" {
				f.head, f.headAfterChecks = f.headAfterChecks, ""
			}
		case r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/pulls/42/merge"):
			var body struct {
				SHA string `json:"sha"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.SHA != "" && body.SHA != f.head {
				w.WriteHeader(http.StatusConflict)
				_, _ = fmt.Fprint(w, `{"message":"Head branch was modified. Review and try the merge again."}`)
				return
			}
			f.mergedHeads = append(f.mergedHeads, f.head)
			_, _ = fmt.Fprint(w, `{"sha":"merge-commit","merged":true}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func (f *fakePullRequest) serveCheckRuns(w http.ResponseWriter, r *http.Request, conclusions []string) {
	perPage, _ := strconv.Atoi(r.URL.Query().Get(perPageField))
	if perPage == 0 {
		perPage = 30
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	start := min(max(page-1, 0)*perPage, len(conclusions))
	end := min(start+perPage, len(conclusions))
	runs := make([]checkRun, 0, end-start)
	for i, conclusion := range conclusions[start:end] {
		runs = append(runs, checkRun{Name: fmt.Sprintf("check-%d", start+i), Status: "completed", Conclusion: conclusion})
	}
	_ = json.NewEncoder(w).Encode(checkRunsPage{TotalCount: len(conclusions), CheckRuns: runs})
}

func mergeToolClient(t *testing.T) client.Client {
	t.Helper()
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)
	scheme := runtime.NewScheme()
	_ = corev1alpha1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1alpha1.Task{
			ObjectMeta: metav1.ObjectMeta{Name: testCoderTaskName, Namespace: defaultNamespace},
			Spec: corev1alpha1.TaskSpec{
				Type: corev1alpha1.TaskTypeAgent,
				Workspace: &corev1alpha1.WorkspaceConfig{
					GitRepo:            testSozercanAynaRepoURL,
					ForgeCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: testGitCredsSecretName},
				},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testGitCredsSecretName, Namespace: defaultNamespace},
			Data:       map[string][]byte{tokenKey: []byte(testGitHubToken)},
		},
	).Build()
}

func executeMergePullRequest(t *testing.T, pr *fakePullRequest) MergePullRequestResult {
	t.Helper()
	tool := &MergePullRequestTool{k8sClient: mergeToolClient(t), apiBaseURL: pr.serve(t)}
	args, _ := json.Marshal(MergePullRequestArgs{TaskName: testCoderTaskName, PRNumber: 42})
	output, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var result MergePullRequestResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func manyChecks(n int, last string) []string {
	conclusions := make([]string, n)
	for i := range conclusions {
		conclusions[i] = successStatusString
	}
	conclusions[n-1] = last
	return conclusions
}

func TestMergePullRequestTool_ReadsAllCheckRuns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		conclusions []string
		wantMerged  bool
		wantMessage string
	}{
		{name: "check 31 failed", conclusions: manyChecks(31, "failure"), wantMessage: "check-30"},
		{name: "check 130 failed", conclusions: manyChecks(130, "failure"), wantMessage: "check-129"},
		{name: "130 checks passed", conclusions: manyChecks(130, successStatusString), wantMerged: true},
		{name: "skipped and neutral count as passed", conclusions: []string{successStatusString, "skipped", "neutral"}, wantMerged: true},
		{name: "cancelled check", conclusions: []string{successStatusString, cancelledStatusString}, wantMessage: "check-1"},
		{name: "no checks", wantMessage: "no CI checks configured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := &fakePullRequest{head: "head-a", conclusions: map[string][]string{"head-a": tc.conclusions}}
			result := executeMergePullRequest(t, pr)
			if result.Merged != tc.wantMerged || result.ChecksPassed != tc.wantMerged || (len(pr.mergedHeads) == 1) != tc.wantMerged {
				t.Fatalf("result = %+v, merged heads = %v, want merged %t", result, pr.mergedHeads, tc.wantMerged)
			}
			if !strings.Contains(result.Message, tc.wantMessage) {
				t.Errorf("message = %q, want it to contain %q", result.Message, tc.wantMessage)
			}
		})
	}
}

func TestMergePullRequestTool_MergesOnlyCheckedCommit(t *testing.T) {
	pr := &fakePullRequest{
		head:            "head-a",
		headAfterChecks: "head-b",
		conclusions:     map[string][]string{"head-a": {successStatusString}},
	}
	result := executeMergePullRequest(t, pr)
	if result.Merged || result.ChecksPassed || len(pr.mergedHeads) != 0 {
		t.Fatalf("result = %+v, merged heads = %v, want no merge", result, pr.mergedHeads)
	}
	if !strings.Contains(result.Message, "head changed") {
		t.Errorf("message = %q, want it to say the head changed", result.Message)
	}
}

func TestMergeGitHubPR_RequiresHeadSHA(t *testing.T) {
	pr := &fakePullRequest{head: "head-a"}
	if _, err := mergeGitHubPR(context.Background(), testGitHubToken, testGitHubOwner, testRepositoryName, 42, "", defaultMergeMethod, "", "", pr.serve(t)); err == nil {
		t.Fatal("expected an error without a head SHA")
	}
	if len(pr.mergedHeads) != 0 {
		t.Fatalf("merged heads = %v, want none", pr.mergedHeads)
	}
}

func TestPollOnce_WaitsForNewHeadChecks(t *testing.T) {
	pr := &fakePullRequest{
		head:            "head-a",
		headAfterChecks: "head-b",
		conclusions:     map[string][]string{"head-a": {successStatusString}},
	}
	pc := &pollContext{
		token: testGitHubToken, owner: testGitHubOwner, repo: testRepositoryName,
		prNumber: 42, mergeMethod: defaultMergeMethod,
		baseURL: pr.serve(t), logger: logr.Discard(),
	}

	for _, wantReason := range []string{"head changed", "no CI checks have been registered"} {
		result, done, err := pc.pollOnce(context.Background())
		if err != nil || done || result != nil {
			t.Fatalf("pollOnce() = %+v, %t, %v, want to keep waiting", result, done, err)
		}
		if message := pc.timeoutMessage("1m"); !strings.Contains(message, wantReason) {
			t.Errorf("timeout message = %q, want it to contain %q", message, wantReason)
		}
	}

	pr.conclusions["head-b"] = []string{successStatusString}
	result, done, err := pc.pollOnce(context.Background())
	if err != nil || !done || !result.Merged {
		t.Fatalf("pollOnce() = %+v, %t, %v, want a merge", result, done, err)
	}
	if len(pr.mergedHeads) != 1 || pr.mergedHeads[0] != "head-b" {
		t.Fatalf("merged heads = %v, want only head-b", pr.mergedHeads)
	}
}

func TestAutoMergePullRequestTool_TimesOutWithoutRegisteredChecks(t *testing.T) {
	pr := &fakePullRequest{head: "head-a"}
	tool := &AutoMergePullRequestTool{k8sClient: mergeToolClient(t), apiBaseURL: pr.serve(t)}
	args, _ := json.Marshal(AutoMergePullRequestArgs{TaskName: testCoderTaskName, PRNumber: 42, Timeout: "10ms"})
	output, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	var result AutoMergePullRequestResult
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		t.Fatal(err)
	}
	if result.Outcome != timeoutField || result.Merged || !strings.Contains(result.Message, "no CI checks have been registered") {
		t.Fatalf("result = %+v, want a timeout that says no checks were registered", result)
	}
}
