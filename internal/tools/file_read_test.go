/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testDigits = "0123456789"

func resolvedTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("failed to resolve temp dir: %v", err)
	}
	return resolved
}

func TestFileReadTool_Parameters(t *testing.T) {
	tool := NewFileReadTool()
	params := tool.Parameters()
	if params == nil {
		t.Fatal("Parameters() returned nil")
	}

	var schema map[string]any
	if err := json.Unmarshal(params, &schema); err != nil {
		t.Errorf("Parameters() returned invalid JSON: %v", err)
	}

	if schema[jsonSchemaTypeField] != typeObject {
		t.Error("Parameters schema should have type: object")
	}
}

func TestFileReadTool_Execute_ReadFile(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := "Hello, World!"
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `"}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != testContent {
		t.Errorf("Content = %q, want %q", readResult.Content, testContent)
	}
}

func TestFileReadTool_Execute_RelativePath(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := "relative path test"
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "test.txt"}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != testContent {
		t.Errorf("Content = %q, want %q", readResult.Content, testContent)
	}
}

func TestFileReadTool_Execute_FileNotFound(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "nonexistent.txt"}`)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for nonexistent file")
	}
}

func TestFileReadTool_Execute_Directory(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + tmpDir + `"}`)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for directory")
	}
}

func TestFileReadTool_Execute_PathTraversal(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "/etc/passwd"}`)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for path traversal")
	}
}

func TestFileReadTool_Execute_PathTraversalRelative(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "../../../etc/passwd"}`)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for path traversal with ..")
	}
}

func TestFileReadTool_Execute_EmptyPath(t *testing.T) {
	tool := NewFileReadTool()

	args := json.RawMessage(`{"path": ""}`)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for empty path")
	}
}

func TestFileReadTool_Execute_InvalidJSON(t *testing.T) {
	tool := NewFileReadTool()

	args := json.RawMessage(invalidJSONText)
	_, err := tool.Execute(context.Background(), args)
	if err == nil {
		t.Error("Execute() expected error for invalid JSON")
	}
}

func TestFileReadTool_Execute_WithOffset(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := testDigits
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `", "offset": 5}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != "56789" {
		t.Errorf("Content = %q, want %q", readResult.Content, "56789")
	}
}

func TestFileReadTool_Execute_WithLimit(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := testDigits
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `", "limit": 5}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != "01234" {
		t.Errorf("Content = %q, want %q", readResult.Content, "01234")
	}
	if !readResult.Truncated {
		t.Error("Truncated should be true")
	}
}

func TestFileReadTool_Execute_OffsetAndLimit(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := testDigits
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `", "offset": 2, "limit": 4}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != "2345" {
		t.Errorf("Content = %q, want %q", readResult.Content, "2345")
	}
}

func TestFileReadTool_Execute_NextOffsetReadsTheWholeFile(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	want := strings.Repeat("a界é🙂", 20)
	if err := os.WriteFile(filepath.Join(tmpDir, "test.txt"), []byte(want), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := &FileReadTool{workDir: tmpDir, maxFileSize: 1024 * 1024, allowedPaths: []string{tmpDir}}

	for _, limit := range []int64{1, 2, 3, 4, 5, 7, 16} {
		var got strings.Builder
		offset, reads := int64(0), 0
		for {
			args, err := json.Marshal(FileReadArgs{Path: "test.txt", Offset: offset, Limit: limit})
			if err != nil {
				t.Fatal(err)
			}
			output, err := tool.Execute(context.Background(), args)
			if err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			var result FileReadResult
			if err := json.Unmarshal([]byte(output), &result); err != nil {
				t.Fatal(err)
			}
			got.WriteString(result.Content)
			if !result.Truncated {
				break
			}
			if reads++; result.NextOffset <= offset || reads > len(want) {
				t.Fatalf("limit %d: next_offset = %d after offset %d, want progress", limit, result.NextOffset, offset)
			}
			offset = result.NextOffset
		}
		if got.String() != want {
			t.Errorf("limit %d: joined reads = %q, want the file unchanged", limit, got.String())
		}
	}
}

func TestFileReadTool_Execute_LimitExceedsMax(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := "test content"
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  5,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `", "limit": 1000000}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if len(readResult.Content) > 5 {
		t.Errorf("Content length = %d, should be limited to 5", len(readResult.Content))
	}
}

func TestFileReadTool_Execute_RejectsAbsoluteSymlink(t *testing.T) {
	tmpDir := t.TempDir()
	realFile := filepath.Join(tmpDir, "real.txt")
	if err := os.WriteFile(realFile, []byte("real content"), 0o644); err != nil {
		t.Fatal(err)
	}
	symlinkFile := filepath.Join(tmpDir, "absolute-link.txt")
	if err := os.Symlink(realFile, symlinkFile); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	tool := &FileReadTool{workDir: tmpDir, maxFileSize: 1024 * 1024, allowedPaths: []string{tmpDir}}
	args := json.RawMessage(`{"path": "` + symlinkFile + `"}`)
	if _, err := tool.Execute(context.Background(), args); err == nil {
		t.Fatal("Execute() accepted an absolute symlink")
	}
}

func TestFileReadTool_allowedRootForPath(t *testing.T) {
	tool := &FileReadTool{
		allowedPaths: []string{defaultWorkspacePath, tempDirPath},
	}

	tests := []struct {
		path    string
		allowed bool
	}{
		{"/workspace/file.txt", true},
		{"/workspace/subdir/file.txt", true},
		{"/tmp/test.txt", true},
		{"/etc/passwd", false},
		{"/home/user/file.txt", false},
		{"/work", false},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			if _, _, got := tool.allowedRootForPath(tt.path); got != tt.allowed {
				t.Errorf("allowedRootForPath(%q) allowed = %v, want %v", tt.path, got, tt.allowed)
			}
		})
	}
}

func TestNewFileReadTool(t *testing.T) {
	tool := NewFileReadTool()
	if len(tool.allowedPaths) != 2 {
		t.Errorf("allowedPaths length = %d, want 2", len(tool.allowedPaths))
	}
}

func TestNewFileReadTool_WithEnvVar(t *testing.T) {
	originalWorkDir := os.Getenv("ORKA_WORK_DIR")
	os.Setenv("ORKA_WORK_DIR", "/custom/workspace")   //nolint:errcheck
	defer os.Setenv("ORKA_WORK_DIR", originalWorkDir) //nolint:errcheck

	tool := NewFileReadTool()
	if tool.workDir != "/custom/workspace" {
		t.Errorf("workDir = %v, want %v", tool.workDir, "/custom/workspace")
	}
}

func TestFileReadTool_Execute_Size(t *testing.T) {
	tmpDir := resolvedTempDir(t)
	testFile := filepath.Join(tmpDir, "test.txt")
	testContent := "12345"
	if err := os.WriteFile(testFile, []byte(testContent), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `"}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Size != 5 {
		t.Errorf("Size = %d, want 5", readResult.Size)
	}
}

func TestFileReadTool_Execute_LargeFileTruncated(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "large.txt")
	bigContent := make([]byte, 100)
	for i := range bigContent {
		bigContent[i] = 'A'
	}
	if err := os.WriteFile(testFile, bigContent, 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  50,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `"}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if len(readResult.Content) != 50 {
		t.Errorf("Content length = %d, want 50", len(readResult.Content))
	}
	if !readResult.Truncated {
		t.Error("expected Truncated=true for large file")
	}
	if readResult.Size != 100 {
		t.Errorf("Size = %d, want 100", readResult.Size)
	}
}

func TestFileReadTool_Execute_OffsetBeyondEnd(t *testing.T) {
	tmpDir := t.TempDir()
	testFile := filepath.Join(tmpDir, "small.txt")
	if err := os.WriteFile(testFile, []byte(testHelloText), 0644); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + testFile + `", "offset": 1000}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != "" {
		t.Errorf("Content = %q, want empty for offset beyond end", readResult.Content)
	}
}

func TestFileReadTool_Execute_Symlink(t *testing.T) {
	tmpDir := t.TempDir()
	realFile := filepath.Join(tmpDir, "real.txt")
	if err := os.WriteFile(realFile, []byte("real content"), 0644); err != nil {
		t.Fatalf("failed to create file: %v", err)
	}
	symlinkFile := filepath.Join(tmpDir, "link.txt")
	if err := os.Symlink(filepath.Base(realFile), symlinkFile); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	tool := &FileReadTool{
		workDir:      tmpDir,
		maxFileSize:  1024 * 1024,
		allowedPaths: []string{tmpDir},
	}

	args := json.RawMessage(`{"path": "` + symlinkFile + `"}`)
	result, err := tool.Execute(context.Background(), args)
	if err != nil {
		t.Fatalf("Execute() error = %v", err)
	}

	var readResult FileReadResult
	if err := json.Unmarshal([]byte(result), &readResult); err != nil {
		t.Fatalf("failed to unmarshal result: %v", err)
	}

	if readResult.Content != "real content" {
		t.Errorf("Content = %q, want %q", readResult.Content, "real content")
	}
}
