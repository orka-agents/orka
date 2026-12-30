/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/workerenv"
)

type FileReadTool struct {
	workDir      string
	maxFileSize  int64
	allowedPaths []string
}

type FileReadArgs struct {
	Path     string `json:"path"`
	Offset   int64  `json:"offset,omitempty"`
	Limit    int64  `json:"limit,omitempty"`
	Encoding string `json:"encoding,omitempty"`
}

type FileReadResult struct {
	Content    string `json:"content"`
	Path       string `json:"path"`
	Size       int64  `json:"size"`
	Truncated  bool   `json:"truncated"`
	NextOffset int64  `json:"next_offset,omitempty"`
}

func NewFileReadTool() *FileReadTool {
	workDir := os.Getenv(workerenv.WorkDir)
	if workDir == "" {
		workDir = defaultWorkspacePath
	}

	return &FileReadTool{
		workDir:     workDir,
		maxFileSize: 1024 * 1024,
		allowedPaths: []string{
			defaultWorkspacePath,
			tempDirPath,
		},
	}
}

func (t *FileReadTool) Name() string {
	return fileReadToolName
}

func (t *FileReadTool) Description() string {
	return "Read the contents of a file from the workspace. Use this to examine code, configuration, or data files."
}

func (t *FileReadTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "Path to the file to read (relative to workspace or absolute)"
			},
			"offset": {
				"type": "integer",
				"description": "Byte offset to start reading from (default: 0). When a result is truncated, continue from its next_offset."
			},
			"limit": {
				"type": "integer",
				"description": "Maximum number of bytes to read (default: 65536)"
			}
		},
		"required": ["path"]
	}`)
}

func (t *FileReadTool) Execute(ctx context.Context, args json.RawMessage) (string, error) {
	_ = ctx
	var readArgs FileReadArgs
	if err := json.Unmarshal(args, &readArgs); err != nil {
		return "", fmt.Errorf("invalid arguments: %w", err)
	}
	if readArgs.Path == "" {
		return "", fmt.Errorf("path is required")
	}
	if readArgs.Offset < 0 {
		return "", fmt.Errorf("offset must be non-negative")
	}

	rootPath, relativePath, ok := t.allowedRootForPath(readArgs.Path)
	if !ok {
		return "", fmt.Errorf("access denied: path outside allowed directories")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return "", fmt.Errorf("access denied: cannot open allowed directory")
	}
	defer func() { _ = root.Close() }()

	file, err := root.Open(relativePath)
	if err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("file not found: %s", readArgs.Path)
		}
		return "", fmt.Errorf("failed to open file: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return "", fmt.Errorf("failed to stat file: %w", err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("path is a directory, not a file")
	}
	if readArgs.Offset > 0 {
		if _, err := file.Seek(readArgs.Offset, io.SeekStart); err != nil {
			return "", fmt.Errorf("failed to seek: %w", err)
		}
	}

	const (
		defaultFileReadBytes = int64(65536)
		maxFileReadBytes     = int64(1024 * 1024)
	)
	limit := defaultFileReadBytes
	if readArgs.Limit > 0 {
		limit = readArgs.Limit
	}
	if limit > maxFileReadBytes {
		limit = maxFileReadBytes
	}
	if t.maxFileSize > 0 && limit > t.maxFileSize {
		limit = t.maxFileSize
	}
	if limit < 0 {
		return "", fmt.Errorf("invalid file read limit")
	}

	content := make([]byte, int(max(limit, utf8.UTFMax)))
	n, err := file.Read(content)
	if err != nil && err != io.EOF {
		return "", fmt.Errorf("failed to read file: %w", err)
	}
	_, firstRune := utf8.DecodeRune(content[:n])
	kept := min(n, max(int(limit), firstRune))

	remaining := max(info.Size()-readArgs.Offset, 0)
	result := FileReadResult{
		Content:   string(content[:kept]),
		Path:      readArgs.Path,
		Size:      info.Size(),
		Truncated: int64(kept) < remaining,
	}
	if result.Truncated {
		if whole := trimPartialRune(result.Content); whole != "" {
			result.Content = whole
		}
		result.NextOffset = readArgs.Offset + int64(len(result.Content))
	}
	output, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return "", err
	}
	return string(output), nil
}

func (t *FileReadTool) allowedRootForPath(requested string) (string, string, bool) {
	candidate := requested
	if !filepath.IsAbs(candidate) {
		candidate = filepath.Join(t.workDir, candidate)
	}
	candidate, err := filepath.Abs(filepath.Clean(candidate))
	if err != nil {
		return "", "", false
	}
	for _, allowedPath := range t.allowedPaths {
		allowed, err := filepath.Abs(filepath.Clean(allowedPath))
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(allowed, candidate)
		if err != nil || filepath.IsAbs(relative) || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		return allowed, relative, true
	}
	return "", "", false
}

var _ Tool = (*FileReadTool)(nil)
