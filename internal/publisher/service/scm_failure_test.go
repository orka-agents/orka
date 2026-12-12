package service

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/publisher"
)

type scmFailureRoundTripper func(*http.Request) (*http.Response, error)

func (transport scmFailureRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return transport(request)
}

func TestSCMFailureResponsesAreSafe(t *testing.T) {
	const marker = "<test-credential>"
	const diagnostic = "private forge diagnostic"
	const remoteURL = "https://user@forge.example/private/repo"
	reconciler := &githubPRReconciler{
		authorization: marker, requestTimeout: time.Second, maxResponseBytes: 4096,
		httpClient: &http.Client{Transport: scmFailureRoundTripper(func(request *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusUnauthorized, Header: http.Header{},
				Body: io.NopCloser(strings.NewReader(diagnostic + " " + request.URL.String() + " " + request.Header.Get("Authorization"))),
			}, nil
		})},
	}
	err := reconciler.doJSON(t.Context(), http.MethodGet, remoteURL, nil, nil, http.StatusOK)
	for _, test := range []struct {
		err  error
		want publisher.SCMFailure
	}{
		{err: translateGitHubAPIError(err), want: publisher.AuthenticationRefused},
		{
			err:  publisher.ClassifyGitFailure("fetch", "", "remote: "+diagnostic+" "+marker+"\nfatal: unable to access '"+remoteURL+"': The requested URL returned error: 403"),
			want: publisher.PermissionDenied,
		},
	} {
		typed := classifyPublisherError(test.err)
		status, response, _ := errorResponse(typed, OperationMetadata{}, "")
		if response.Code != string(test.want) || response.Message != test.want.Message() {
			t.Fatalf("response did not project the fixed %s diagnostic", test.want)
		}
		var logs bytes.Buffer
		server := &Server{config: Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))}}
		server.logOperationFailure(OperationWorkspaceResolve, OperationMetadata{}, status, response)
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{marker, diagnostic, remoteURL} {
			if strings.Contains(typed.Error(), forbidden) || bytes.Contains(encoded, []byte(forbidden)) || strings.Contains(logs.String(), forbidden) {
				t.Fatal("upstream diagnostic leaked into the error, response, or logs")
			}
		}
	}
}
