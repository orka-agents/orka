//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func refuseWorkspaceDeltaUploads(t *testing.T) *RemoteArtifactUploader {
	t.Helper()
	client, err := newDefaultArtifactClient("http://127.0.0.1:1", http.DefaultClient, ArtifactAuthorizationProviderFunc(
		func(context.Context, ArtifactAuthorizationRequest) (artifactcap.Authorization, error) {
			t.Error("a workspace delta that must stay private was sent for upload")
			return artifactcap.Authorization{}, os.ErrPermission
		},
	))
	if err != nil {
		t.Fatal(err)
	}
	uploader, err := NewRemoteArtifactUploader(client)
	if err != nil {
		t.Fatal(err)
	}
	return uploader
}

func validateChangedWorkspace(
	t *testing.T, intent harnessv2.WorkspaceIntent, limits harnessv2.WorkspaceDeltaLimits, uploader *RemoteArtifactUploader, files func(credential string) map[string]string,
) (int, []byte, harnessv2.RuntimeSessionState, int) {
	t.Helper()
	server, cfg, profile := newTestServer(t, "immediate")
	server.cfg.ArtifactUploader = uploader
	create, state := createIdleTestSession(t, server, cfg, profile)
	server.mu.Lock()
	state.workspaceIntent = intent
	workspace, credential := state.paths.Workspace, string(state.providerProxy.credential)
	server.mu.Unlock()
	for name, content := range files(credential) {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	limits.MaxBytes, limits.MaxEntries = 1<<20, 100
	request := awaitingWorkspaceDelta(t, server, cfg, create, state, limits)
	response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1/workspace-deltas/delta-1", request, cfg)
	server.mu.Lock()
	defer server.mu.Unlock()
	return response.Code, response.Body.Bytes(), state.descriptor.State, len(state.deltas)
}

func sessionIsRetired(state harnessv2.RuntimeSessionState) bool {
	return state == harnessv2.RuntimeSessionStatePoisoned ||
		state == harnessv2.RuntimeSessionStateDeleting ||
		state == harnessv2.RuntimeSessionStateDeleted
}

func decodeWorkspaceDelta(t *testing.T, status int, body []byte) harnessv2.WorkspaceDeltaDescriptor {
	t.Helper()
	var response harnessv2.CreateWorkspaceDeltaResponse
	if err := json.Unmarshal(body, &response); err != nil || status != http.StatusOK {
		t.Fatalf("workspace delta status = %d body=%s: %v", status, body, err)
	}
	return response.Delta
}

func TestWorkspaceDeltaRefusesUnsafeChangesWithoutUploading(t *testing.T) {
	for _, test := range []struct {
		name    string
		limits  harnessv2.WorkspaceDeltaLimits
		files   func(credential string) map[string]string
		message string
	}{
		{name: "session credential", message: "session credential", files: func(credential string) map[string]string {
			return map[string]string{"notes.txt": credential}
		}},
		{name: "path outside the allowed paths", limits: harnessv2.WorkspaceDeltaLimits{AllowedPaths: []string{"docs/**"}}, message: harnessv2.WorkspaceDeltaDisallowedPathMessage, files: func(string) map[string]string {
			return map[string]string{"main.go": "package main\n"}
		}},
		{name: "binary file", limits: harnessv2.WorkspaceDeltaLimits{RejectBinaryFiles: true}, message: "binary file", files: func(string) map[string]string {
			return map[string]string{"image.bin": "\x00\x01\x02"}
		}},
		{name: "too many files", limits: harnessv2.WorkspaceDeltaLimits{MaxChangedFiles: 1}, message: "changed-file limit", files: func(string) map[string]string {
			return map[string]string{"a.txt": "a\n", "b.txt": "b\n"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			status, body, state, deltas := validateChangedWorkspace(t, harnessv2.WorkspaceIntentWrite, test.limits, refuseWorkspaceDeltaUploads(t), test.files)
			if status != http.StatusConflict || !strings.Contains(string(body), test.message) {
				t.Fatalf("workspace delta status = %d body=%s, want a refusal naming the %s", status, body, test.message)
			}
			if !sessionIsRetired(state) || deltas != 0 {
				t.Fatalf("a refused workspace delta left state %s and %d deltas", state, deltas)
			}
		})
	}
}

func TestWorkspaceDeltaUploadsWriteChangesForPublication(t *testing.T) {
	uploader, assertUploaded := pinnedNativeArtifactUploader(t, "changed by the session")
	status, body, state, _ := validateChangedWorkspace(t, harnessv2.WorkspaceIntentWrite, harnessv2.WorkspaceDeltaLimits{}, uploader, func(string) map[string]string {
		return map[string]string{"native-write.txt": "changed by the session\n"}
	})
	delta := decodeWorkspaceDelta(t, status, body)
	if delta.State != harnessv2.WorkspaceDeltaPrepared || !delta.PublicationSafe || delta.Artifact == nil || state != harnessv2.RuntimeSessionStatePublicationPrepared {
		t.Fatalf("write delta = %#v with session state %s", delta, state)
	}
	assertUploaded(*delta.Artifact)
}

func TestWorkspaceDeltaNeverPublishesChangesFromAReadOnlySession(t *testing.T) {
	status, body, state, _ := validateChangedWorkspace(t, harnessv2.WorkspaceIntentRead, harnessv2.WorkspaceDeltaLimits{}, refuseWorkspaceDeltaUploads(t), func(string) map[string]string {
		return map[string]string{"notes.txt": "unexpected\n"}
	})
	delta := decodeWorkspaceDelta(t, status, body)
	if delta.State != harnessv2.WorkspaceDeltaReadOnlyModified || delta.PublicationSafe || delta.Artifact != nil || !sessionIsRetired(state) {
		t.Fatalf("read-only delta = %#v with session state %s", delta, state)
	}
}
