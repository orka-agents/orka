package service

import (
	"net/http"
	"testing"

	"github.com/orka-agents/orka/internal/publisher"
)

func TestGitHubPRReconcilerReportsTheHTTPStatus(t *testing.T) {
	reconciler := newGitHubTestReconciler(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeGitHubTestJSON(t, w, http.StatusForbidden, map[string]string{"message": "private forge error"})
	}))
	_, err := publisher.ReconcilePullRequest(t.Context(), githubTestIntent(), reconciler)
	status, response, _ := errorResponse(err, OperationMetadata{}, "")
	if status != http.StatusBadGateway || response.Message != "GitHub REST API request failed with HTTP 403" {
		t.Fatalf("response = %d %q, want 502 naming HTTP 403 and nothing from the body", status, response.Message)
	}
}
