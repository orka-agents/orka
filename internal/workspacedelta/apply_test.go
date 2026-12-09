package workspacedelta

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestApplyToDirectoryAppliesFilesDeletionsAndSymlinks(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "remove.txt"), []byte("bye\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := CaptureContext(ctx, src, Options{})
	if err != nil {
		t.Fatalf("CaptureContext(before): %v", err)
	}

	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("v2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(src, "remove.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "pkg", "fix.go"), []byte("package pkg\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep.txt", filepath.Join(src, "link.txt")); err != nil {
		t.Fatal(err)
	}

	res, err := Build(before, src, IntentWrite)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}

	dst := t.TempDir()
	if err := os.WriteFile(filepath.Join(dst, "keep.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "remove.txt"), []byte("bye\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := ApplyToDirectory(dst, res.Artifact, ApplyOptions{ExpectedDigest: res.ArtifactDigest}); err != nil {
		t.Fatalf("ApplyToDirectory(): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "keep.txt"))
	if err != nil || string(got) != "v2\n" {
		t.Fatalf("keep.txt = %q err=%v, want v2", string(got), err)
	}
	if _, err := os.Stat(filepath.Join(dst, "remove.txt")); !os.IsNotExist(err) {
		t.Fatalf("expected remove.txt to be deleted, stat err=%v", err)
	}
	fixBytes, err := os.ReadFile(filepath.Join(dst, "pkg", "fix.go"))
	if err != nil || string(fixBytes) != "package pkg\n" {
		t.Fatalf("pkg/fix.go = %q err=%v", string(fixBytes), err)
	}
	target, err := os.Readlink(filepath.Join(dst, "link.txt"))
	if err != nil || target != "keep.txt" {
		t.Fatalf("link.txt -> %q err=%v, want keep.txt", target, err)
	}
}

func TestApplyToDirectoryRejectsDigestMismatch(t *testing.T) {
	dst := t.TempDir()
	err := ApplyToDirectory(dst, []byte("not-a-tar"), ApplyOptions{
		ExpectedDigest: "sha256:0000000000000000000000000000000000000000000000000000000000000000",
	})
	if err == nil {
		t.Fatal("expected digest mismatch error")
	}
}

func TestApplyToDirectoryRejectsSymlinkedAncestorAndRelativeRoot(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	before, err := CaptureContext(ctx, src, Options{})
	if err != nil {
		t.Fatalf("CaptureContext(before): %v", err)
	}
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "escape.txt"), []byte("pwned"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := Build(before, src, IntentWrite)
	if err != nil {
		t.Fatalf("Build(): %v", err)
	}

	outside := t.TempDir()
	dst := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dst, "sub")); err != nil {
		t.Fatal(err)
	}

	err = ApplyToDirectory(dst, res.Artifact, ApplyOptions{ExpectedDigest: res.ArtifactDigest})
	if !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("ApplyToDirectory() err = %v, want ErrUnsafeSymlink", err)
	}
	if _, statErr := os.Stat(filepath.Join(outside, "escape.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("expected outside directory to remain untouched, stat err=%v", statErr)
	}

	err = ApplyToDirectory(dst, res.Artifact, ApplyOptions{
		ExpectedDigest: res.ArtifactDigest,
		RelativeRoot:   "sub",
	})
	if !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("ApplyToDirectory(RelativeRoot=sub) err = %v, want ErrUnsafeSymlink", err)
	}
}

func TestApplyToDirectoryRejectsSymlinkChainEscapeAndPrunesEmptyDirs(t *testing.T) {
	ctx := context.Background()
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "empty-after-del"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "empty-after-del", "last.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := CaptureContext(ctx, src, Options{})
	if err != nil {
		t.Fatalf("CaptureContext(before): %v", err)
	}
	if err := os.Remove(filepath.Join(src, "empty-after-del", "last.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(src, "brand-new-empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	resEmpty, err := Build(before, src, IntentWrite)
	if err != nil {
		t.Fatalf("Build(empty): %v", err)
	}
	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dst, "empty-after-del"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "empty-after-del", "last.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ApplyToDirectory(dst, resEmpty.Artifact, ApplyOptions{ExpectedDigest: resEmpty.ArtifactDigest}); err != nil {
		t.Fatalf("ApplyToDirectory(empty): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "brand-new-empty")); !os.IsNotExist(err) {
		t.Fatalf("expected brand-new-empty not to be created, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "empty-after-del")); !os.IsNotExist(err) {
		t.Fatalf("expected empty-after-del to be pruned after deleting last file, stat err=%v", err)
	}

	chainSrc := t.TempDir()
	if err := os.MkdirAll(filepath.Join(chainSrc, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(chainSrc, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	chainBefore, err := CaptureContext(ctx, chainSrc, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b/../../outside.txt", filepath.Join(chainSrc, "escape")); err != nil {
		t.Fatal(err)
	}
	resChain, err := Build(chainBefore, chainSrc, IntentWrite)
	if err != nil {
		t.Fatalf("Build(chain): %v", err)
	}
	chainDst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(chainDst, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(chainDst, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../d", filepath.Join(chainDst, "a", "b")); err != nil {
		t.Fatal(err)
	}
	err = ApplyToDirectory(chainDst, resChain.Artifact, ApplyOptions{ExpectedDigest: resChain.ArtifactDigest})
	if !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("ApplyToDirectory(symlink chain escape) err = %v, want ErrUnsafeSymlink", err)
	}
}

func TestApplyToDirectoryRejectsFileAdditionActivatingSymlinkEscape(t *testing.T) {
	ctx := context.Background()
	activateSrc := t.TempDir()
	activateBefore, err := CaptureContext(ctx, activateSrc, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(activateSrc, "d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(activateSrc, "d", "new.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	resActivate, err := Build(activateBefore, activateSrc, IntentWrite)
	if err != nil {
		t.Fatalf("Build(activate): %v", err)
	}
	activateDst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(activateDst, "a"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../d", filepath.Join(activateDst, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a/b/../../outside.txt", filepath.Join(activateDst, "escape")); err != nil {
		t.Fatal(err)
	}
	err = ApplyToDirectory(activateDst, resActivate.Artifact, ApplyOptions{ExpectedDigest: resActivate.ArtifactDigest})
	if !errors.Is(err, ErrUnsafeSymlink) {
		t.Fatalf("ApplyToDirectory(file addition activating symlink escape) err = %v, want ErrUnsafeSymlink", err)
	}
}
