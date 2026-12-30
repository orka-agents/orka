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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

const (
	checkPullRequestCITestSHA       = "abc123"
	checkPullRequestCIStatusPending = "pending"
)

func TestCheckPullRequestCITool_CheckStatuses(t *testing.T) {
	tests := []struct {
		name          string
		checkRunsJSON string
		wantStatus    string
		wantPassed    bool
		wantFailed    bool
		wantPending   bool
		wantDetails   string
	}{
		{
			name:          passedStatusString,
			checkRunsJSON: `{"total_count":2,"check_runs":[{"name":"build","status":"completed","conclusion":"success"},{"name":"lint","status":"completed","conclusion":"success"}]}`,
			wantStatus:    passedStatusString,
			wantPassed:    true,
		},
		{
			name:          failedStatusString,
			checkRunsJSON: `{"total_count":2,"check_runs":[{"name":"build","status":"completed","conclusion":"success"},{"name":"lint","status":"completed","conclusion":"failure"}]}`,
			wantStatus:    failedStatusString,
			wantFailed:    true,
			wantDetails:   "lint",
		},
		{
			name:          checkPullRequestCIStatusPending,
			checkRunsJSON: `{"total_count":1,"check_runs":[{"name":"build","status":"in_progress","conclusion":""}]}`,
			wantStatus:    checkPullRequestCIStatusPending,
			wantPending:   true,
			wantDetails:   "build",
		},
		{
			name:          "no checks",
			checkRunsJSON: `{"total_count":0,"check_runs":[]}`,
			wantStatus:    "no_checks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if auth := r.Header.Get("Authorization"); auth != testBearerToken {
					t.Errorf("unexpected auth header: %s", auth)
				}
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
				case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/check-runs"):
					w.WriteHeader(http.StatusOK)
					_, _ = fmt.Fprint(w, tt.checkRunsJSON)
				case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/merge"):
					t.Errorf("check_pull_request_ci must not call merge API")
					w.WriteHeader(http.StatusInternalServerError)
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()

			task, secret := checkPullRequestCITestObjects()
			tool := &CheckPullRequestCITool{
				k8sClient:  newFakeClient(task, secret),
				apiBaseURL: server.URL,
			}
			t.Setenv(envOrkaTaskNamespace, defaultNamespace)

			args, _ := json.Marshal(CheckPullRequestCIArgs{
				TaskName: testCoderTaskName,
				PRNumber: 42,
			})

			result, err := tool.Execute(context.Background(), args)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			var res CheckPullRequestCIResult
			if err := json.Unmarshal([]byte(result), &res); err != nil {
				t.Fatalf("failed to parse result: %v", err)
			}
			if res.Status != tt.wantStatus {
				t.Errorf("status = %q, want %q", res.Status, tt.wantStatus)
			}
			if res.PRNumber != 42 {
				t.Errorf("pr_number = %d, want 42", res.PRNumber)
			}
			if res.HeadSHA != checkPullRequestCITestSHA {
				t.Errorf("head_sha = %q, want %s", res.HeadSHA, checkPullRequestCITestSHA)
			}
			if res.ChecksPassed != tt.wantPassed {
				t.Errorf("checks_passed = %t, want %t", res.ChecksPassed, tt.wantPassed)
			}
			if res.ChecksFailed != tt.wantFailed {
				t.Errorf("checks_failed = %t, want %t", res.ChecksFailed, tt.wantFailed)
			}
			if res.ChecksPending != tt.wantPending {
				t.Errorf("checks_pending = %t, want %t", res.ChecksPending, tt.wantPending)
			}
			if tt.wantDetails != "" && !strings.Contains(res.ChecksDetails, tt.wantDetails) {
				t.Errorf("checks_details = %q, want to contain %q", res.ChecksDetails, tt.wantDetails)
			}
		})
	}
}

func TestCheckPullRequestCITool_WaitsUntilChecksPass(t *testing.T) {
	checkRunsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/check-runs"):
			checkRunsCalls++
			w.WriteHeader(http.StatusOK)
			if checkRunsCalls == 1 {
				_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"in_progress","conclusion":""}]}`)
				return
			}
			_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	task, secret := checkPullRequestCITestObjects()
	tool := &CheckPullRequestCITool{
		k8sClient:  newFakeClient(task, secret),
		apiBaseURL: server.URL,
	}
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)

	args, _ := json.Marshal(CheckPullRequestCIArgs{
		TaskName:     testCoderTaskName,
		PRNumber:     42,
		WaitTimeout:  shortPollIntervalString,
		PollInterval: "1ms",
	})

	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var res CheckPullRequestCIResult
	if err := json.Unmarshal([]byte(result), &res); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if res.Status != passedStatusString {
		t.Errorf("status = %q, want passed", res.Status)
	}
	if !res.ChecksPassed || res.ChecksPending || res.WaitTimedOut {
		t.Errorf("unexpected result flags: %+v", res)
	}
	if checkRunsCalls < 2 {
		t.Errorf("check runs calls = %d, want at least 2", checkRunsCalls)
	}
}

func TestCheckPullRequestCITool_WaitTimeoutPending(t *testing.T) {
	checkRunsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/check-runs"):
			checkRunsCalls++
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"queued","conclusion":""}]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	task, secret := checkPullRequestCITestObjects()
	tool := &CheckPullRequestCITool{
		k8sClient:  newFakeClient(task, secret),
		apiBaseURL: server.URL,
	}
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)

	args, _ := json.Marshal(CheckPullRequestCIArgs{
		TaskName:     testCoderTaskName,
		PRNumber:     42,
		WaitTimeout:  "5ms",
		PollInterval: "1ms",
	})

	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var res CheckPullRequestCIResult
	if err := json.Unmarshal([]byte(result), &res); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if res.Status != checkPullRequestCIStatusPending {
		t.Errorf("status = %q, want pending", res.Status)
	}
	if !res.ChecksPending || !res.WaitTimedOut {
		t.Errorf("unexpected result flags: %+v", res)
	}
	if !strings.Contains(res.Message, "CI_PENDING") {
		t.Errorf("message = %q, want CI_PENDING", res.Message)
	}
	if checkRunsCalls < 1 {
		t.Errorf("check runs calls = %d, want at least 1", checkRunsCalls)
	}
}

func TestCheckPullRequestCITool_NoChecksKeepsPollingUntilChecksRegister(t *testing.T) {
	previousMinimum := minPullRequestCIPollInterval
	minPullRequestCIPollInterval = time.Millisecond
	t.Cleanup(func() { minPullRequestCIPollInterval = previousMinimum })
	checkRunsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/check-runs"):
			checkRunsCalls++
			w.WriteHeader(http.StatusOK)
			if checkRunsCalls <= 2 {
				_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
			} else {
				_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`)
			}
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	task, secret := checkPullRequestCITestObjects()
	tool := &CheckPullRequestCITool{
		k8sClient:  newFakeClient(task, secret),
		apiBaseURL: server.URL,
	}
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)

	args, _ := json.Marshal(CheckPullRequestCIArgs{
		TaskName:     testCoderTaskName,
		PRNumber:     42,
		WaitTimeout:  "200ms",
		PollInterval: "5ms",
	})

	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var res CheckPullRequestCIResult
	if err := json.Unmarshal([]byte(result), &res); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if res.Status != "passed" {
		t.Errorf("status = %q, want passed (no_checks should have been treated as pending)", res.Status)
	}
	if checkRunsCalls < 3 {
		t.Errorf("check runs calls = %d, want at least 3 (polled through 2 empty responses)", checkRunsCalls)
	}
}

func TestCheckPullRequestCITool_NoChecksTerminalAfterTimeout(t *testing.T) {
	checkRunsCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls/42"):
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/check-runs"):
			checkRunsCalls++
			w.WriteHeader(http.StatusOK)
			_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	task, secret := checkPullRequestCITestObjects()
	tool := &CheckPullRequestCITool{
		k8sClient:  newFakeClient(task, secret),
		apiBaseURL: server.URL,
	}
	t.Setenv(envOrkaTaskNamespace, defaultNamespace)

	args, _ := json.Marshal(CheckPullRequestCIArgs{
		TaskName:     testCoderTaskName,
		PRNumber:     42,
		WaitTimeout:  "30ms",
		PollInterval: "5ms",
	})

	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var res CheckPullRequestCIResult
	if err := json.Unmarshal([]byte(result), &res); err != nil {
		t.Fatalf("failed to parse result: %v", err)
	}
	if res.Status != "no_checks" {
		t.Errorf("status = %q, want no_checks (terminal after timeout)", res.Status)
	}
	if !res.WaitTimedOut {
		t.Errorf("WaitTimedOut should be true, got: %+v", res)
	}
	if !strings.Contains(res.Message, "no CI checks have been registered") {
		t.Errorf("message = %q, want the no-checks-after-timeout phrasing", res.Message)
	}
	if checkRunsCalls < 2 {
		t.Errorf("check runs calls = %d, want at least 2 (polled multiple times)", checkRunsCalls)
	}
}

func TestCheckPullRequestCITool_RejectsRepoURLWithoutScope(t *testing.T) {
	serverCalled := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverCalled = true
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	tool := &CheckPullRequestCITool{
		k8sClient:  newFakeClient(),
		apiBaseURL: server.URL,
	}
	t.Setenv("GITHUB_TOKEN", testGitHubToken)

	args, _ := json.Marshal(CheckPullRequestCIArgs{
		RepoURL:  testSozercanAynaRepoURL,
		PRNumber: 42,
	})

	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Fatal("expected repo scope error")
	}
	if !strings.Contains(err.Error(), "requires a permitted repository scope") {
		t.Fatalf("unexpected error: %v", err)
	}
	if serverCalled {
		t.Fatal("server was called despite missing repo scope")
	}
}

func TestCheckPullRequestCITool_InvalidArgs(t *testing.T) {
	tool := NewCheckPullRequestCITool(newFakeClient())
	_, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "pr_number is required") {
		t.Errorf("unexpected error: %s", err)
	}
}

func checkPullRequestCITestObjects() (*corev1alpha1.Task, *corev1.Secret) {
	task := &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Name: testCoderTaskName, Namespace: defaultNamespace},
		Spec: corev1alpha1.TaskSpec{
			Type: corev1alpha1.TaskTypeAgent,
			Workspace: &corev1alpha1.WorkspaceConfig{
				GitRepo:           testSozercanAynaRepoURL,
				Branch:            testBranch,
				ReadCredentialRef: &corev1alpha1.WorkspaceCredentialReference{Name: testGitCredsSecretName},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: testGitCredsSecretName, Namespace: defaultNamespace},
		Data:       map[string][]byte{tokenKey: []byte(testGitHubToken)},
	}
	return task, secret
}

func TestParsePullRequestCIWaitConfigBounds(t *testing.T) {
	wait, poll, err := parsePullRequestCIWaitConfig("30m", "1ns")
	if err != nil || wait != maxPullRequestCIWait || poll != minPullRequestCIPollInterval {
		t.Fatalf("wait=%s poll=%s err=%v, want the bounds applied", wait, poll, err)
	}
	wait, poll, err = parsePullRequestCIWaitConfig("2m", "45s")
	if err != nil || wait != 2*time.Minute || poll != 45*time.Second {
		t.Fatalf("wait=%s poll=%s err=%v, want in-range values kept", wait, poll, err)
	}
	if _, _, err := parsePullRequestCIWaitConfig("", "0s"); err == nil {
		t.Fatal("a nonpositive poll_interval is still an error")
	}
}

func TestWaitForPullRequestCIBoundsTheFinalCheck(t *testing.T) {
	previousMinimum, previousBudget := minPullRequestCIPollInterval, pullRequestCIFinalCheckBudget
	minPullRequestCIPollInterval, pullRequestCIFinalCheckBudget = time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { minPullRequestCIPollInterval, pullRequestCIFinalCheckBudget = previousMinimum, previousBudget })
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/pulls/42"):
			if calls.Add(1) > 1 {
				<-r.Context().Done()
				return
			}
			_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
		case strings.Contains(r.URL.Path, "/check-runs"):
			_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"queued","conclusion":""}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	start := time.Now()
	result, err := waitForPullRequestCI(context.Background(), "token", "o", "r", 42, server.URL, 30*time.Millisecond, time.Millisecond)
	if err != nil {
		t.Fatalf("wait err = %v, want a timed-out result", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("wait took %s, want it bounded by the wait plus the final-check budget", elapsed)
	}
	if !result.WaitTimedOut || result.Status != "pending" {
		t.Fatalf("result = %+v, want a pending timed-out result from the earlier check", result)
	}
}

func TestGitHubCIPollingSurvivesDroppedConnections(t *testing.T) {
	previousMinimum := minPullRequestCIPollInterval
	minPullRequestCIPollInterval = time.Millisecond
	t.Cleanup(func() { minPullRequestCIPollInterval = previousMinimum })

	drop := func(partial string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = conn.Write([]byte(partial))
			_ = conn.Close()
		}
	}
	for name, fail := range map[string]http.HandlerFunc{
		"closed before the response": drop(""),
		"closed inside the body":     drop("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 500\r\n\r\n{\"head\":"),
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					fail(w, r)
					return
				}
				if strings.Contains(r.URL.Path, "/check-runs") {
					_, _ = fmt.Fprint(w, `{"total_count":1,"check_runs":[{"name":"build","status":"completed","conclusion":"success"}]}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"head":{"sha":%q},"state":"open","merged":false}`, checkPullRequestCITestSHA)
			}))
			defer server.Close()
			server.Config.SetKeepAlivesEnabled(false)

			result, err := waitForPullRequestCI(t.Context(), testGitHubToken, testGitHubOwner, testRepositoryName, 42, server.URL, 5*time.Second, time.Millisecond)
			if err != nil {
				t.Fatalf("check_pull_request_ci wait error = %v, want another poll", err)
			}
			if !result.ChecksPassed || result.Attempts != 2 {
				t.Errorf("result = %+v, want passed on the second attempt", result)
			}

			calls.Store(0)
			pc := &pollContext{
				token: testGitHubToken, owner: testGitHubOwner, repo: testRepositoryName,
				prNumber: 42, mergeMethod: defaultMergeMethod, baseURL: server.URL, logger: logr.Discard(),
			}
			merged, done, err := pc.pollOnce(t.Context())
			if err != nil || done || merged != nil {
				t.Fatalf("auto_merge_pull_request poll = %+v, %v, %v, want another poll", merged, done, err)
			}
			if message := pc.timeoutMessage("30m"); !strings.Contains(message, "EOF") {
				t.Errorf("timeout message = %q, want the last GitHub error", message)
			}

			calls.Store(0)
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			if _, _, err := pc.pollOnce(cancelled); err == nil {
				t.Error("a cancelled poll was treated as transient")
			}
		})
	}
}
