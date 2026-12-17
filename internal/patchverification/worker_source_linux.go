//go:build linux

package patchverification

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

func PrepareWorkerSource(ctx context.Context, input PreparationInput, root, launcher string) (*PreparationReport, error) {
	if launcher != "/worker" || root != "/workspace" {
		return nil, PreparationFailure(PreparationInputDecode, ErrEvidence)
	}
	return prepareWorkerSourceWithLauncher(ctx, input, root, []string{launcher, "--validation-git"})
}

func prepareWorkerSourceWithLauncher(ctx context.Context, input PreparationInput, root string, launcher []string) (*PreparationReport, error) {
	if err := ValidatePreparationInput(input); err != nil {
		return nil, PreparationFailure(PreparationInputDecode, err)
	}
	if input.TaskUID == "" {
		return nil, PreparationFailure(PreparationInputDecode, ErrEvidence)
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, PreparationFailure(PreparationWorkspace, err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, PreparationFailure(PreparationWorkspace, ErrEvidence)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, PreparationFailure(PreparationWorkspace, err)
	}
	if len(entries) != 0 {
		return nil, PreparationFailure(PreparationWorkspace, ErrEvidence)
	}
	format := sourceSHA1
	if len(input.Manifest.Sources.Original.Commit) == 64 {
		format = sourceSHA256
	}
	git, err := sourceNewGitLauncher(ctx, root, format, launcher)
	if err != nil {
		return nil, PreparationFailure(PreparationGitInit, err)
	}
	if IsFullCheckoutManifest(input.Manifest) {
		git.operationTimeout = 2 * time.Minute
	}
	defer func() { _ = os.RemoveAll(git.repository) }()
	fetchOptions := []string{
		"-c", "protocol.https.allow=always",
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.extraHeader=",
		"-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true",
		"-c", "fetch.unpackLimit=1", "-c", "pack.threads=1",
		"fetch", "--quiet", "--no-tags", "--depth=1",
	}
	if IsFullCheckoutManifest(input.Manifest) {
		args := append(append([]string{}, fetchOptions...), "--no-write-fetch-head", "--no-recurse-submodules",
			"--", input.Manifest.Sources.Repository, input.Manifest.Sources.Original.Commit)
		if _, err := git.run(ctx, nil, 4096, args...); err != nil {
			return nil, PreparationFailure(PreparationGitFetch, err)
		}
		commitBytes, err := git.object(ctx, "commit", input.Manifest.Sources.Original.Commit, sourceMaxManifestBytes)
		if err != nil || applicationObjectDigest("commit", commitBytes, len(input.Manifest.Sources.Original.Commit)) != input.Manifest.Sources.Original.Commit {
			return nil, PreparationFailure(PreparationGitImport, ErrIntegrity)
		}
		line, _, ok := bytes.Cut(commitBytes, []byte{'\n'})
		tree, hasPrefix := strings.CutPrefix(string(line), "tree ")
		if !ok || !hasPrefix || tree != input.Manifest.Sources.Original.Tree {
			return nil, PreparationFailure(PreparationGitImport, ErrIntegrity)
		}
		return prepareFullCheckoutReport(ctx, git, input, root, tree)
	}
	if len(input.Manifest.Sources.Paths) == 0 {
		args := append(append([]string{}, fetchOptions...), "--no-write-fetch-head", "--no-recurse-submodules",
			"--", input.Manifest.Sources.Repository, input.Manifest.Sources.Original.Commit)
		if _, err := git.run(ctx, nil, 4096, args...); err != nil {
			return nil, PreparationFailure(PreparationGitFetch, err)
		}
		tree, err := git.importCommit(ctx, filepath.Join(git.repository, "objects"), input.Manifest.Sources.Original.Commit)
		if err != nil {
			return nil, PreparationFailure(PreparationGitImport, err)
		}
		if tree != input.Manifest.Sources.Original.Tree {
			return nil, PreparationFailure(PreparationGitImport, ErrIntegrity)
		}
		return prepareWorkerArchives(ctx, git, input, tree)
	}
	args := append(append([]string{}, fetchOptions...), "--filter=blob:none", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", input.Manifest.Sources.Repository, input.Manifest.Sources.Original.Commit)
	if _, err := git.run(ctx, nil, 4096, args...); err != nil {
		return nil, PreparationFailure(PreparationGitFetch, err)
	}
	objectsDir := filepath.Join(git.repository, "objects")
	rootTree, scopedEntries, err := git.resolveScopedCommitEntries(ctx, objectsDir, input.Manifest.Sources.Original.Commit, input.Manifest.Sources.Paths)
	if err != nil {
		return nil, PreparationFailure(PreparationGitImport, err)
	}
	if rootTree != input.Manifest.Sources.Original.Tree {
		return nil, PreparationFailure(PreparationGitImport, ErrIntegrity)
	}
	seenBlobs := make(map[string]bool, len(scopedEntries))
	blobArgs := append(append([]string{}, fetchOptions...), "--no-write-fetch-head", "--no-recurse-submodules",
		"--", input.Manifest.Sources.Repository)
	for _, entry := range scopedEntries {
		if !seenBlobs[entry.identity] {
			seenBlobs[entry.identity] = true
			blobArgs = append(blobArgs, entry.identity)
		}
	}
	if _, err := git.run(ctx, nil, 4096, blobArgs...); err != nil {
		return nil, PreparationFailure(PreparationGitFetch, err)
	}
	scopedTree, err := git.importScopedBlobs(ctx, objectsDir, scopedEntries, len(rootTree))
	if err != nil {
		return nil, PreparationFailure(PreparationGitImport, err)
	}
	return prepareWorkerArchives(ctx, git, input, scopedTree)
}

func prepareWorkerArchives(ctx context.Context, git *sourceGit, input PreparationInput, tree string) (*PreparationReport, error) {
	digest, err := PreparationInputDigest(input)
	if err != nil {
		return nil, PreparationFailure(PreparationInputDecode, err)
	}
	report := &PreparationReport{Version: PreparationProtocolVersion, TaskUID: input.TaskUID,
		InputDigest: digest, Manifest: input.Manifest, Provenance: make(map[string][]byte)}
	archiveLimit := MaxPublicSourceArchiveBytes
	original, err := git.archiveLimit(ctx, tree, archiveLimit)
	if err != nil {
		return nil, PreparationFailure(PreparationOriginalArchive, err)
	}
	report.Manifest.Sources.Original.ArchiveDigest = Digest(original)
	report.Provenance[Digest(original)] = original
	for _, file := range input.Manifest.Files {
		report.Provenance[file.Digest] = file.Content
	}
	if input.Manifest.Action == VerifyPatch {
		patchedTree, err := git.applyPatch(ctx, tree, input.Patch, len(original))
		if err != nil {
			return nil, PreparationFailure(PreparationPatchApply, err)
		}
		archive, err := git.archiveLimit(ctx, patchedTree, archiveLimit)
		if err != nil {
			return nil, PreparationFailure(PreparationPatchedArchive, err)
		}
		diff, err := git.run(ctx, nil, MaxPreparationInputBytes, "diff", "--no-ext-diff", "--no-textconv",
			"--binary", "--full-index", "--no-renames", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", tree, patchedTree, "--")
		if err != nil {
			return nil, PreparationFailure(PreparationDiff, err)
		}
		report.Manifest.Sources.Patched = SourceIdentity{Tree: patchedTree, ArchiveDigest: Digest(archive)}
		report.Manifest.Sources.PatchDigest, report.Manifest.Sources.DiffDigest = Digest(input.Patch), Digest(diff)
		report.Provenance[Digest(archive)], report.Provenance[Digest(input.Patch)], report.Provenance[Digest(diff)] = archive, input.Patch, diff
	}
	if err := ValidatePreparationReport(input, *report); err != nil {
		return nil, PreparationFailure(PreparationReportValidate, err)
	}
	return report, nil
}

const fullCheckoutBlobBatchSize = 256

func prepareFullCheckoutReport(ctx context.Context, git *sourceGit, input PreparationInput, root, tree string) (*PreparationReport, error) {
	digest, err := PreparationInputDigest(input)
	if err != nil {
		return nil, PreparationFailure(PreparationInputDecode, err)
	}
	report := &PreparationReport{
		Version: PreparationProtocolVersion, TaskUID: input.TaskUID,
		InputDigest: digest, Manifest: input.Manifest, Provenance: make(map[string][]byte),
	}
	originalMeta, err := fullCheckoutTreeMetadata(ctx, git, tree)
	if err != nil {
		return nil, PreparationFailure(PreparationOriginalArchive, err)
	}
	report.Manifest.Sources.Original.ArchiveDigest = originalMeta.ArchiveDigest
	report.Manifest.ApplicationSourceMetadata = &ApplicationSourceMetadata{
		Version: ApplicationProtocolVersion, Original: originalMeta,
	}
	for _, file := range input.Manifest.Files {
		report.Provenance[file.Digest] = file.Content
	}
	if input.Manifest.Action == VerifyPatch {
		patchedTree, err := applicationApplyPatch(ctx, git, tree, input.Patch)
		if err != nil {
			return nil, PreparationFailure(PreparationPatchApply, err)
		}
		patchedMeta, err := fullCheckoutTreeMetadata(ctx, git, patchedTree)
		if err != nil {
			return nil, PreparationFailure(PreparationPatchedArchive, err)
		}
		diff, err := git.run(ctx, nil, MaxPreparationDeltaBytes, "diff", "--no-ext-diff", "--no-textconv",
			"--binary", "--full-index", "--no-renames", "--no-color", "--src-prefix=a/", "--dst-prefix=b/", tree, patchedTree, "--")
		if err != nil {
			return nil, PreparationFailure(PreparationDiff, err)
		}
		deltaBytes, deltaDigest, err := buildPatchWorkspaceDelta(ctx, git, root, tree, patchedTree)
		if err != nil {
			return nil, PreparationFailure(PreparationPatchValidate, err)
		}
		report.Manifest.Sources.Patched = SourceIdentity{Tree: patchedTree, ArchiveDigest: patchedMeta.ArchiveDigest}
		report.Manifest.Sources.PatchDigest = Digest(input.Patch)
		report.Manifest.Sources.DiffDigest = Digest(diff)
		report.Manifest.Sources.DeltaDigest = deltaDigest
		report.Manifest.ApplicationSourceMetadata.Patched = &patchedMeta
		report.Provenance[Digest(input.Patch)] = input.Patch
		report.Provenance[Digest(diff)] = diff
		report.Provenance[deltaDigest] = deltaBytes
	}
	metadataBytes, err := json.Marshal(report.Manifest.ApplicationSourceMetadata)
	if err != nil {
		return nil, PreparationFailure(PreparationReportValidate, ErrEvidence)
	}
	report.Provenance[Digest(metadataBytes)] = metadataBytes
	if err := ValidatePreparationReport(input, *report); err != nil {
		return nil, PreparationFailure(PreparationReportValidate, err)
	}
	return report, nil
}

func fullCheckoutTreeEntries(ctx context.Context, git *sourceGit, tree string) ([]sourceTreeEntry, error) {
	listing, err := git.run(ctx, nil, applicationTreeListingLimit, "ls-tree", "-r", "-t", "-z", "--full-tree", tree)
	if err != nil {
		return nil, err
	}
	entries, err := applicationTreeEntries(listing)
	if err != nil || applicationVerifyEntries(entries, tree) != nil {
		return nil, ErrIntegrity
	}
	return materializedFullCheckoutEntries(entries), nil
}

func fullCheckoutTreeMetadata(ctx context.Context, git *sourceGit, tree string) (ApplicationArchiveMetadata, error) {
	entries, err := fullCheckoutTreeEntries(ctx, git, tree)
	if err != nil {
		return ApplicationArchiveMetadata{}, err
	}
	hasher := sha256.New()
	output := &applicationArchiveWriter{writer: hasher}
	writer := tar.NewWriter(output)
	metadata := ApplicationArchiveMetadata{Entries: len(entries)}
	symlinkTargets := map[string]string{}
	for start := 0; start < len(entries); {
		end := start
		blobCount := 0
		for end < len(entries) && blobCount < fullCheckoutBlobBatchSize {
			if entries[end].kind == sourceGitBlob {
				blobCount++
			}
			end++
		}
		var blobs map[string][]byte
		if blobCount > 0 {
			blobs, err = applicationBatchBlobs(ctx, git, entries[start:end])
			if err != nil {
				return ApplicationArchiveMetadata{}, err
			}
		}
		for _, entry := range entries[start:end] {
			if err := ctx.Err(); err != nil {
				return ApplicationArchiveMetadata{}, err
			}
			header := &tar.Header{Name: entry.name, Mode: entry.mode, Typeflag: tar.TypeDir, ModTime: time.Unix(0, 0), Format: tar.FormatPAX}
			var content []byte
			if entry.kind == sourceGitBlob {
				rawBlob := blobs[entry.identity]
				if int64(len(rawBlob)) > MaxApplicationSourceContentBytes-metadata.ContentBytes {
					return ApplicationArchiveMetadata{}, ErrLimit
				}
				metadata.ContentBytes += int64(len(rawBlob))
				if entry.gitMode == gitModeSymlink {
					target := string(rawBlob)
					if validErr := validateRelativeSymlinkTarget(entry.name, target); validErr != nil {
						return ApplicationArchiveMetadata{}, validErr
					}
					symlinkTargets[entry.name] = target
					header.Typeflag, header.Mode, header.Linkname = tar.TypeSymlink, 0777, target
				} else {
					content = rawBlob
					header.Size, header.Typeflag = int64(len(content)), tar.TypeReg
				}
			}
			if err := writer.WriteHeader(header); err != nil {
				return ApplicationArchiveMetadata{}, err
			}
			if len(content) > 0 {
				if _, err := writer.Write(content); err != nil {
					return ApplicationArchiveMetadata{}, err
				}
			}
		}
		start = end
	}
	if len(symlinkTargets) > 0 {
		if err := verifyTreeSymlinkEntries(entries, symlinkTargets); err != nil {
			return ApplicationArchiveMetadata{}, err
		}
	}
	if err := writer.Close(); err != nil {
		return ApplicationArchiveMetadata{}, err
	}
	metadata.ArchiveBytes = output.count
	metadata.ArchiveDigest = fmt.Sprintf("sha256:%x", hasher.Sum(nil))
	if !validFullCheckoutArchiveMetadata(metadata) {
		return ApplicationArchiveMetadata{}, ErrLimit
	}
	return metadata, nil
}

type patchDiffEntry struct {
	path    string
	oldMode string
	newMode string
	oldSHA  string
	newSHA  string
	status  string
}

func validPatchEntryMode(mode string) bool {
	return mode == gitModeRegular || mode == gitModeExecutable || mode == gitModeSymlink
}

func parsePatchDiffTree(raw []byte) ([]patchDiffEntry, error) {
	var out []patchDiffEntry
	seen := map[string]bool{}
	for len(raw) > 0 {
		meta, rest, ok := bytes.Cut(raw, []byte{0})
		if !ok || len(meta) == 0 || meta[0] != ':' {
			return nil, ErrEvidence
		}
		filePath, next, ok := bytes.Cut(rest, []byte{0})
		if !ok {
			return nil, ErrEvidence
		}
		raw = next
		fields := strings.Fields(string(meta[1:]))
		name := string(filePath)
		if len(fields) != 5 || !sourceValidPath(name) || seen[name] || strings.EqualFold(path.Base(name), gitmodulesFileName) {
			return nil, ErrEvidence
		}
		seen[name] = true
		entry := patchDiffEntry{
			path: name, oldMode: fields[0], newMode: fields[1],
			oldSHA: fields[2], newSHA: fields[3], status: fields[4],
		}
		switch entry.status {
		case "A":
			if entry.oldMode != "000000" || !validPatchEntryMode(entry.newMode) {
				return nil, ErrEvidence
			}
		case "D":
			if entry.newMode != "000000" || !validPatchEntryMode(entry.oldMode) {
				return nil, ErrEvidence
			}
		case "M":
			if !validPatchEntryMode(entry.oldMode) || !validPatchEntryMode(entry.newMode) {
				return nil, ErrEvidence
			}
		default:
			return nil, ErrEvidence
		}
		out = append(out, entry)
	}
	if len(out) == 0 || len(out) > 1024 {
		return nil, ErrLimit
	}
	return out, nil
}

func buildPatchWorkspaceDelta(ctx context.Context, git *sourceGit, root, tree, patchedTree string) ([]byte, string, error) {
	rawDiff, err := git.run(ctx, nil, MaxPreparationInputBytes, "diff-tree", "-r", "--no-commit-id", "--raw", "-z", tree, patchedTree)
	if err != nil {
		return nil, "", err
	}
	changes, err := parsePatchDiffTree(rawDiff)
	if err != nil {
		return nil, "", err
	}
	baseDir := filepath.Join(root, "delta-base")
	postDir := filepath.Join(root, "delta-post")
	defer func() {
		_ = os.RemoveAll(baseDir)
		_ = os.RemoveAll(postDir)
	}()
	if err := os.Mkdir(baseDir, 0700); err != nil {
		return nil, "", err
	}
	if err := os.Mkdir(postDir, 0700); err != nil {
		return nil, "", err
	}
	writeTreeBlob := func(targetRoot, relPath, mode, sha string) error {
		content, err := git.object(ctx, sourceGitBlob, sha, MaxPreparationDeltaBytes)
		if err != nil {
			return err
		}
		fullPath := filepath.Join(targetRoot, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			return err
		}
		if mode == gitModeSymlink {
			if validErr := validateRelativeSymlinkTarget(relPath, string(content)); validErr != nil {
				return validErr
			}
			return os.Symlink(string(content), fullPath)
		}
		perm := os.FileMode(0644)
		if mode == gitModeExecutable {
			perm = 0755
		}
		return os.WriteFile(fullPath, content, perm)
	}
	for _, change := range changes {
		if change.oldMode != "000000" {
			if err := writeTreeBlob(baseDir, change.path, change.oldMode, change.oldSHA); err != nil {
				return nil, "", err
			}
		}
		if change.newMode != "000000" {
			if err := writeTreeBlob(postDir, change.path, change.newMode, change.newSHA); err != nil {
				return nil, "", err
			}
		}
	}
	baseSnap, err := workspacedelta.CaptureContext(ctx, baseDir, workspacedelta.Options{
		AdditionalReservedNames: []string{gitmodulesFileName, ".gitattributes"},
		Limits:                  workspacedelta.Limits{MaxFileBytes: MaxPreparationDeltaBytes, MaxTotalBytes: MaxPreparationDeltaBytes, MaxArtifactBytes: MaxPreparationDeltaBytes},
	})
	if err != nil {
		return nil, "", err
	}
	deltaResult, err := workspacedelta.BuildWithLimitsContext(ctx, baseSnap, postDir, workspacedelta.IntentWrite, workspacedelta.BuildLimits{
		MaxArtifactBytes: MaxPreparationDeltaBytes,
	})
	if err != nil {
		return nil, "", err
	}
	if deltaResult.Classification != workspacedelta.ClassificationWriteDelta ||
		len(deltaResult.Changes)+len(deltaResult.Deletions) < len(changes) ||
		len(deltaResult.Artifact) == 0 || len(deltaResult.Artifact) > MaxPreparationDeltaBytes {
		return nil, "", ErrEvidence
	}
	if _, err := workspacedelta.ApplyToDirectoryWithResult(baseDir, deltaResult.Artifact, workspacedelta.ApplyOptions{
		ExpectedDigest: deltaResult.ArtifactDigest,
		MaxBytes:       MaxPreparationDeltaBytes,
	}); err != nil {
		return nil, "", err
	}
	return deltaResult.Artifact, deltaResult.ArtifactDigest, nil
}

func PrepareSideCheckout(ctx context.Context, input SideCheckoutInput, delta []byte, workRoot, destDir, launcher string) error {
	if launcher != "/worker" || workRoot != "/workspace" || destDir != "/src" {
		return ErrEvidence
	}
	return prepareSideCheckoutWithLauncher(ctx, input, delta, workRoot, destDir, []string{launcher, "--validation-git"})
}

func prepareSideCheckoutWithLauncher(ctx context.Context, input SideCheckoutInput, delta []byte, workRoot, destDir string, launcher []string) error {
	if err := ValidateSideCheckoutInput(input); err != nil {
		return ErrEvidence
	}
	for _, dir := range []string{workRoot, destDir} {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return ErrEvidence
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 {
			return ErrEvidence
		}
	}
	format := sourceSHA1
	if len(input.OriginalCommit) == 64 {
		format = sourceSHA256
	}
	git, err := sourceNewGitLauncher(ctx, workRoot, format, launcher)
	if err != nil {
		return err
	}
	git.operationTimeout = 2 * time.Minute
	defer func() { _ = os.RemoveAll(git.repository) }()
	if _, err := git.run(ctx, nil, 4096,
		"-c", "protocol.https.allow=always",
		"-c", "http.followRedirects=false", "-c", "http.proxy=", "-c", "http.extraHeader=",
		"-c", "fetch.fsckObjects=true", "-c", "transfer.fsckObjects=true",
		"-c", "fetch.unpackLimit=1", "-c", "pack.threads=1",
		"fetch", "--quiet", "--no-tags", "--depth=1", "--no-write-fetch-head", "--no-recurse-submodules",
		"--", input.Repository, input.OriginalCommit); err != nil {
		return err
	}
	commitBytes, err := git.object(ctx, "commit", input.OriginalCommit, sourceMaxManifestBytes)
	if err != nil || applicationObjectDigest("commit", commitBytes, len(input.OriginalCommit)) != input.OriginalCommit {
		return ErrIntegrity
	}
	line, _, ok := bytes.Cut(commitBytes, []byte{'\n'})
	tree, hasPrefix := strings.CutPrefix(string(line), "tree ")
	if !ok || !hasPrefix || tree != input.OriginalTree {
		return ErrIntegrity
	}
	entries, err := fullCheckoutTreeEntries(ctx, git, tree)
	if err != nil {
		return err
	}
	if err := writeFullCheckoutEntries(ctx, git, entries, destDir); err != nil {
		return err
	}
	if input.Side == Patched {
		if len(delta) == 0 || len(delta) > MaxPreparationDeltaBytes || Digest(delta) != input.ExpectedDeltaDigest {
			return ErrBinding
		}
		if _, err := workspacedelta.ApplyToDirectoryWithResult(destDir, delta, workspacedelta.ApplyOptions{
			ExpectedDigest: input.ExpectedDeltaDigest,
			MaxBytes:       MaxPreparationDeltaBytes,
		}); err != nil {
			return err
		}
	} else if len(delta) != 0 {
		return ErrBinding
	}
	return sealAndVerifySideCheckout(ctx, destDir, input)
}

func writeFullCheckoutEntries(ctx context.Context, git *sourceGit, entries []sourceTreeEntry, destDir string) error {
	for start := 0; start < len(entries); {
		end := start
		blobCount := 0
		for end < len(entries) && blobCount < fullCheckoutBlobBatchSize {
			if entries[end].kind == sourceGitBlob {
				blobCount++
			}
			end++
		}
		var blobs map[string][]byte
		var err error
		if blobCount > 0 {
			blobs, err = applicationBatchBlobs(ctx, git, entries[start:end])
			if err != nil {
				return err
			}
		}
		for _, entry := range entries[start:end] {
			if err := ctx.Err(); err != nil {
				return err
			}
			target := filepath.Join(destDir, filepath.FromSlash(entry.name))
			if entry.kind == sourceGitTree {
				if err := os.MkdirAll(target, 0755); err != nil {
					return err
				}
				continue
			}
			if parent := path.Dir(entry.name); parent != "." {
				if err := os.MkdirAll(filepath.Join(destDir, filepath.FromSlash(parent)), 0755); err != nil {
					return err
				}
			}
			if entry.gitMode == gitModeSymlink {
				linkTarget := string(blobs[entry.identity])
				if validErr := validateRelativeSymlinkTarget(entry.name, linkTarget); validErr != nil {
					return validErr
				}
				if err := os.Symlink(linkTarget, target); err != nil {
					return err
				}
				continue
			}
			perm := os.FileMode(0644)
			if entry.mode == 0755 {
				perm = 0755
			}
			if err := os.WriteFile(target, blobs[entry.identity], perm); err != nil {
				return err
			}
		}
		start = end
	}
	return nil
}

func sealAndVerifySideCheckout(ctx context.Context, destDir string, input SideCheckoutInput) error {
	if err := filepath.WalkDir(destDir, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return ErrIntegrity
		}
		if filename == destDir {
			return nil
		}
		if strings.EqualFold(entry.Name(), ".git") || strings.EqualFold(entry.Name(), gitmodulesFileName) {
			return ErrIntegrity
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return ErrIntegrity
		}
		if entry.IsDir() {
			return os.Chmod(filename, 0755)
		}
		if !info.Mode().IsRegular() {
			return ErrIntegrity
		}
		perm := os.FileMode(0444)
		if info.Mode().Perm()&0111 != 0 {
			perm = 0555
		}
		return os.Chmod(filename, perm)
	}); err != nil {
		return err
	}
	observedMeta, err := computeDirectoryArchiveMetadata(ctx, destDir)
	if err != nil || observedMeta != input.ExpectedMetadata {
		return ErrIntegrity
	}
	return nil
}
