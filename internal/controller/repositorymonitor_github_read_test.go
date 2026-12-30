package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRepositoryMonitorCIReadsHonorRateLimitHeaders(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		header           string
		value            string
		wantAvailability string
		wantRateLimited  bool
	}{
		{name: "quota used up", header: "X-RateLimit-Remaining", value: "0", wantAvailability: repositoryMonitorEvidenceRateLimited, wantRateLimited: true},
		{name: "retry later", header: "Retry-After", value: "60", wantAvailability: repositoryMonitorEvidenceRateLimited, wantRateLimited: true},
		{name: "permission missing", header: "X-RateLimit-Remaining", value: "4000", wantAvailability: repositoryMonitorEvidenceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(tc.header, tc.value)
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"message":"Forbidden"}`))
			}))
			defer server.Close()
			r := &RepositoryMonitorReconciler{}

			awaiting, err := r.repositoryMonitorCIAwaitingApproval(t.Context(), server.URL, "o", "r", "token", "sha")
			require.False(t, awaiting)
			require.Equal(t, tc.wantRateLimited, err != nil, "approval lookup error: %v", err)

			var checks []repositoryMonitorCheckAnnotationResponse
			availability, _ := repositoryMonitorEvidenceErrorAvailability(r.fetchRepositoryMonitorAuthorizedJSON(t.Context(), server.URL+"/annotations", "token", &checks))
			require.Equal(t, tc.wantAvailability, availability)

			fetch := &repositoryMonitorEvidenceFetch{baseURL: server.URL, owner: "o", repo: "r", token: "token", text: true, jobLogs: true}
			r.repositoryMonitorAddActionsJobLogTail(t.Context(), fetch, 1, &repositoryMonitorCheckEvidence{})
			require.Equal(t, tc.wantRateLimited, fetch.rateLimited)
		})
	}
}

func TestRepositoryMonitorGitHubReadErrorNamesTheRequest(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	var membership struct{}
	err := (&RepositoryMonitorReconciler{}).fetchRepositoryMonitorAuthorizedJSON(t.Context(), server.URL+"/orgs/acme/teams/core/memberships/octocat?page=1", "token", &membership)
	require.ErrorContains(t, err, "GitHub read of /orgs/acme/teams/core/memberships/octocat returned 404")
}

func TestRepositoryMonitorGitHubReadReportsAnOversizedResponse(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`"` + strings.Repeat("x", repositoryMonitorGitHubResponseLimit) + `"`))
	}))
	defer server.Close()

	var body string
	err := (&RepositoryMonitorReconciler{}).fetchRepositoryMonitorAuthorizedJSON(t.Context(), server.URL, "token", &body)
	require.ErrorContains(t, err, "GitHub response exceeds 10485760 bytes")
}
