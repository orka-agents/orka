package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

func TestBaseMergeSessionMaterializesBothArtifacts(t *testing.T) {
	server, cfg, profile := newTestServer(t, "immediate")
	profile.WorkspaceIntent = harnessv2.WorkspaceIntentWrite
	digest, err := harnessv2.CanonicalProfileDigest(profile)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Fence.RuntimeProfileDigest = digest
	cfg.Capabilities.RuntimeProfileDigest = digest
	cfg.Capabilities.SupportsWorkspaceMerge = true
	server.cfg.Fence = cfg.Fence
	server.cfg.Capabilities = cfg.Capabilities
	request := testCreateSessionRequest(t, cfg, profile)
	artifact := func(id string) harnessv2.ArtifactReference {
		return harnessv2.ArtifactReference{ArtifactID: harnessv2.ArtifactID(id), Digest: testDigest(id), SizeBytes: 512, MediaType: artifactcap.MediaTypeWorkspaceTar}
	}
	head := artifact("head")
	request.Workspace.Intent = harnessv2.WorkspaceIntentWrite
	request.Workspace.Baseline.Artifact = &head
	request.Workspace.Baseline.Revision = strings.Repeat("a", 40)
	request.Workspace.Baseline.MergeRevision = strings.Repeat("b", 40)
	request.Workspace.Merge = &harnessv2.WorkspaceMerge{Artifact: artifact("merge"), Revision: request.Workspace.Baseline.MergeRevision, Conflicts: []string{"conflict.txt"}}
	request.WorkspaceArtifactAuthorization = &harnessv2.ArtifactAuthorization{Capability: "head", RequestDigest: testDigest("head")}
	request.MergeArtifactAuthorization = &harnessv2.ArtifactAuthorization{Capability: "merge", RequestDigest: testDigest("merge")}
	server.cfg.WorkspaceMaterializer = WorkspaceMaterializerFunc(func(_ context.Context, r harnessv2.CreateRuntimeSessionRequest, dest string) error {
		id := string(r.Workspace.Baseline.Artifact.ArtifactID)
		if r.WorkspaceArtifactAuthorization == nil || r.WorkspaceArtifactAuthorization.Capability != id {
			return errors.New("wrong artifact authorization")
		}
		if id == "merge" {
			if err := os.WriteFile(filepath.Join(dest, "base.txt"), []byte("base"), 0o644); err != nil {
				return err
			}
		}
		return os.WriteFile(filepath.Join(dest, "conflict.txt"), []byte(id), 0o644)
	})
	request.Metadata.RequestDigest = ""
	sealRequest(t, &request.Metadata.RequestDigest, request)
	bad := request
	bad.MergeArtifactAuthorization = nil
	if err := bad.ValidateAt(request.Metadata.ExpiresAt.Add(-1)); err == nil {
		t.Fatal("merge accepted without download authorization")
	}
	created := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", request, cfg)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body.String())
	}
	server.mu.Lock()
	state := server.sessions[request.RuntimeSessionID]
	base, root := state.baseline, state.paths.Workspace
	server.mu.Unlock()
	delta, err := workspacedelta.BuildWithLimits(base, root, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil || len(delta.Changes) != 2 || !slices.Equal(delta.MergeEdits, []string{"conflict.txt"}) {
		t.Fatalf("delta: %v changes=%v edits=%v", err, delta.Changes, delta.MergeEdits)
	}
}

func TestBaseMergeNegotiatesRuntimeCapability(t *testing.T) {
	server, _, _ := newTestServer(t, "immediate")
	server.cfg.Capabilities.SupportsWorkspaceMerge = true
	for _, enabled := range []bool{true, false} {
		req := httptest.NewRequest(http.MethodGet, harnessv2.CapabilitiesPath, nil)
		if enabled {
			req.Header.Set(harnessv2.WorkspaceMergeHeader, "1")
		}
		response := httptest.NewRecorder()
		server.Handler().ServeHTTP(response, req)
		var caps harnessv2.CapabilitiesResponse
		if err := json.NewDecoder(response.Body).Decode(&caps); err != nil || caps.SupportsWorkspaceMerge != enabled {
			t.Fatalf("runtime negotiation %v: %v", enabled, err)
		}
	}
}

func TestBaseMergeCaptureFailures(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded, os.ErrPermission, os.ErrNotExist} {
		err := mergeCaptureFailure(t.Context(), cause)
		creation, ok := errors.AsType[*sessionCreationError](err)
		if !ok || creation.rejectedMessage != "" || !errors.Is(err, cause) {
			t.Fatalf("operational failure rejected: %v", err)
		}
	}
	for _, cause := range []error{workspacedelta.ErrUnsupportedMergeConflict, workspacedelta.ErrIgnoredMergePath, workspacedelta.ErrExcludedPathModified} {
		err := mergeCaptureFailure(t.Context(), &workspacedelta.PathError{Path: "private-path", Err: cause})
		creation, ok := errors.AsType[*sessionCreationError](err)
		if !ok || creation.rejectedMessage == "" {
			t.Fatalf("policy failure accepted: %v", err)
		}
		rejected, ok := errors.AsType[*workspaceRejectedError](err)
		if !ok || rejected.detail != cause.Error() {
			t.Fatal("lost the rejection category or exposed a path")
		}
	}
}
