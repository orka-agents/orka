package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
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
	"github.com/orka-agents/orka/internal/workspacearchive"
	"github.com/orka-agents/orka/internal/workspacedelta"
)

const (
	applyDeltaMediaTypeEnv      = "ORKA_DELTA_MEDIA_TYPE"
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

func validationArtifactMediaType(relativeRoot string) (string, error) {
	mediaType := os.Getenv(applyDeltaMediaTypeEnv)
	if mediaType == "" {
		return artifactcap.MediaTypeWorkspaceDelta, nil
	}
	if mediaType != artifactcap.MediaTypeWorkspaceDelta &&
		(mediaType != artifactcap.MediaTypeWorkspaceTar || relativeRoot != "") {
		return "", fmt.Errorf("%w: invalid validation artifact type", errValidationDeltaUnavailable)
	}
	return mediaType, nil
}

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
	mediaType, err := validationArtifactMediaType(relativeRoot)
	if err != nil {
		return err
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
	req.Header.Set(artifactcap.MediaTypeHeader, mediaType)

	resp, err := validationArtifactResponse(req, capabilityFile)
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

	if mediaType == artifactcap.MediaTypeWorkspaceTar {
		return extractValidationBaseline(resp.Body, targetRoot, objectDigest, contentLength)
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
	applied, err := workspacedelta.ApplyToDirectoryWithResult(targetRoot, data, workspacedelta.ApplyOptions{
		ExpectedDigest: objectDigest,
		RelativeRoot:   relativeRoot,
		MaxBytes:       maxBytes,
	})
	if err != nil {
		return fmt.Errorf("%w: apply workspace delta: %w", errValidationDeltaUnavailable, err)
	}
	if err := refreshWorkspaceGitIndex(ctx, targetRoot, relativeRoot, applied); err != nil {
		return fmt.Errorf("%w: refresh workspace git index: %w", errValidationDeltaUnavailable, err)
	}
	return nil
}

func validationArtifactResponse(req *http.Request, file string) (*http.Response, error) {
	response, err := deltaHTTPClient.Do(req)
	if err != nil ||
		(response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden) {
		return response, err
	}
	_ = response.Body.Close()
	wait, cancel := context.WithTimeout(req.Context(), 90*time.Second)
	defer cancel()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		b, readErr := os.ReadFile(file)
		if readErr != nil {
			return nil, errValidationDeltaUnavailable
		}
		auth := strings.TrimSpace(string(b))
		if auth != "" && auth != req.Header.Get(artifactcap.CapabilityHeader) {
			retry := req.Clone(req.Context())
			retry.Header.Set(artifactcap.CapabilityHeader, auth)
			return deltaHTTPClient.Do(retry)
		}
		select {
		case <-wait.Done():
			return nil, wait.Err()
		case <-tick.C:
		}
	}
}

func extractValidationBaseline(body io.Reader, root, digest string, size int64) error {
	if size <= 0 || artifactcap.ValidateObjectDigest(digest) != nil {
		return errValidationDeltaUnavailable
	}
	limited := &io.LimitedReader{R: body, N: size}
	hash := sha256.New()
	if err := workspacearchive.Extract(io.TeeReader(limited, hash), root, workspacearchive.DefaultLimits()); err != nil {
		return fmt.Errorf("%w: extract baseline: %w", errValidationDeltaUnavailable, err)
	}
	var trailing [1]byte
	n, err := body.Read(trailing[:])
	if n != 0 || !errors.Is(err, io.EOF) || limited.N != 0 || "sha256:"+hex.EncodeToString(hash.Sum(nil)) != digest {
		return fmt.Errorf("%w: invalid baseline content", errValidationDeltaUnavailable)
	}
	if _, err := os.Lstat(filepath.Join(root, ".git")); !errors.Is(err, os.ErrNotExist) {
		return errValidationDeltaUnavailable
	}
	return nil
}

func refreshWorkspaceGitIndex(
	ctx context.Context,
	targetRoot, relativeRoot string,
	applied workspacedelta.ApplyResult,
) error {
	if _, err := os.Stat(filepath.Join(targetRoot, ".git")); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(applied.Deletions) > 0 || len(applied.Upserts) > 0 {
		nullOID := strings.Repeat("0", 40)
		if len(applied.Deletions) > 0 {
			if formatOut, err := runDeltaGitCommand(ctx, targetRoot, nil, "rev-parse", "--show-object-format"); err == nil &&
				strings.EqualFold(strings.TrimSpace(formatOut), "sha256") {
				nullOID = strings.Repeat("0", 64)
			}
		}
		var indexInfo bytes.Buffer
		for _, delPath := range applied.Deletions {
			fmt.Fprintf(&indexInfo, "0 %s\t%s\x00", nullOID, delPath)
		}
		for _, entry := range applied.Upserts {
			oid, err := runDeltaGitCommand(ctx, targetRoot, entry.Content, "hash-object", "-w", "--stdin")
			if err != nil {
				return fmt.Errorf("git hash-object %q: %w", entry.Path, err)
			}
			fmt.Fprintf(&indexInfo, "%s %s\t%s\x00", entry.GitMode, strings.TrimSpace(oid), entry.Path)
		}
		_, err := runDeltaGitCommand(ctx, targetRoot, indexInfo.Bytes(), "update-index", "-z", "--index-info")
		if err != nil {
			return fmt.Errorf("git update-index: %w", err)
		}
	}
	rel := strings.Trim(strings.TrimSpace(relativeRoot), "/")
	if rel != "" && rel != "." {
		tracked, err := runDeltaGitCommand(ctx, targetRoot, nil, "--literal-pathspecs", "ls-files", "--", rel)
		if err != nil {
			return fmt.Errorf("git ls-files %q: %w", rel, err)
		}
		if strings.TrimSpace(tracked) == "" {
			return fmt.Errorf("verification subpath %q has no tracked files after applying workspace delta", rel)
		}
	}
	return nil
}

func runDeltaGitCommand(ctx context.Context, targetRoot string, stdin []byte, args ...string) (string, error) {
	cmdArgs := make([]string, 0, 8+len(args))
	cmdArgs = append(cmdArgs,
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.fsmonitor=false",
		"-c", "safe.directory="+targetRoot,
		"-C", targetRoot,
	)
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_TERMINAL_PROMPT=0",
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()+stdout.String()))
	}
	return stdout.String(), nil
}
