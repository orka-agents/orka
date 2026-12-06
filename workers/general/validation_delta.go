package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

const (
	applyDeltaCapabilityFileEnv = "ORKA_DELTA_CAPABILITY_FILE"
	applyDeltaRequestDigestEnv  = "ORKA_DELTA_REQUEST_DIGEST"
	applyDeltaObjectDigestEnv   = "ORKA_DELTA_OBJECT_DIGEST"
	applyDeltaContentLengthEnv  = "ORKA_DELTA_CONTENT_LENGTH"
	applyDeltaRelativeRootEnv   = "ORKA_DELTA_RELATIVE_ROOT"
	applyDeltaArtifactAPIURLEnv = "ORKA_DELTA_ARTIFACT_API_URL"
)

var (
	errValidationDeltaUnavailable = errors.New("workspace delta application unavailable")
	deltaHTTPClient               = &http.Client{
		Timeout: 2 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
)

func applyWorkspaceDeltaInit(ctx context.Context, args []string) error {
	targetRoot := workspaceDir
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		targetRoot = strings.TrimSpace(args[0])
	}
	baseURL := strings.TrimSpace(os.Getenv(applyDeltaArtifactAPIURLEnv))
	objectDigest := strings.TrimSpace(os.Getenv(applyDeltaObjectDigestEnv))
	requestDigest := strings.TrimSpace(os.Getenv(applyDeltaRequestDigestEnv))
	lengthText := strings.TrimSpace(os.Getenv(applyDeltaContentLengthEnv))
	capabilityFile := strings.TrimSpace(os.Getenv(applyDeltaCapabilityFileEnv))
	relativeRoot := strings.TrimSpace(os.Getenv(applyDeltaRelativeRootEnv))

	if baseURL == "" || objectDigest == "" || requestDigest == "" || lengthText == "" || capabilityFile == "" {
		return fmt.Errorf("%w: workspace delta download parameters are incomplete", errValidationDeltaUnavailable)
	}
	contentLength, err := strconv.ParseInt(lengthText, 10, 64)
	if err != nil || contentLength < 0 {
		return fmt.Errorf("%w: workspace delta content length %q is invalid", errValidationDeltaUnavailable, lengthText)
	}
	maxBytes := max(artifactcap.DefaultWorkspaceArtifactMaxBytes, contentLength)
	capabilityBytes, err := os.ReadFile(capabilityFile)
	if err != nil {
		return fmt.Errorf("%w: read delta capability: %w", errValidationDeltaUnavailable, err)
	}
	capability := strings.TrimSpace(string(capabilityBytes))
	if capability == "" {
		return fmt.Errorf("%w: delta capability is empty", errValidationDeltaUnavailable)
	}

	parsedBase, err := url.Parse(baseURL)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" {
		return fmt.Errorf("%w: invalid artifact API URL", errValidationDeltaUnavailable)
	}
	objectPath, err := artifactcap.ObjectPath(objectDigest)
	if err != nil {
		return fmt.Errorf("%w: invalid delta object digest: %w", errValidationDeltaUnavailable, err)
	}
	endpoint := *parsedBase
	endpoint.Path = objectPath
	endpoint.RawQuery = ""
	endpoint.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("%w: build delta download request: %w", errValidationDeltaUnavailable, err)
	}
	req.Header.Set(artifactcap.CapabilityHeader, capability)
	req.Header.Set(artifactcap.RequestDigestHeader, requestDigest)
	req.Header.Set(artifactcap.ContentLengthHeader, strconv.FormatInt(contentLength, 10))
	req.Header.Set(artifactcap.MediaTypeHeader, artifactcap.MediaTypeWorkspaceDelta)

	resp, err := deltaHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w: download workspace delta: %w", errValidationDeltaUnavailable, err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: artifact API returned status %d", errValidationDeltaUnavailable, resp.StatusCode)
	}
	if resp.ContentLength >= 0 && resp.ContentLength != contentLength {
		return fmt.Errorf("%w: workspace delta content length mismatch", errValidationDeltaUnavailable)
	}
	if headerDigest := strings.TrimSpace(resp.Header.Get(artifactcap.ObjectDigestHeader)); headerDigest != "" &&
		subtle.ConstantTimeCompare([]byte(headerDigest), []byte(objectDigest)) != 1 {
		return fmt.Errorf("%w: workspace delta header digest mismatch", errValidationDeltaUnavailable)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, contentLength+1))
	if err != nil {
		return fmt.Errorf("%w: read workspace delta body: %w", errValidationDeltaUnavailable, err)
	}
	if int64(len(data)) != contentLength {
		return fmt.Errorf(
			"%w: workspace delta size %d does not match declared %d",
			errValidationDeltaUnavailable,
			len(data),
			contentLength,
		)
	}
	if err := workspacedelta.ApplyToDirectory(targetRoot, data, workspacedelta.ApplyOptions{
		ExpectedDigest: objectDigest,
		RelativeRoot:   relativeRoot,
		MaxBytes:       maxBytes,
	}); err != nil {
		return fmt.Errorf("%w: apply workspace delta: %w", errValidationDeltaUnavailable, err)
	}
	if err := refreshWorkspaceGitIndex(ctx, targetRoot); err != nil {
		return fmt.Errorf("%w: refresh workspace git index: %w", errValidationDeltaUnavailable, err)
	}
	return nil
}

func refreshWorkspaceGitIndex(ctx context.Context, targetRoot string) error {
	if _, err := os.Stat(filepath.Join(targetRoot, ".git")); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	cmd := exec.CommandContext(
		ctx,
		"git",
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "core.autocrlf=false",
		"-c", "filter.lfs.process=",
		"-c", "filter.lfs.clean=",
		"-c", "filter.lfs.smudge=",
		"-c", "safe.directory="+targetRoot,
		"-C", targetRoot,
		"add", "--all", "--force", "--", ".",
	)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git add: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
