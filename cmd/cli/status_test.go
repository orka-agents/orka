package main

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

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
	identityOnly := []string{identityPath}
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
			name: "unauthenticated", identityCode: http.StatusUnauthorized,
			wantRequests: identityOnly, wantStderr: "Authentication failed (HTTP 401)",
		},
		{
			name: "forbidden", identityCode: http.StatusForbidden,
			wantRequests: identityOnly, wantStderr: "Authorization failed (HTTP 403)",
		},
		{
			name: "identity transport failure",
			wantRequests: identityOnly, wantStderr: "Could not complete the API identity check",
		},
		{
			name: "identity decode failure", identityCode: http.StatusOK, identityBody: identityMarker,
			wantRequests: identityOnly, wantStderr: "Could not complete the API identity check",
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
			if len(test.wantRequests) == 1 {
				require.Contains(t, stderr.String(), "Skipping task and agent queries")
			}
			require.NotContains(t, stdout.String()+stderr.String(), identityMarker)
			require.NotContains(t, stdout.String()+stderr.String(), "Unreachable")
		})
	}
}
