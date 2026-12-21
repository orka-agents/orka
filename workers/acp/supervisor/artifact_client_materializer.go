package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/orka-agents/orka/internal/artifactcap"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/workspacearchive"
)

type workspaceMaterializerLimits = workspacearchive.Limits

var defaultWorkspaceMaterializerLimits = workspacearchive.DefaultLimits()

type remoteWorkspaceMaterializer struct {
	client *ArtifactClient
	limits workspaceMaterializerLimits
}

func NewRemoteWorkspaceMaterializer(client *ArtifactClient) (WorkspaceMaterializer, error) {
	return newRemoteWorkspaceMaterializerWithLimits(client, defaultWorkspaceMaterializerLimits)
}

func newRemoteWorkspaceMaterializerWithLimits(client *ArtifactClient, limits workspaceMaterializerLimits) (WorkspaceMaterializer, error) {
	if client == nil {
		return nil, fmt.Errorf("artifact client is required")
	}
	if limits.MaxEntries < 1 || limits.MaxExpandedBytes < 1 || limits.MaxPathBytes < 1 {
		return nil, fmt.Errorf("workspace materializer limits must be positive")
	}
	return &remoteWorkspaceMaterializer{client: client, limits: limits}, nil
}

func (m *remoteWorkspaceMaterializer) Materialize(ctx context.Context, request harnessv2.CreateRuntimeSessionRequest, destination string) error {
	workspace := request.Workspace
	if err := workspace.Validate(); err != nil {
		return fmt.Errorf("workspace specification: %w", err)
	}
	if err := workspacearchive.RequireEmptyDestination(destination); err != nil {
		return err
	}
	if workspace.Baseline.Artifact == nil {
		return nil
	}
	reference := *workspace.Baseline.Artifact
	if reference.MediaType != artifactcap.MediaTypeWorkspaceTar {
		return fmt.Errorf("workspace artifact media type is unsupported")
	}
	parent := filepath.Dir(destination)
	archive, err := os.CreateTemp(parent, ".workspace-artifact-*.tmp")
	if err != nil {
		return fmt.Errorf("create workspace artifact temp file: %w", err)
	}
	archivePath := archive.Name()
	defer os.Remove(archivePath) //nolint:errcheck
	if err := archive.Chmod(0o600); err != nil {
		_ = archive.Close()
		return fmt.Errorf("secure workspace artifact temp file: %w", err)
	}
	if request.WorkspaceArtifactAuthorization == nil {
		_ = archive.Close()
		return fmt.Errorf("workspace artifact authorization is required")
	}
	authorization := artifactcap.Authorization{Capability: request.WorkspaceArtifactAuthorization.Capability, RequestDigest: request.WorkspaceArtifactAuthorization.RequestDigest}
	if err := m.client.DownloadAuthorized(ctx, reference, authorization, archive); err != nil {
		_ = archive.Close()
		return err
	}
	if err := archive.Sync(); err != nil {
		_ = archive.Close()
		return fmt.Errorf("sync workspace artifact temp file: %w", err)
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		_ = archive.Close()
		return fmt.Errorf("rewind workspace artifact: %w", err)
	}
	stage, err := os.MkdirTemp(parent, ".workspace-materialize-*")
	if err != nil {
		_ = archive.Close()
		return fmt.Errorf("create workspace materialization directory: %w", err)
	}
	defer os.RemoveAll(stage) //nolint:errcheck
	if err := os.Chmod(stage, 0o700); err != nil {
		_ = archive.Close()
		return err
	}
	if err := workspacearchive.Extract(archive, stage, m.limits); err != nil {
		_ = archive.Close()
		return err
	}
	var trailing [1]byte
	if count, trailingErr := archive.Read(trailing[:]); count != 0 || !errors.Is(trailingErr, io.EOF) {
		_ = archive.Close()
		return fmt.Errorf("workspace artifact contains trailing data")
	}
	if err := archive.Close(); err != nil {
		return fmt.Errorf("close workspace artifact temp file: %w", err)
	}
	installRoot := stage
	if workspace.RelativeRoot != "" && workspace.RelativeRoot != "." {
		installRoot, err = materializedWorkspaceRelativeRoot(stage, workspace.RelativeRoot)
		if err != nil {
			return err
		}
		if err := workspacearchive.ValidateBoundary(installRoot, m.limits); err != nil {
			return err
		}
	}
	if err := syncMaterializedTree(installRoot); err != nil {
		return fmt.Errorf("sync materialized workspace: %w", err)
	}
	if err := os.Remove(destination); err != nil {
		return fmt.Errorf("replace empty workspace destination: %w", err)
	}
	if err := os.Rename(installRoot, destination); err != nil {
		return fmt.Errorf("atomically install materialized workspace: %w", err)
	}
	return workspacearchive.SyncDirectory(parent)
}

func materializedWorkspaceRelativeRoot(stage, relativeRoot string) (string, error) {
	current := stage
	for component := range strings.SplitSeq(filepath.FromSlash(relativeRoot), string(os.PathSeparator)) {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("workspace relative root is invalid")
		}
		current = filepath.Join(current, component)
		info, err := os.Lstat(current)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("workspace relative root component is not a materialized directory")
		}
	}
	return current, nil
}
