package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/cli/client"
)

const tasksAPIPath = "/api/v1/tasks"

type statusRoundTripper func(*http.Request) (*http.Response, error)

func (transport statusRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestRunStatus(t *testing.T) {
	const identityPath = "/api/v1/auth/whoami"
	const identityMarker = "private-identity-fixture"
	identityAndProbes := []string{identityPath, "/healthz", "/readyz"}
	allRequests := []string{identityPath, "/api/v1/tasks", "/api/v1/agents", "/healthz", "/readyz"}
	for _, test := range []struct {
		name         string
		identityCode int
		identityBody string
		healthCode   int
		readyCode    int
		tasksFail    bool
		wantRequests []string
		wantStdout   []string
		wantStderr   string
		skipsQueries bool
	}{
		{
			name: "hidden probes", identityCode: http.StatusOK,
			healthCode: http.StatusNotFound, readyCode: http.StatusNotFound,
			wantRequests: allRequests,
			wantStdout:   []string{"✓ Reachable", "Running:    1", "Agents:    1", "Health:  not exposed", "Ready:   not exposed"},
		},
		{
			name: "exposed probes", identityCode: http.StatusOK,
			healthCode: http.StatusOK, readyCode: http.StatusOK,
			wantRequests: allRequests,
			wantStdout:   []string{"Running:    1", "Agents:    1", "Health:  ✓ Healthy", "Ready:   ✓ Ready"},
		},
		{
			name: "health probe failure", identityCode: http.StatusOK,
			healthCode: http.StatusServiceUnavailable, readyCode: http.StatusOK,
			wantRequests: allRequests,
			wantStdout:   []string{"Running:    1", "Agents:    1", "Health:  ✗ Probe failed (HTTP 503)", "Ready:   ✓ Ready"},
		},
		{
			name: "task failure does not skip agents", identityCode: http.StatusOK, tasksFail: true,
			healthCode: http.StatusOK, readyCode: http.StatusOK,
			wantRequests: allRequests,
			wantStdout:   []string{"Agents:    1", "Health:  ✓ Healthy", "Ready:   ✓ Ready"},
			wantStderr:   "Tasks:   ✗ Error (API error (HTTP 500): task list failed)",
		},
		{
			name: "unauthenticated still reports probes", identityCode: http.StatusUnauthorized,
			healthCode: http.StatusOK, readyCode: http.StatusOK,
			wantRequests: identityAndProbes,
			wantStdout:   []string{"Health:  ✓ Healthy", "Ready:   ✓ Ready"},
			wantStderr:   "Authentication failed (HTTP 401)", skipsQueries: true,
		},
		{
			name: "forbidden still reports probes", identityCode: http.StatusForbidden,
			healthCode: http.StatusNotFound, readyCode: http.StatusServiceUnavailable,
			wantRequests: identityAndProbes,
			wantStdout:   []string{"Health:  not exposed", "Ready:   ✗ Probe failed (HTTP 503)"},
			wantStderr:   "Authorization failed (HTTP 403)", skipsQueries: true,
		},
		{
			name:       "identity transport failure",
			healthCode: http.StatusOK, readyCode: http.StatusOK,
			wantRequests: identityAndProbes,
			wantStdout:   []string{"Health:  ✓ Healthy", "Ready:   ✓ Ready"},
			wantStderr:   "Could not complete the API identity check", skipsQueries: true,
		},
		{
			name: "identity decode failure", identityCode: http.StatusOK, identityBody: identityMarker,
			healthCode: http.StatusOK, readyCode: http.StatusOK,
			wantRequests: identityAndProbes,
			wantStdout:   []string{"Health:  ✓ Healthy", "Ready:   ✓ Ready"},
			wantStderr:   "Could not complete the API identity check", skipsQueries: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			tasksCode, tasksBody := http.StatusOK, `{"items":[{"status":{"phase":"Running"}}]}`
			if test.tasksFail {
				tasksCode, tasksBody = http.StatusInternalServerError, "task list failed"
			}
			identityBody := test.identityBody
			if identityBody == "" {
				identityBody = `{"subject":"` + identityMarker + `"}`
			}
			responses := map[string]struct {
				code int
				body string
			}{
				identityPath:     {test.identityCode, identityBody},
				"/api/v1/tasks":  {tasksCode, tasksBody},
				"/api/v1/agents": {http.StatusOK, `{"items":[{"metadata":{"name":"test-agent"}}]}`},
				"/healthz":       {test.healthCode, `{"status":"ok"}`},
				"/readyz":        {test.readyCode, `{"status":"ok"}`},
			}
			requests := make([]string, 0, len(allRequests))
			apiClient := &client.Client{
				BaseURL: "https://orka.example.test",
				HTTPClient: &http.Client{Transport: statusRoundTripper(func(req *http.Request) (*http.Response, error) {
					path := req.URL.Path
					requests = append(requests, path)
					response, exists := responses[path]
					if !exists || response.code == 0 {
						return nil, errors.New("no response available")
					}
					return &http.Response{StatusCode: response.code, Body: io.NopCloser(strings.NewReader(response.body))}, nil
				})},
			}
			var stdout, stderr bytes.Buffer
			runStatus(t.Context(), apiClient, &stdout, &stderr)
			require.Equal(t, test.wantRequests, requests)
			for _, want := range test.wantStdout {
				require.Contains(t, stdout.String(), want)
			}
			if test.wantStderr == "" {
				require.Empty(t, stderr.String())
			} else {
				require.Contains(t, stderr.String(), test.wantStderr)
			}
			if test.skipsQueries {
				require.Contains(t, stderr.String(), "Skipping task and agent queries")
				require.NotContains(t, requests, "/api/v1/tasks")
				require.NotContains(t, requests, "/api/v1/agents")
			}
			require.NotContains(t, stdout.String()+stderr.String(), identityMarker)
			require.NotContains(t, stdout.String()+stderr.String(), "Unreachable")
		})
	}
}

func TestRunStatusProbesSurviveExpiredAPIDeadline(t *testing.T) {
	var requests []string
	apiClient := &client.Client{
		BaseURL: "https://orka.example.test",
		HTTPClient: &http.Client{Transport: statusRoundTripper(func(req *http.Request) (*http.Response, error) {
			requests = append(requests, req.URL.Path)
			switch req.URL.Path {
			case "/healthz", "/readyz":
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"status":"ok"}`))}, nil
			default:
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
		})},
	}
	var stdout, stderr bytes.Buffer
	runStatusWithTimeouts(t.Context(), apiClient, &stdout, &stderr, 20*time.Millisecond, time.Second)
	require.Equal(t, []string{"/api/v1/auth/whoami", "/healthz", "/readyz"}, requests)
	require.Contains(t, stdout.String(), "Health:  ✓ Healthy")
	require.Contains(t, stdout.String(), "Ready:   ✓ Ready")
	require.Contains(t, stderr.String(), "Could not complete the API identity check")
}

func TestStatusReadsTheSelectedNamespace(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	namespaces := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		namespaces[r.URL.Path] = r.URL.Query().Get("namespace")
		_, _ = io.WriteString(w, `{"items":[]}`)
	}))
	defer srv.Close()
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(io.Discard)
	root.SetArgs([]string{"status", "-n", "team-a", "--server", srv.URL})
	require.NoError(t, root.Execute())
	require.Equal(t, "team-a", namespaces[tasksAPIPath])
	require.Equal(t, "team-a", namespaces["/api/v1/agents"])
}

func TestStatusCountsTasksBeyondTheFirstPage(t *testing.T) {
	for _, tc := range []struct {
		name, counts, want, wantErr string
	}{
		{
			name: "server counts", counts: `{"items":[],"counts":{"phases":{"Running":7,"Succeeded":240,"Finalizing":2,"Cancelled":3}}}`,
			want: "    Running:    7\n    Succeeded:  240\n    Failed:     0\n    Finalizing: 2\n    Cancelled:  3\n",
		},
		{
			name: "older server", counts: `{"items":[]}`,
			want:    "    Running:    1\n    Succeeded:  0\n    Failed:     0\n    Cancelled:  1\n",
			wantErr: "counting only the first 2 (the server does not report task counts)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := `{"items":[]}`
				if r.URL.Path == tasksAPIPath {
					body = `{"items":[{"status":{"phase":"Running"}},{"status":{"phase":"Cancelled"}}],"metadata":{"continue":"page-2"}}`
					if r.URL.Query().Get("view") == "counts" {
						body = tc.counts
					}
				}
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()
			var stdout, stderr bytes.Buffer
			runStatus(t.Context(), client.NewWithNamespace(srv.URL, "", ""), &stdout, &stderr)
			require.Contains(t, stdout.String(), tc.want)
			require.Contains(t, stderr.String(), tc.wantErr)
		})
	}
}
