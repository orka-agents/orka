package patchverification

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const gitmodulesFileName = ".gitmodules"

func StagePodSideInput(ctx context.Context, input PodInput, sourceDirectory, checksDirectory string) error {
	_, source, expectedMeta, err := ValidatePodSideInput(input)
	if err != nil {
		return errors.New("invalid frozen full-checkout pod input")
	}
	if err := validatePodStagingManifest(input.Manifest, sourceDirectory, checksDirectory, false); err != nil {
		return err
	}
	if err := VerifyStagedFullCheckout(ctx, sourceDirectory, source, expectedMeta); err != nil {
		return err
	}
	return stagePodChecks(ctx, input.Manifest, checksDirectory)
}

func VerifyStagedFullCheckout(ctx context.Context, sourceDirectory string, source SourceIdentity, expected ApplicationArchiveMetadata) error {
	info, err := os.Lstat(sourceDirectory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0555 {
		return errors.New("staged full checkout root is not a sealed directory")
	}
	if !checkRootOwnedFileInfo(info) {
		return errors.New("staged full checkout root is not root-owned")
	}
	entries := 0
	var contentBytes int64
	if err := filepath.WalkDir(sourceDirectory, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return errors.New("staged full checkout walk failed")
		}
		if filename == sourceDirectory {
			return nil
		}
		name := entry.Name()
		if name == ".git" || name == gitmodulesFileName || entry.Type()&os.ModeSymlink != 0 {
			return errors.New("staged full checkout contains forbidden git metadata or symlink")
		}
		fileInfo, err := entry.Info()
		if err != nil {
			return errors.New("staged full checkout entry is unavailable")
		}
		if !checkRootOwnedFileInfo(fileInfo) {
			return errors.New("staged full checkout entry is not root-owned")
		}
		entries++
		if entry.IsDir() {
			if fileInfo.Mode().Perm() != 0555 {
				return errors.New("staged full checkout directory is writable")
			}
			return nil
		}
		if !fileInfo.Mode().IsRegular() || (fileInfo.Mode().Perm() != 0444 && fileInfo.Mode().Perm() != 0555) {
			return errors.New("staged full checkout file has invalid mode")
		}
		contentBytes += fileInfo.Size()
		return nil
	}); err != nil {
		return err
	}
	if entries != expected.Entries || contentBytes != expected.ContentBytes {
		return errors.New("staged full checkout inventory does not match frozen metadata")
	}
	tree, err := applicationDirectoryTree(ctx, sourceDirectory, len(source.Tree))
	if err != nil || tree != source.Tree {
		return errors.New("staged full checkout tree does not match frozen git tree")
	}
	return nil
}

func StagePodInput(ctx context.Context, input PodInput, sourceDirectory, checksDirectory string) error {
	if _, err := ValidatePodInput(input); err != nil {
		return errors.New("invalid frozen pod input")
	}
	if err := validatePodStagingManifest(input.Manifest, sourceDirectory, checksDirectory, true); err != nil {
		return err
	}
	if err := stagePodArchive(ctx, input.Archive, sourceDirectory); err != nil {
		return err
	}
	return stagePodChecks(ctx, input.Manifest, checksDirectory)
}

func validatePodStagingManifest(manifest Manifest, sourceDirectory, checksDirectory string, requireEmptySource bool) error {
	content, err := json.Marshal(manifest)
	if err != nil || len(content) > MaxManifestBytes || len(manifest.Files) > MaxFrozenFiles ||
		len(manifest.Environment.Services) > MaxServices {
		return errors.New("frozen pod input exceeds staging limits")
	}
	for _, directory := range []string{sourceDirectory, checksDirectory} {
		if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory || directory == "/" {
			return errors.New("pod staging directory is unavailable")
		}
		resolved, err := filepath.EvalSymlinks(directory)
		if err != nil || resolved != directory {
			return errors.New("pod staging directory cannot be symlinked")
		}
		if directory == checksDirectory || requireEmptySource {
			entries, err := os.ReadDir(directory)
			if err != nil || len(entries) != 0 {
				return errors.New("pod staging directories must be empty")
			}
		}
	}
	if sourcePathsOverlap(sourceDirectory, checksDirectory) {
		return errors.New("pod staging directories must be separate")
	}
	for name, value := range manifest.Environment.Variables {
		switch name {
		case "CGO_ENABLED", "GOEXPERIMENT", "GOMAXPROCS", "TZ", "LANG", "LC_ALL":
		default:
			return errors.New("unsupported frozen pod environment variable")
		}
		if len(value) > 1024 || strings.ContainsRune(value, 0) {
			return errors.New("invalid frozen pod environment variable")
		}
	}
	return nil
}

func stagePodChecks(ctx context.Context, manifest Manifest, checksDirectory string) error {
	for _, file := range manifest.Files {
		if ctx.Err() != nil || !sourceValidPath(file.Path) {
			return errors.New("invalid frozen check path or canceled staging")
		}
		mode := os.FileMode(0444)
		if file.Executable {
			mode = 0555
		}
		if sourceWriteSnapshot(checksDirectory, file.Path, file.Content, mode) != nil {
			return errors.New("frozen checks could not be staged")
		}
	}
	if sourceSealDirectories(checksDirectory) != nil {
		return errors.New("frozen checks could not be sealed")
	}
	files, err := validateWorkerCheckFiles(manifest.Files, checksDirectory)
	commands := manifest
	commands.Checks = slices.Clone(commands.Checks)
	for index := range commands.Checks {
		commands.Checks[index].Command = CheckExecutable(commands.Checks[index])
	}
	if err != nil || validateWorkerCommands(commands, files, checksDirectory) != nil {
		return errors.New("frozen pod commands or files are invalid")
	}
	return nil
}

func stagePodArchive(ctx context.Context, archive []byte, sourceDirectory string) error {
	staged := filepath.Join(sourceDirectory, ".orka-source-"+rand.Text())
	if err := sourceExtractArchive(ctx, archive, staged); err != nil {
		return errors.New("source archive could not be safely staged")
	}
	entries, err := os.ReadDir(staged)
	if err != nil {
		return errors.New("source snapshot inventory could not be read")
	}
	if os.Chmod(staged, 0700) != nil {
		return errors.New("source snapshot promotion permissions could not be set")
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return errors.New("pod staging was canceled")
		}
		destination := filepath.Join(sourceDirectory, entry.Name())
		if _, err := os.Lstat(destination); !os.IsNotExist(err) {
			return errors.New("source snapshot has conflicting paths")
		}
		oldPath := filepath.Join(staged, entry.Name())
		if entry.IsDir() && os.Chmod(oldPath, 0700) != nil {
			return errors.New("source snapshot parent permissions could not be set")
		}
		if os.Rename(oldPath, destination) != nil {
			return errors.New("source snapshot could not be promoted")
		}
	}
	if os.Remove(staged) != nil || sourceSealDirectories(sourceDirectory) != nil {
		return errors.New("source snapshot could not be sealed")
	}
	return nil
}
