package workspacedelta

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

const (
	applyMaxDeltaEntries = 100_000
	applyMaxPathBytes    = 4096
)

type ApplyOptions struct {
	ExpectedDigest string
	RelativeRoot   string
	MaxBytes       int64
}

type AppliedIndexEntry struct {
	Path    string
	GitMode string
	Content []byte
}

type ApplyResult struct {
	Deletions []string
	Upserts   []AppliedIndexEntry
}

func ApplyToDirectory(targetRoot string, artifact []byte, opts ApplyOptions) error {
	_, err := ApplyToDirectoryWithResult(targetRoot, artifact, opts)
	return err
}

func ApplyToDirectoryWithResult(targetRoot string, artifact []byte, opts ApplyOptions) (ApplyResult, error) {
	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxArtifactBytes
	}
	if int64(len(artifact)) > maxBytes {
		return ApplyResult{}, fmt.Errorf("%w: workspace delta exceeds %d bytes", ErrLimitExceeded, maxBytes)
	}
	expectedDigest := strings.TrimSpace(opts.ExpectedDigest)
	if expectedDigest == "" || !strings.HasPrefix(expectedDigest, DigestPrefix) {
		return ApplyResult{}, fmt.Errorf("%w: expected workspace delta digest is required", ErrInvalidBaseline)
	}
	if digestBytes(artifact) != expectedDigest {
		return ApplyResult{}, fmt.Errorf("%w: workspace delta digest mismatch", ErrInvalidBaseline)
	}

	applyRoot, err := openApplyRoot(targetRoot, opts.RelativeRoot)
	if err != nil {
		return ApplyResult{}, err
	}
	defer func() { _ = applyRoot.Close() }()

	parsed, err := parseDeltaArchive(artifact, maxBytes)
	if err != nil {
		return ApplyResult{}, err
	}

	relPrefix := strings.Trim(strings.TrimSpace(opts.RelativeRoot), "/")
	if relPrefix == "." {
		relPrefix = ""
	}
	repoPath := func(p string) string {
		if relPrefix == "" {
			return p
		}
		return relPrefix + "/" + p
	}

	result := ApplyResult{}
	for _, deletion := range parsed.deletions {
		if deletion.Kind == EntryDirectory {
			continue
		}
		if err := applyDeletion(applyRoot, deletion.Path); err != nil {
			return ApplyResult{}, err
		}
		result.Deletions = append(result.Deletions, repoPath(deletion.Path))
	}

	hasSymlinkChange := false
	for _, change := range parsed.manifest.Entries {
		if change.Kind == EntrySymlink {
			hasSymlinkChange = true
		}
		if err := applyEntry(applyRoot, change, parsed.files); err != nil {
			return ApplyResult{}, err
		}
		switch change.Kind {
		case EntryFile:
			gitMode := "100644"
			if change.Mode&0o111 != 0 {
				gitMode = "100755"
			}
			result.Upserts = append(result.Upserts, AppliedIndexEntry{
				Path:    repoPath(change.Path),
				GitMode: gitMode,
				Content: parsed.files[change.Path],
			})
		case EntrySymlink:
			result.Upserts = append(result.Upserts, AppliedIndexEntry{
				Path:    repoPath(change.Path),
				GitMode: "120000",
				Content: []byte(change.Target),
			})
		}
	}
	if hasSymlinkChange {
		if err := verifyAllSymlinksInsideRoot(applyRoot); err != nil {
			return ApplyResult{}, err
		}
	}
	return result, nil
}

func verifyAllSymlinksInsideRoot(root *os.Root) error {
	return fs.WalkDir(root.FS(), ".", func(relPath string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		name := d.Name()
		if strings.EqualFold(name, ".git") || strings.EqualFold(name, ".gitmodules") || isMandatoryReservedName(name) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return verifySymlinkResolvesInsideRoot(root, relPath)
		}
		return nil
	})
}

func isMandatoryReservedName(name string) bool {
	for _, reserved := range mandatoryReservedNames {
		if strings.EqualFold(name, reserved) {
			return true
		}
	}
	return false
}

func applyDeletion(root *os.Root, relPath string) error {
	if err := validateApplyPath(relPath); err != nil {
		return err
	}
	if err := ensureNoSymlinkAncestors(root, relPath); err != nil {
		return err
	}
	if err := root.RemoveAll(relPath); err != nil {
		return fmt.Errorf("apply deletion %q: %w", relPath, err)
	}
	pruneEmptyParentDirs(root, path.Dir(relPath))
	return nil
}

func pruneEmptyParentDirs(root *os.Root, dir string) {
	for dir != "" && dir != "." {
		info, err := root.Lstat(dir)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return
		}
		if err := root.Remove(dir); err != nil {
			return
		}
		dir = path.Dir(dir)
	}
}

func applyEntry(root *os.Root, change Change, files map[string][]byte) error {
	if err := validateApplyPath(change.Path); err != nil {
		return err
	}
	if err := ensureNoSymlinkAncestors(root, change.Path); err != nil {
		return err
	}
	switch change.Kind {
	case EntryDirectory:
		return nil
	case EntryFile:
		data, ok := files[change.Path]
		if !ok || int64(len(data)) != change.Size || digestBytes(data) != change.Digest {
			return fmt.Errorf("%w: file payload mismatch for %q", ErrInvalidBaseline, change.Path)
		}
		mode := os.FileMode(0o644)
		if change.Mode == 0o755 {
			mode = 0o755
		}
		if parent := path.Dir(change.Path); parent != "." {
			if err := ensureDirectoryPath(root, parent); err != nil {
				return fmt.Errorf("create parent directory for %q: %w", change.Path, err)
			}
		}
		if err := root.RemoveAll(change.Path); err != nil {
			return fmt.Errorf("replace path %q: %w", change.Path, err)
		}
		if err := root.WriteFile(change.Path, data, mode); err != nil {
			return fmt.Errorf("write file %q: %w", change.Path, err)
		}
	case EntrySymlink:
		if err := validateApplySymlinkTarget(change.Path, change.Target); err != nil {
			return err
		}
		if parent := path.Dir(change.Path); parent != "." {
			if err := ensureDirectoryPath(root, parent); err != nil {
				return fmt.Errorf("create symlink parent for %q: %w", change.Path, err)
			}
		}
		if err := root.RemoveAll(change.Path); err != nil {
			return fmt.Errorf("replace symlink %q: %w", change.Path, err)
		}
		if err := root.Symlink(change.Target, change.Path); err != nil {
			return fmt.Errorf("create symlink %q: %w", change.Path, err)
		}
	default:
		return fmt.Errorf("%w: unsupported delta entry kind %q", ErrInvalidBaseline, change.Kind)
	}
	return nil
}

type parsedArchive struct {
	manifest  Manifest
	deletions []Deletion
	symlinks  []Symlink
	files     map[string][]byte
}

func parseDeltaArchive(artifact []byte, maxBytes int64) (parsedArchive, error) {
	entries, err := readDeltaTarEntries(artifact, maxBytes)
	if err != nil {
		return parsedArchive{}, err
	}
	manifest, deletions, symlinks, err := decodeDeltaManifests(entries)
	if err != nil {
		return parsedArchive{}, err
	}
	files, err := extractDeltaFilePayloads(entries)
	if err != nil {
		return parsedArchive{}, err
	}
	return parsedArchive{
		manifest:  manifest,
		deletions: deletions.Deletions,
		symlinks:  symlinks.Symlinks,
		files:     files,
	}, nil
}

func readDeltaTarEntries(artifact []byte, maxBytes int64) (map[string][]byte, error) {
	reader := tar.NewReader(bytes.NewReader(artifact))
	entries := make(map[string][]byte)
	var totalBytes int64
	for count := 0; ; count++ {
		if count > applyMaxDeltaEntries {
			return nil, fmt.Errorf("%w: workspace delta has too many tar entries", ErrLimitExceeded)
		}
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read workspace delta tar: %w", err)
		}
		if header.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("%w: workspace delta entry %q is not a regular file", ErrInvalidBaseline, header.Name)
		}
		remaining := maxBytes - totalBytes
		if header.Size < 0 || header.Size > remaining {
			return nil, fmt.Errorf("%w: workspace delta entry %q exceeds size limit", ErrLimitExceeded, header.Name)
		}
		if _, dup := entries[header.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate tar entry %q", ErrInvalidBaseline, header.Name)
		}
		data, err := io.ReadAll(io.LimitReader(reader, remaining+1))
		if err != nil {
			return nil, fmt.Errorf("read workspace delta entry %q: %w", header.Name, err)
		}
		if int64(len(data)) != header.Size || int64(len(data)) > remaining {
			return nil, fmt.Errorf("%w: workspace delta entry %q size mismatch", ErrInvalidBaseline, header.Name)
		}
		totalBytes += int64(len(data))
		entries[header.Name] = data
	}
	return entries, nil
}

func decodeDeltaManifests(entries map[string][]byte) (Manifest, deletionDocument, symlinkDocument, error) {
	manifestBytes, ok := entries[manifestArchivePath]
	if !ok {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: workspace delta manifest is missing", ErrInvalidBaseline)
	}
	deletionBytes, ok := entries[deletionsArchivePath]
	if !ok {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: workspace delta deletions manifest is missing", ErrInvalidBaseline)
	}
	symlinkBytes, ok := entries[symlinksArchivePath]
	if !ok {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: workspace delta symlinks manifest is missing", ErrInvalidBaseline)
	}

	var manifest Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("decode workspace delta manifest: %w", err)
	}
	var deletions deletionDocument
	if err := json.Unmarshal(deletionBytes, &deletions); err != nil {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("decode workspace delta deletions: %w", err)
	}
	var symlinks symlinkDocument
	if err := json.Unmarshal(symlinkBytes, &symlinks); err != nil {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("decode workspace delta symlinks: %w", err)
	}
	if manifest.Schema != ManifestSchema || deletions.Schema != ManifestSchema || symlinks.Schema != ManifestSchema {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: unsupported workspace delta schema", ErrInvalidBaseline)
	}
	if manifest.DeletionsDigest != digestBytes(deletionBytes) || manifest.SymlinksDigest != digestBytes(symlinkBytes) {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: nested workspace delta manifest digest mismatch", ErrInvalidBaseline)
	}
	if !sort.SliceIsSorted(manifest.Entries, func(i, j int) bool { return manifest.Entries[i].Path < manifest.Entries[j].Path }) ||
		!sort.SliceIsSorted(deletions.Deletions, func(i, j int) bool { return deletions.Deletions[i].Path < deletions.Deletions[j].Path }) ||
		!sort.SliceIsSorted(symlinks.Symlinks, func(i, j int) bool { return symlinks.Symlinks[i].Path < symlinks.Symlinks[j].Path }) {
		return Manifest{}, deletionDocument{}, symlinkDocument{}, fmt.Errorf("%w: workspace delta manifest arrays must be path-sorted", ErrInvalidBaseline)
	}
	return manifest, deletions, symlinks, nil
}

func extractDeltaFilePayloads(entries map[string][]byte) (map[string][]byte, error) {
	files := make(map[string][]byte)
	for name, data := range entries {
		if name == manifestArchivePath || name == deletionsArchivePath || name == symlinksArchivePath {
			continue
		}
		if !strings.HasPrefix(name, fileArchivePrefix) {
			return nil, fmt.Errorf("%w: unexpected tar entry %q", ErrInvalidBaseline, name)
		}
		rel := strings.TrimPrefix(name, fileArchivePrefix)
		if err := validateApplyPath(rel); err != nil {
			return nil, err
		}
		files[rel] = data
	}
	return files, nil
}

func openApplyRoot(targetRoot, relativeRoot string) (*os.Root, error) {
	absRoot, err := filepath.Abs(strings.TrimSpace(targetRoot))
	if err != nil {
		return nil, fmt.Errorf("resolve apply root: %w", err)
	}
	baseRoot, err := os.OpenRoot(absRoot)
	if err != nil {
		return nil, fmt.Errorf("open apply root: %w", err)
	}
	rel := strings.Trim(strings.TrimSpace(relativeRoot), "/")
	if rel == "" || rel == "." {
		return baseRoot, nil
	}
	if err := validateApplyPath(rel); err != nil {
		_ = baseRoot.Close()
		return nil, err
	}
	if err := ensureNoSymlinkComponents(baseRoot, rel); err != nil {
		_ = baseRoot.Close()
		return nil, err
	}
	subRoot, err := baseRoot.OpenRoot(rel)
	_ = baseRoot.Close()
	if err != nil {
		return nil, pathError("apply", rel, ErrUnsafeSymlink)
	}
	return subRoot, nil
}

func ensureNoSymlinkAncestors(root *os.Root, relPath string) error {
	parent := path.Dir(relPath)
	if parent == "." || parent == "" {
		return nil
	}
	return ensureNoSymlinkComponents(root, parent)
}

func ensureNoSymlinkComponents(root *os.Root, relPath string) error {
	parts := strings.Split(relPath, "/")
	current := ""
	for _, part := range parts {
		if current == "" {
			current = part
		} else {
			current = current + "/" + part
		}
		info, err := root.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("stat path %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return pathError("apply", current, ErrUnsafeSymlink)
		}
		if !info.IsDir() {
			return pathError("apply", current, ErrInvalidBaseline)
		}
	}
	return nil
}

func ensureDirectoryPath(root *os.Root, relPath string) error {
	parts := strings.Split(relPath, "/")
	current := ""
	for _, part := range parts {
		if current == "" {
			current = part
		} else {
			current = current + "/" + part
		}
		info, err := root.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return pathError("apply", current, ErrUnsafeSymlink)
			}
			if !info.IsDir() {
				return pathError("apply", current, ErrInvalidBaseline)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat directory %q: %w", current, err)
		}
		if err := root.Mkdir(current, 0o755); err != nil {
			return fmt.Errorf("create directory %q: %w", current, err)
		}
	}
	return nil
}

func validateApplyPath(value string) error {
	if err := validateArchivePath(value, applyMaxPathBytes); err != nil {
		return err
	}
	for component := range strings.SplitSeq(value, "/") {
		if strings.EqualFold(component, ".git") || strings.EqualFold(component, ".gitmodules") {
			return pathError("apply", value, ErrExcludedPathModified)
		}
		for _, reserved := range mandatoryReservedNames {
			if strings.EqualFold(component, reserved) {
				return pathError("apply", value, ErrReservedPath)
			}
		}
	}
	return nil
}

func validateApplySymlinkTarget(linkPath, target string) error {
	if target == "" || path.IsAbs(target) || filepath.IsAbs(target) || strings.Contains(target, "\\") || hasControl(target) {
		return pathError("apply symlink", linkPath, ErrUnsafeSymlink)
	}
	resolved := path.Clean(path.Join(path.Dir(linkPath), target))
	if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") {
		return pathError("apply symlink", linkPath, ErrUnsafeSymlink)
	}
	return validateApplyPath(resolved)
}

func verifySymlinkResolvesInsideRoot(root *os.Root, linkPath string) error {
	resolved, err := resolvePathInsideRoot(root, linkPath, 0)
	if err != nil {
		return err
	}
	return validateApplyPath(resolved)
}

func resolvePathInsideRoot(root *os.Root, relPath string, depth int) (string, error) {
	if depth > 40 {
		return "", pathError("apply symlink", relPath, ErrUnsafeSymlink)
	}
	var resolved []string
	parts := strings.Split(relPath, "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(resolved) == 0 {
				return "", pathError("apply symlink", relPath, ErrUnsafeSymlink)
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, part)
		current := strings.Join(resolved, "/")
		info, err := root.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", pathError("apply symlink", current, ErrUnsafeSymlink)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := root.Readlink(current)
		if err != nil || target == "" || path.IsAbs(target) || filepath.IsAbs(target) || strings.Contains(target, "\\") || hasControl(target) {
			return "", pathError("apply symlink", current, ErrUnsafeSymlink)
		}
		parentParts := resolved[:len(resolved)-1]
		remaining := make([]string, 0, len(parentParts)+len(strings.Split(target, "/"))+len(parts)-i-1)
		remaining = append(remaining, parentParts...)
		remaining = append(remaining, strings.Split(target, "/")...)
		remaining = append(remaining, parts[i+1:]...)
		return resolvePathInsideRoot(root, strings.Join(remaining, "/"), depth+1)
	}
	if len(resolved) == 0 {
		return "", pathError("apply symlink", relPath, ErrUnsafeSymlink)
	}
	return strings.Join(resolved, "/"), nil
}
