package workspacedelta

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBaseMergeDeltaUsesHeadAndTracksAgentEdits(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "*.ignored\n")
	write("conflict", "head")
	write("deleted", "head")
	baseline, err := Capture(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	write("extra.ignored", "base")
	if err := baseline.CaptureMerge(ctx, root, nil); err == nil {
		t.Fatal("ignored merge input accepted")
	}
	if err := os.Remove(filepath.Join(root, "extra.ignored")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "deleted")); err != nil {
		t.Fatal(err)
	}
	write("conflict", "markers")
	write("clean", "base")
	write("override", "base")
	if err := baseline.CaptureMerge(ctx, root, []string{"conflict"}); err != nil {
		t.Fatal(err)
	}
	write("conflict", "head")
	write("override", "new")
	write("agent", "new")
	result, err := BuildWithLimits(baseline, root, IntentWrite, BuildLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Changes) != 3 || len(result.Deletions) != 1 || result.Deletions[0].Path != "deleted" || !slices.Equal(result.MergeEdits, []string{"agent", "conflict", "override"}) {
		t.Fatalf("changes=%v deletions=%v merge edits=%v", result.Changes, result.Deletions, result.MergeEdits)
	}
}

func TestBaseMergeCanRecordAnUnchangedTree(t *testing.T) {
	root := t.TempDir()
	baseline, err := Capture(root, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := baseline.CaptureMerge(context.Background(), root, nil); err != nil {
		t.Fatal(err)
	}
	result, err := BuildWithLimits(baseline, root, IntentWrite, BuildLimits{})
	if err != nil || result.Classification != ClassificationWriteDelta || len(result.Artifact) == 0 {
		t.Fatalf("merge without content changes: %v, %s", err, result.Classification)
	}
}

func TestBaseMergeEditsExcludeDirectories(t *testing.T) {
	head := t.TempDir()
	add := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(head, "src", dir), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(head, "src", dir, "a.go"), []byte("package a\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	remove := func(dir string) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(head, "src", dir)); err != nil {
			t.Fatal(err)
		}
	}
	add("restored")
	base, err := Capture(head, Options{})
	if err != nil {
		t.Fatal(err)
	}
	remove("restored")
	add("deleted")
	if err := base.CaptureMerge(t.Context(), head, nil); err != nil {
		t.Fatal(err)
	}
	remove("deleted")
	add("restored")
	delta, err := BuildWithLimits(base, head, IntentWrite, BuildLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(delta.MergeEdits, []string{"src/deleted/a.go", "src/restored/a.go"}) {
		t.Fatalf("Git paths: %v", delta.MergeEdits)
	}
}
