package publisher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

func TestDeltaRejectionStageNamesEachValidationStage(t *testing.T) {
	baseline := map[string]treeEntry{
		"dir":           {kind: workspacedelta.EntryDirectory, mode: "040000"},
		"dir/child.txt": {kind: workspacedelta.EntryFile, mode: "100644"},
		"present.txt":   {kind: workspacedelta.EntryFile, mode: "100644"},
	}
	baselineCase := func(changes []workspacedelta.Change, deletions []workspacedelta.Deletion) func() error {
		return func() error {
			return validateDeltaAgainstBaseline(parsedDelta{manifest: workspacedelta.Manifest{Entries: changes}, deletions: deletions}, baseline)
		}
	}
	file := workspacedelta.EntryFile
	cases := []struct {
		stage DeltaRejectionStage
		run   func() error
	}{
		{DeltaRejectionArtifactLimit, func() error {
			_, err := parseDeltaArtifact([]byte("secret/dir/payload"), "sha256:0", 4)
			return err
		}},
		{DeltaRejectionArtifactDigest, func() error {
			_, err := parseDeltaArtifact([]byte("payload"), digestBytes([]byte("other")), 1024)
			return err
		}},
		{DeltaRejectionArtifactFormat, func() error {
			artifact := []byte("not a tar archive at all")
			_, err := parseDeltaArtifact(artifact, digestBytes(artifact), 1024)
			return err
		}},
		{DeltaRejectionRelativeRoot, func() error {
			_, err := parsedDelta{}.withRelativeRoot("secret/../dir")
			return err
		}},
		{DeltaRejectionPathNotCanonical, func() error { return validateWorkspacePath("secret/../dir") }},
		{DeltaRejectionGitMetadataPath, func() error { return validateWorkspacePath("secret/.git/config") }},
		{DeltaRejectionManifestOrder, func() error {
			return validateSortedDelta([]workspacedelta.Change{{Path: "b"}, {Path: "a"}}, nil, nil)
		}},
		{DeltaRejectionEntryMetadata, func() error {
			delta := parsedDelta{manifest: workspacedelta.Manifest{Entries: []workspacedelta.Change{{Path: "secret.txt", Kind: file, Operation: workspacedelta.ChangeAdded}}}}
			return delta.validateCrossReferences()
		}},
		{DeltaRejectionSymlinkTarget, func() error { return validateSymlinkTarget("secret/link", "../../outside") }},
		{DeltaRejectionBaselineDeletion, baselineCase(nil, []workspacedelta.Deletion{{Path: "secret/absent.txt", Kind: file}})},
		{DeltaRejectionBaselineAddition, baselineCase([]workspacedelta.Change{{Path: "present.txt", Kind: file, Operation: workspacedelta.ChangeAdded}}, nil)},
		{DeltaRejectionBaselineModification, baselineCase([]workspacedelta.Change{{Path: "secret/absent.txt", Kind: file, Operation: workspacedelta.ChangeModified}}, nil)},
		{DeltaRejectionBaselineReplacement, baselineCase([]workspacedelta.Change{{Path: "present.txt", Kind: file, Operation: workspacedelta.ChangeReplaced}}, nil)},
		{DeltaRejectionDirectoryDeletion, baselineCase(nil, []workspacedelta.Deletion{{Path: "dir", Kind: workspacedelta.EntryDirectory}})},
	}
	seen := make(map[DeltaRejectionStage]bool)
	for _, testCase := range cases {
		t.Run(string(testCase.stage), func(t *testing.T) {
			err := testCase.run()
			if !errors.Is(err, ErrUnsafeDelta) {
				t.Fatalf("error = %v, want ErrUnsafeDelta", err)
			}
			if got := DeltaRejectionStageOf(err); got != testCase.stage {
				t.Fatalf("DeltaRejectionStageOf = %q, want %q (error %v)", got, testCase.stage, err)
			}
		})
		seen[testCase.stage] = true
	}
	for _, stage := range DeltaRejectionStages() {
		if stage == DeltaRejectionBaselineTree || stage == DeltaRejectionNoTreeChange {
			continue
		}
		if !seen[stage] {
			t.Errorf("stage %q has no validation case", stage)
		}
	}
}

func TestDeltaRejectionStagesAreClosedAndPathFree(t *testing.T) {
	stages := DeltaRejectionStages()
	unique := make(map[DeltaRejectionStage]bool, len(stages))
	for _, stage := range stages {
		if unique[stage] {
			t.Fatalf("duplicate stage %q", stage)
		}
		unique[stage] = true
		if parsed, ok := ParseDeltaRejectionStage(string(stage)); !ok || parsed != stage {
			t.Fatalf("ParseDeltaRejectionStage(%q) = %q, %v", stage, parsed, ok)
		}
		if strings.ContainsAny(string(stage), "/.\\ \"") {
			t.Fatalf("stage %q is not a bare name", stage)
		}
	}
	for _, value := range []string{"", "baselineaddition", "BaselineAddition ", "secret/dir/file.go"} {
		if _, ok := ParseDeltaRejectionStage(value); ok {
			t.Fatalf("ParseDeltaRejectionStage(%q) accepted an unknown stage", value)
		}
	}
	unstaged := operationError(ErrUnsafeDelta, "validate", "secret/dir/file.go", nil)
	if got := DeltaRejectionStageOf(unstaged); got != "" {
		t.Fatalf("unstaged rejection stage = %q, want empty", got)
	}
	foreign := rejectDelta(ErrInvalidRequest, DeltaRejectionBaselineAddition, "validate", "", nil)
	if got := DeltaRejectionStageOf(foreign); got != "" {
		t.Fatalf("non-delta error stage = %q, want empty", got)
	}
}

func TestPrepareReportsBaselineAdditionAndNoTreeChangeStages(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	publisher := newTestPublisher(t)

	workspace := filepath.Join(t.TempDir(), "workspace")
	copyTreeWithoutGit(t, fixture.seed, workspace)
	if err := os.Remove(filepath.Join(workspace, "keep.txt")); err != nil {
		t.Fatal(err)
	}
	baseline, err := workspacedelta.Capture(workspace, workspacedelta.Options{})
	if err != nil {
		t.Fatalf("Capture baseline: %v", err)
	}
	mustWriteFile(t, filepath.Join(workspace, "keep.txt"), "restored\n", 0o644)
	addition, err := workspacedelta.BuildWithLimits(baseline, workspace, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatalf("Build addition delta: %v", err)
	}
	request := fixture.prepareRequest("publication-stage-addition", "prepare-stage-addition", RemoteRef{Absent: true})
	request.DeltaArtifact, request.DeltaArtifactDigest = addition.Artifact, addition.ArtifactDigest
	_, err = publisher.Prepare(context.Background(), request)
	if !errors.Is(err, ErrUnsafeDelta) || DeltaRejectionStageOf(err) != DeltaRejectionBaselineAddition {
		t.Fatalf("Prepare addition error = %v (stage %q), want %q", err, DeltaRejectionStageOf(err), DeltaRejectionBaselineAddition)
	}

	emptyRoot := filepath.Join(t.TempDir(), "workspace")
	copyTreeWithoutGit(t, fixture.seed, emptyRoot)
	emptyBaseline, err := workspacedelta.Capture(emptyRoot, workspacedelta.Options{})
	if err != nil {
		t.Fatalf("Capture baseline: %v", err)
	}
	mustMkdir(t, filepath.Join(emptyRoot, "empty"))
	emptyDelta, err := workspacedelta.BuildWithLimits(emptyBaseline, emptyRoot, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatalf("Build empty-directory delta: %v", err)
	}
	request = fixture.prepareRequest("publication-stage-empty", "prepare-stage-empty", RemoteRef{Absent: true})
	request.DeltaArtifact, request.DeltaArtifactDigest = emptyDelta.Artifact, emptyDelta.ArtifactDigest
	_, err = publisher.Prepare(context.Background(), request)
	if !errors.Is(err, ErrUnsupportedDelta) || DeltaRejectionStageOf(err) != DeltaRejectionNoTreeChange {
		t.Fatalf("Prepare empty-directory error = %v (stage %q), want %q", err, DeltaRejectionStageOf(err), DeltaRejectionNoTreeChange)
	}
}

func TestPrepareReportsBaselineTreeStage(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	publisher := newTestPublisher(t)
	runTestGit(t, fixture.seed, fixedCommitEnvironment(), "update-index", "--add", "--cacheinfo", "160000,"+fixture.baselineOID+",secret-submodule")
	runTestGit(t, fixture.seed, fixedCommitEnvironment(), "commit", "-m", "submodule")
	submoduleOID := strings.TrimSpace(runTestGit(t, fixture.seed, nil, "rev-parse", "HEAD"))
	runTestGit(t, fixture.seed, nil, "push", "--", fileURLPath(t, fixture.source.URL), "main:main")

	request := fixture.prepareRequest("publication-stage-tree", "prepare-stage-tree", RemoteRef{Absent: true})
	request.BaselineOID = submoduleOID
	_, err := publisher.Prepare(context.Background(), request)
	if !errors.Is(err, ErrUnsafeDelta) || DeltaRejectionStageOf(err) != DeltaRejectionBaselineTree {
		t.Fatalf("Prepare submodule baseline error = %v (stage %q), want %q", err, DeltaRejectionStageOf(err), DeltaRejectionBaselineTree)
	}
}

func TestPrepareReportsRelativeRootStageForRootedPaths(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	publisher := newTestPublisher(t)

	workspace := filepath.Join(t.TempDir(), "workspace")
	copyTreeWithoutGit(t, fixture.seed, workspace)
	baseline, err := workspacedelta.Capture(workspace, workspacedelta.Options{})
	if err != nil {
		t.Fatalf("Capture baseline: %v", err)
	}
	components := make([]string, 0, 16)
	for range 16 {
		components = append(components, strings.Repeat("d", 200))
	}
	deep := filepath.Join(append([]string{workspace}, components...)...)
	mustMkdir(t, deep)
	mustWriteFile(t, filepath.Join(deep, "secret.txt"), "added\n", 0o644)
	delta, err := workspacedelta.BuildWithLimits(baseline, workspace, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatalf("Build deep delta: %v", err)
	}

	request := fixture.prepareRequest("publication-stage-root", "prepare-stage-root", RemoteRef{Absent: true})
	request.DeltaArtifact, request.DeltaArtifactDigest = delta.Artifact, delta.ArtifactDigest
	request.RelativeRoot = strings.Repeat("r", 900)
	_, err = publisher.Prepare(context.Background(), request)
	if !errors.Is(err, ErrUnsafeDelta) || DeltaRejectionStageOf(err) != DeltaRejectionRelativeRoot {
		t.Fatalf("Prepare rooted path error = %v (stage %q), want %q", err, DeltaRejectionStageOf(err), DeltaRejectionRelativeRoot)
	}

	for name, root := range map[string]string{"oversized": strings.Repeat("r", maxRelativeRootBytes+1), "noncanonical": "secret/../dir"} {
		request := fixture.prepareRequest("publication-stage-root-"+name, "prepare-stage-root-"+name, RemoteRef{Absent: true})
		request.DeltaArtifact, request.DeltaArtifactDigest = delta.Artifact, delta.ArtifactDigest
		request.RelativeRoot = root
		_, err := publisher.Prepare(context.Background(), request)
		if !errors.Is(err, ErrInvalidRequest) || DeltaRejectionStageOf(err) != "" {
			t.Fatalf("Prepare %s root error = %v (stage %q), want an unstaged invalid request", name, err, DeltaRejectionStageOf(err))
		}
	}
}
