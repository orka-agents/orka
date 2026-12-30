/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testAgentName = "agent1"
	testModelName = "gpt-4"
)

func New(baseURL, token string) *Client {
	return &Client{
		BaseURL:    baseURL,
		Token:      token,
		HTTPClient: http.DefaultClient,
	}
}

func (c *Client) CreateTask(ctx context.Context, req CreateTaskRequest) (*TaskDetail, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	return c.CreateTaskRaw(ctx, body)
}

func TestHealthCheck(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    any
		wantOK  bool
		wantErr bool
	}{
		{
			name:   "healthy",
			status: http.StatusOK,
			body:   map[string]any{"status": "ok"},
			wantOK: true,
		},
		{
			name:   "not healthy",
			status: http.StatusOK,
			body:   map[string]any{"status": "degraded"},
			wantOK: false,
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			body:    "error",
			wantErr: true,
		},
		{
			name:   "invalid json returns false",
			status: http.StatusOK,
			body:   nil,
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				if tt.body != nil {
					json.NewEncoder(w).Encode(tt.body) //nolint:errcheck
				}
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			ok, err := c.HealthCheck(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
		})
	}
}

func TestReadyCheck(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		body    any
		wantOK  bool
		wantErr bool
	}{
		{
			name:   "ready",
			status: http.StatusOK,
			body:   map[string]any{"status": "ok"},
			wantOK: true,
		},
		{
			name:   "not ready",
			status: http.StatusOK,
			body:   map[string]any{"status": "not_ready"},
			wantOK: false,
		},
		{
			name:    "server error",
			status:  http.StatusServiceUnavailable,
			body:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				if tt.body != nil {
					json.NewEncoder(w).Encode(tt.body) //nolint:errcheck
				}
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			ok, err := c.ReadyCheck(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if ok != tt.wantOK {
				t.Errorf("ok = %v, want %v", ok, tt.wantOK)
			}
		})
	}
}

func TestCreateTask(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			status: http.StatusCreated,
			resp: TaskDetail{
				"metadata": map[string]any{"name": "task1"},
				"spec":     map[string]any{"type": "ai"},
			},
		},
		{
			name:    "server error",
			status:  http.StatusBadRequest,
			resp:    map[string]string{"error": "bad request"},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedMethod string
			var capturedPath string
			var capturedAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedMethod = r.Method
				capturedPath = r.URL.Path
				capturedAuth = r.Header.Get("Authorization")
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "mytoken")
			result, err := c.CreateTask(context.Background(), CreateTaskRequest{
				Name:      "task1",
				Namespace: "default",
				Type:      "ai",
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if result == nil {
					t.Fatal("expected non-nil result")
				}
				if capturedMethod != http.MethodPost {
					t.Errorf("method = %q, want POST", capturedMethod)
				}
				if capturedPath != "/api/v1/tasks" {
					t.Errorf("path = %q, want /api/v1/tasks", capturedPath)
				}
				if capturedAuth != "Bearer mytoken" {
					t.Errorf("auth = %q, want Bearer mytoken", capturedAuth)
				}
			}
		})
	}
}

func TestCreateTask_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.CreateTask(context.Background(), CreateTaskRequest{Name: "t"})
	if err == nil {
		t.Fatal("expected error for invalid JSON response")
	}
	if !strings.Contains(err.Error(), "decode") {
		t.Errorf("error should mention decode: %v", err)
	}
}

func TestListTasks(t *testing.T) {
	tests := []struct {
		name    string
		opts    ListTasksOptions
		status  int
		resp    any
		wantLen int
		wantErr bool
	}{
		{
			name:   "success with items",
			opts:   ListTasksOptions{Namespace: "ns1", Limit: 10, Continue: "abc"},
			status: http.StatusOK,
			resp: taskListResponse{
				Items: []TaskDetail{
					{
						"metadata": map[string]any{"name": "t1", "namespace": "ns1", "creationTimestamp": "2024-01-01T00:00:00Z"},
						"spec": map[string]any{
							"type":        "ai",
							"transaction": map[string]any{"id": "txn-123"},
						},
						"status": map[string]any{"phase": "Running", "iteration": float64(2)},
					},
				},
			},
			wantLen: 1,
		},
		{
			name:    "empty list",
			status:  http.StatusOK,
			resp:    taskListResponse{Items: []TaskDetail{}},
			wantLen: 0,
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			resp:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedQuery string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedQuery = r.URL.RawQuery
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			tasks, err := c.ListTasks(context.Background(), tt.opts)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if len(tasks) != tt.wantLen {
					t.Errorf("len(tasks) = %d, want %d", len(tasks), tt.wantLen)
				}
				if tt.name == "success with items" && tasks[0].TransactionID != "txn-123" {
					t.Errorf("TransactionID = %q, want txn-123", tasks[0].TransactionID)
				}
				if tt.opts.Namespace != "" && !strings.Contains(capturedQuery, "namespace=ns1") {
					t.Errorf("query %q missing namespace param", capturedQuery)
				}
				if tt.opts.Limit > 0 && !strings.Contains(capturedQuery, "limit=10") {
					t.Errorf("query %q missing limit param", capturedQuery)
				}
				if tt.opts.Continue != "" && !strings.Contains(capturedQuery, "continue=abc") {
					t.Errorf("query %q missing continue param", capturedQuery)
				}
			}
		})
	}
}

func TestListTasksPageAllUsesLimitZero(t *testing.T) {
	var capturedQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.RawQuery
		json.NewEncoder(w).Encode(taskListResponse{Items: []TaskDetail{}}) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.ListTasksPage(context.Background(), ListTasksOptions{Namespace: "ns1", All: true})
	if err != nil {
		t.Fatalf("ListTasksPage() error = %v", err)
	}
	if !strings.Contains(capturedQuery, "namespace=ns1") {
		t.Fatalf("query %q missing namespace", capturedQuery)
	}
	if !strings.Contains(capturedQuery, "limit=0") {
		t.Fatalf("query %q missing limit=0", capturedQuery)
	}
}

func TestListTasksPageReturnsPaginationMetadata(t *testing.T) {
	remaining := int64(42)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("limit"); got != "10" {
			t.Errorf("limit query = %q, want 10", got)
		}
		if got := r.URL.Query().Get("continue"); got != "abc" {
			t.Errorf("continue query = %q, want abc", got)
		}
		json.NewEncoder(w).Encode(taskListResponse{ //nolint:errcheck
			Items: []TaskDetail{
				{
					"metadata": map[string]any{"name": "t1", "namespace": "ns1"},
					"spec":     map[string]any{"type": "ai"},
					"status":   map[string]any{"phase": "Running"},
				},
			},
			Metadata: struct {
				Continue           string `json:"continue,omitempty"`
				RemainingItemCount *int64 `json:"remainingItemCount,omitempty"`
			}{
				Continue:           "next",
				RemainingItemCount: &remaining,
			},
		})
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	page, err := c.ListTasksPage(context.Background(), ListTasksOptions{Limit: 10, Continue: "abc"})
	if err != nil {
		t.Fatalf("ListTasksPage() error = %v", err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("len(Items) = %d, want 1", len(page.Items))
	}
	if page.Continue != "next" {
		t.Fatalf("Continue = %q, want next", page.Continue)
	}
	if page.RemainingItemCount == nil || *page.RemainingItemCount != remaining {
		t.Fatalf("RemainingItemCount = %v, want %d", page.RemainingItemCount, remaining)
	}
}

func TestGetTask(t *testing.T) {
	tests := []struct {
		name    string
		task    string
		ns      string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			task:   "my-task",
			ns:     "ns1",
			status: http.StatusOK,
			resp:   TaskDetail{"metadata": map[string]any{"name": "my-task"}},
		},
		{
			name:    "not found",
			task:    "missing",
			status:  http.StatusNotFound,
			resp:    "not found",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedPath = r.URL.Path
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			c.Namespace = tt.ns
			result, err := c.GetTask(context.Background(), tt.task)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if result == nil {
					t.Fatal("expected non-nil result")
				}
				if capturedPath != "/api/v1/tasks/"+tt.task {
					t.Errorf("path = %q, want /api/v1/tasks/%s", capturedPath, tt.task)
				}
			}
		})
	}
}

func TestDeleteTask(t *testing.T) {
	tests := []struct {
		name    string
		task    string
		ns      string
		status  int
		wantErr bool
	}{
		{
			name:   "success",
			task:   "my-task",
			ns:     "ns1",
			status: http.StatusOK,
		},
		{
			name:    "not found",
			task:    "missing",
			status:  http.StatusNotFound,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedMethod = r.Method
				w.WriteHeader(tt.status)
				if tt.status >= 400 {
					w.Write([]byte("error body")) //nolint:errcheck
				}
			}))
			defer srv.Close()

			c := New(srv.URL, "tok")
			c.Namespace = tt.ns
			err := c.DeleteTask(context.Background(), tt.task)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if capturedMethod != http.MethodDelete {
				t.Errorf("method = %q, want DELETE", capturedMethod)
			}
		})
	}
}

func TestGetTaskLogs(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			status: http.StatusOK,
			resp:   TaskLogsResponse{Logs: "line1\nline2", JobName: "job-1"},
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			resp:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			result, err := c.GetTaskLogs(context.Background(), "task1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && result.Logs != "line1\nline2" {
				t.Errorf("logs = %q, want %q", result.Logs, "line1\nline2")
			}
		})
	}
}

func TestGetTaskResult(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			status: http.StatusOK,
			resp:   TaskResultResponse{Result: "done!"},
		},
		{
			name:    "server error",
			status:  http.StatusNotFound,
			resp:    "not found",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			c.Namespace = "ns1"
			result, err := c.GetTaskResult(context.Background(), "t1")
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && result.Result != "done!" {
				t.Errorf("result = %q, want %q", result.Result, "done!")
			}
		})
	}
}

func TestListAgents(t *testing.T) {
	tests := []struct {
		name    string
		ns      string
		status  int
		resp    any
		wantLen int
		wantErr bool
	}{
		{
			name:   "success",
			ns:     "ns1",
			status: http.StatusOK,
			resp: agentListResponse{
				Items: []AgentDetail{
					{
						"metadata": map[string]any{"name": testAgentName},
						"spec": map[string]any{
							"model":   map[string]any{"name": testModelName},
							"runtime": map[string]any{"type": "container"},
						},
						"status": map[string]any{"activeTasks": float64(3)},
					},
				},
			},
			wantLen: 1,
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			resp:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			agents, err := c.ListAgents(context.Background(), tt.ns)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if len(agents) != tt.wantLen {
					t.Fatalf("len(agents) = %d, want %d", len(agents), tt.wantLen)
				}
				if tt.wantLen > 0 {
					if agents[0].Name != testAgentName {
						t.Errorf("name = %q, want agent1", agents[0].Name)
					}
					if agents[0].Model != testModelName {
						t.Errorf("model = %q, want gpt-4", agents[0].Model)
					}
					if agents[0].Runtime != "container" {
						t.Errorf("runtime = %q, want container", agents[0].Runtime)
					}
					if agents[0].Active != 3 {
						t.Errorf("active = %d, want 3", agents[0].Active)
					}
				}
			}
		})
	}
}

func TestListAgentsAndSkillsReadEveryPage(t *testing.T) {
	repeat := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("namespace") != "team-a" {
			t.Errorf("namespace = %q, want team-a", r.URL.Query().Get("namespace"))
		}
		name, next := "first", "page-2"
		if r.URL.Query().Get("continue") == "page-2" {
			name = "second"
			if !repeat {
				next = ""
			}
		}
		fmt.Fprintf(w, `{"items":[{"name":%q,"metadata":{"name":%q}}],"metadata":{"continue":%q}}`, name, name, next) //nolint:errcheck
	}))
	defer srv.Close()
	c := NewWithNamespace(srv.URL, "", "team-a")

	agents, err := c.ListAgents(t.Context(), "team-a")
	if err != nil || len(agents) != 2 || agents[1].Name != "second" {
		t.Fatalf("ListAgents = %+v, %v, want both pages", agents, err)
	}
	skills, err := c.ListSkills(t.Context())
	if err != nil || len(skills) != 2 || skills[1].Name != "second" {
		t.Fatalf("ListSkills = %+v, %v, want both pages", skills, err)
	}

	repeat = true
	if _, err := c.ListSkills(t.Context()); err == nil || !strings.Contains(err.Error(), "repeated a continue token") {
		t.Fatalf("ListSkills with a repeated token = %v, want an error", err)
	}
}

func TestGetAgent(t *testing.T) {
	tests := []struct {
		name    string
		agent   string
		ns      string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			agent:  testAgentName,
			ns:     "ns1",
			status: http.StatusOK,
			resp:   AgentDetail{"metadata": map[string]any{"name": testAgentName}},
		},
		{
			name:    "not found",
			agent:   "missing",
			status:  http.StatusNotFound,
			resp:    "not found",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedPath = r.URL.Path
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			c.Namespace = tt.ns
			result, err := c.GetAgent(context.Background(), tt.agent)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if result == nil {
					t.Fatal("expected non-nil result")
				}
				if capturedPath != "/api/v1/agents/"+tt.agent {
					t.Errorf("path = %q, want /api/v1/agents/%s", capturedPath, tt.agent)
				}
			}
		})
	}
}

func TestDeleteAgent(t *testing.T) {
	tests := []struct {
		name    string
		agent   string
		ns      string
		status  int
		wantErr bool
	}{
		{
			name:   "success",
			agent:  testAgentName,
			ns:     "ns1",
			status: http.StatusOK,
		},
		{
			name:    "not found",
			agent:   "missing",
			status:  http.StatusNotFound,
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedMethod string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedMethod = r.Method
				w.WriteHeader(tt.status)
				if tt.status >= 400 {
					w.Write([]byte("error")) //nolint:errcheck
				}
			}))
			defer srv.Close()

			c := New(srv.URL, "tok")
			c.Namespace = tt.ns
			err := c.DeleteAgent(context.Background(), tt.agent)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if capturedMethod != http.MethodDelete {
				t.Errorf("method = %q, want DELETE", capturedMethod)
			}
		})
	}
}

func TestStreamChat(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantErr    bool
		errContain string
	}{
		{
			name:   "success",
			status: http.StatusOK,
			body:   "event: message\ndata: {\"content\":\"hello\"}\n\n",
		},
		{
			name:       "unauthorized",
			status:     http.StatusUnauthorized,
			body:       "",
			wantErr:    true,
			errContain: "authentication failed",
		},
		{
			name:       "server error",
			status:     http.StatusInternalServerError,
			body:       "internal error",
			wantErr:    true,
			errContain: "server error",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var capturedContentType string
			var capturedAccept string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capturedContentType = r.Header.Get("Content-Type")
				capturedAccept = r.Header.Get("Accept")
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body)) //nolint:errcheck
			}))
			defer srv.Close()

			c := NewWithNamespace(srv.URL, "tok", "default")
			reader, resp, err := c.StreamChat(context.Background(), ChatRequest{Message: "hi"})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if tt.wantErr {
				if tt.errContain != "" && !strings.Contains(err.Error(), tt.errContain) {
					t.Errorf("error %q should contain %q", err.Error(), tt.errContain)
				}
				return
			}
			if reader == nil {
				t.Fatal("expected non-nil reader")
			}
			if resp != nil {
				resp.Body.Close() //nolint:errcheck
			}
			if capturedContentType != "application/json" {
				t.Errorf("content-type = %q, want application/json", capturedContentType)
			}
			if capturedAccept != "text/event-stream" {
				t.Errorf("accept = %q, want text/event-stream", capturedAccept)
			}
		})
	}
}

func TestStreamChat_NamespaceFromClient(t *testing.T) {
	var capturedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := NewWithNamespace(srv.URL, "", "client-ns")
	reader, resp, err := c.StreamChat(context.Background(), ChatRequest{Message: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if reader != nil && resp != nil {
		resp.Body.Close() //nolint:errcheck
	}

	var req ChatRequest
	json.Unmarshal(capturedBody, &req) //nolint:errcheck
	if req.Namespace != "client-ns" {
		t.Errorf("namespace = %q, want client-ns", req.Namespace)
	}
}

func TestGetChatConfig(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		resp    any
		wantErr bool
	}{
		{
			name:   "success",
			status: http.StatusOK,
			resp: ChatConfigResponse{
				Enabled:        true,
				Provider:       "openai",
				Model:          testModelName,
				AvailableTools: []string{"code_exec", "web_search"},
			},
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			resp:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
				json.NewEncoder(w).Encode(tt.resp) //nolint:errcheck
			}))
			defer srv.Close()

			c := New(srv.URL, "")
			cfg, err := c.GetChatConfig(context.Background())
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr {
				if !cfg.Enabled {
					t.Error("expected enabled=true")
				}
				if cfg.Model != testModelName {
					t.Errorf("model = %q, want gpt-4", cfg.Model)
				}
			}
		})
	}
}

func TestStreamTaskLogs(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
		body        string
		wantOut     string
		wantErr     bool
	}{
		{
			name:    "success",
			status:  http.StatusOK,
			body:    "data: line1\ndata: line2\n",
			wantOut: "line1\nline2\n",
		},
		{
			name:        "finished task",
			status:      http.StatusOK,
			contentType: "application/json; charset=utf-8",
			body:        `{"logs":"line1\nline2"}`,
			wantOut:     "line1\nline2\n",
		},
		{
			name:        "finished task without logs",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"message":"no logs available"}`,
			wantOut:     "no logs available\n",
		},
		{
			name:        "malformed finished task",
			status:      http.StatusOK,
			contentType: "application/json",
			body:        `{"logs":`,
			wantErr:     true,
		},
		{
			name:    "server error",
			status:  http.StatusInternalServerError,
			body:    "error",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.contentType != "" {
					w.Header().Set("Content-Type", tt.contentType)
				}
				w.WriteHeader(tt.status)
				w.Write([]byte(tt.body)) //nolint:errcheck
			}))
			defer srv.Close()

			var buf bytes.Buffer
			c := New(srv.URL, "tok")
			err := c.StreamTaskLogs(context.Background(), "t1", StreamLogsOptions{
				Namespace: "ns1",
				Writer:    &buf,
			})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && buf.String() != tt.wantOut {
				t.Errorf("output = %q, want %q", buf.String(), tt.wantOut)
			}
		})
	}
}

type failingLogWriter struct{}

func (failingLogWriter) Write([]byte) (int, error) { return 0, errors.New("no space left on device") }

func TestStreamTaskLogsFailsWhenLogsCannotBeWritten(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("data: line\n\n"))
	}))
	defer srv.Close()

	err := New(srv.URL, "").StreamTaskLogs(context.Background(), "t1", StreamLogsOptions{Writer: failingLogWriter{}})
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("err = %v, want the write error", err)
	}
}

func TestStreamTaskLogs_NilWriter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("data: line\n")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	err := c.StreamTaskLogs(context.Background(), "t1", StreamLogsOptions{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestDoGet_AuthHeader(t *testing.T) {
	var capturedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "secret-token")
	_, err := c.doGet(context.Background(), srv.URL+"/test")
	if err != nil {
		t.Fatal(err)
	}
	if capturedAuth != "Bearer secret-token" {
		t.Errorf("auth = %q, want Bearer secret-token", capturedAuth)
	}
}

func TestDoGet_NoAuthWhenEmpty(t *testing.T) {
	var capturedAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("{}")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.doGet(context.Background(), srv.URL+"/test")
	if err != nil {
		t.Fatal(err)
	}
	if capturedAuth != "" {
		t.Errorf("auth = %q, want empty", capturedAuth)
	}
}

func TestStringField(t *testing.T) {
	tests := []struct {
		name string
		m    map[string]any
		keys []string
		want string
	}{
		{
			name: "nested value",
			m:    map[string]any{"metadata": map[string]any{"name": "test"}},
			keys: []string{"metadata", "name"},
			want: "test",
		},
		{
			name: "top-level value",
			m:    map[string]any{"name": "test"},
			keys: []string{"name"},
			want: "test",
		},
		{
			name: "missing key",
			m:    map[string]any{"other": "val"},
			keys: []string{"metadata", "name"},
			want: "",
		},
		{
			name: "non-string value",
			m:    map[string]any{"count": 42},
			keys: []string{"count"},
			want: "",
		},
		{
			name: "empty keys",
			m:    map[string]any{"a": "b"},
			keys: []string{},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := StringField(tt.m, tt.keys...)
			if got != tt.want {
				t.Errorf("StringField() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractTaskSummary(t *testing.T) {
	item := TaskDetail{
		"metadata": map[string]any{
			"name":              "task1",
			"namespace":         "ns1",
			"creationTimestamp": "2024-01-01T00:00:00Z",
		},
		"spec":   map[string]any{"type": "ai"},
		"status": map[string]any{"phase": "Succeeded", "iteration": float64(5)},
	}

	s := extractTaskSummary(item)
	if s.Name != "task1" {
		t.Errorf("name = %q, want task1", s.Name)
	}
	if s.Namespace != "ns1" {
		t.Errorf("namespace = %q, want ns1", s.Namespace)
	}
	if s.Type != "ai" {
		t.Errorf("type = %q, want ai", s.Type)
	}
	if s.Phase != "Succeeded" {
		t.Errorf("phase = %q, want Succeeded", s.Phase)
	}
	if s.Iteration != 5 {
		t.Errorf("iteration = %d, want 5", s.Iteration)
	}
}

func TestExtractAgentSummary(t *testing.T) {
	item := AgentDetail{
		"metadata": map[string]any{"name": testAgentName},
		"spec": map[string]any{
			"model":   map[string]any{"name": testModelName},
			"runtime": map[string]any{"type": "container"},
		},
		"status": map[string]any{"activeTasks": float64(2)},
	}

	s := extractAgentSummary(item)
	if s.Name != testAgentName {
		t.Errorf("name = %q, want agent1", s.Name)
	}
	if s.Model != testModelName {
		t.Errorf("model = %q, want gpt-4", s.Model)
	}
	if s.Runtime != "container" {
		t.Errorf("runtime = %q, want container", s.Runtime)
	}
	if s.Active != 2 {
		t.Errorf("active = %d, want 2", s.Active)
	}
}

func TestExtractAgentSummaryNamesAReferencedRuntime(t *testing.T) {
	s := extractAgentSummary(AgentDetail{"spec": map[string]any{
		"runtime": map[string]any{"runtimeRef": map[string]any{"name": "team-harness"}},
	}})
	if s.Runtime != "team-harness" {
		t.Errorf("Runtime = %q, want the referenced AgentRuntime", s.Runtime)
	}
}

func TestExtractAgentSummary_MissingFields(t *testing.T) {
	item := AgentDetail{"metadata": map[string]any{"name": testAgentName}}
	s := extractAgentSummary(item)
	if s.Name != testAgentName {
		t.Errorf("name = %q, want agent1", s.Name)
	}
	if s.Model != "" {
		t.Errorf("model = %q, want empty", s.Model)
	}
	if s.Active != 0 {
		t.Errorf("active = %d, want 0", s.Active)
	}
}

func TestListTasks_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.ListTasks(context.Background(), ListTasksOptions{})
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("expected decode error, got %v", err)
	}
}

func TestGetTask_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.GetTask(context.Background(), "t1")
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("expected decode error, got %v", err)
	}
}

func TestGetAgent_InvalidJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("not json")) //nolint:errcheck
	}))
	defer srv.Close()

	c := New(srv.URL, "")
	_, err := c.GetAgent(context.Background(), "a1")
	if err == nil || !strings.Contains(err.Error(), "decode") {
		t.Errorf("expected decode error, got %v", err)
	}
}

func TestDoJSONAndTxnToken(t *testing.T) {
	var gotTxn string
	var gotNamespace string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTxn = r.Header.Get("Txn-Token")
		gotNamespace = r.URL.Query().Get("namespace")
		if r.Method != http.MethodPost {
			t.Fatalf("method = %s, want POST", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ok": true}) //nolint:errcheck
	}))
	defer srv.Close()

	c := NewWithNamespace(srv.URL, "bearer", "team-a")
	c.TxnToken = "txn-secret"
	result, err := c.DoJSON(context.Background(), http.MethodPost, "/api/v1/example", nil, []byte(`{"hello":"world"}`))
	if err != nil {
		t.Fatalf("DoJSON error: %v", err)
	}
	m, ok := result.(map[string]any)
	if !ok || m["ok"] != true {
		t.Fatalf("result = %#v", result)
	}
	if gotTxn != "txn-secret" {
		t.Fatalf("Txn-Token = %q, want txn-secret", gotTxn)
	}
	if gotNamespace != "team-a" {
		t.Fatalf("namespace query = %q, want team-a", gotNamespace)
	}
}

func TestEveryRequestExplainsHowToSignIn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte("token expired"))
	}))
	defer srv.Close()
	c := New(srv.URL, "expired")
	for name, call := range map[string]func() error{
		"get":      func() error { _, err := c.GetTask(t.Context(), "t1"); return err },
		"follow":   func() error { _, err := c.Stream(t.Context(), "/api/v1/tasks/t1/stream", nil); return err },
		"logs":     func() error { return c.StreamTaskLogs(t.Context(), "t1", StreamLogsOptions{}) },
		"download": func() error { _, _, err := c.DownloadArtifact(t.Context(), "t1", "report.md"); return err },
		"copy":     func() error { _, err := c.OperatorCopyFrom(t.Context(), "t1", "main.go", 0, io.Discard); return err },
	} {
		err := call()
		var responseErr *HTTPResponseError
		if !errors.As(err, &responseErr) || responseErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s error = %v, want a typed HTTP 401", name, err)
		}
		if !strings.Contains(err.Error(), "token expired") || !strings.Contains(err.Error(), "run 'orka auth login'") {
			t.Fatalf("%s error = %q, want the reason and how to sign in", name, err)
		}
	}
}
