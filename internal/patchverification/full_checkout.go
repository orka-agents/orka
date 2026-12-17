package patchverification

import (
	"archive/tar"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	verificationv1 "github.com/orka-agents/orka/pkg/storage/v1/verification"
)

const (
	ApplicationProtocolVersion       = 1
	FullCheckoutPolicyKey            = "orka.kubernetes.checkout"
	FullCheckoutPolicy               = "full-checkout-v1"
	MaxApplicationSourceContentBytes = 256 << 20
	MaxApplicationSourceBytes        = 320 << 20
	MaxApplicationSourceEntries      = 65536
	maxFullCheckoutSymlinkBytes      = 4 << 10
	maxFullCheckoutSymlinkDepth      = 40
)

type ApplicationSourceMetadata = verificationv1.ApplicationSourceMetadata

type ApplicationArchiveMetadata = verificationv1.ApplicationArchiveMetadata

func IsFullCheckoutManifest(manifest Manifest) bool {
	return manifest.Environment.Dependencies[FullCheckoutPolicyKey] == FullCheckoutPolicy
}

func ValidateApplicationSourceMetadata(manifest Manifest) error {
	metadata := manifest.ApplicationSourceMetadata
	if !IsFullCheckoutManifest(manifest) {
		if metadata != nil {
			return ErrEvidence
		}
		return nil
	}
	if metadata == nil || metadata.Version != ApplicationProtocolVersion ||
		metadata.Original.ArchiveDigest != manifest.Sources.Original.ArchiveDigest ||
		!validFullCheckoutArchiveMetadata(metadata.Original) {
		return ErrBinding
	}
	if manifest.Action == ValidateReport {
		if metadata.Patched != nil || manifest.Sources.DeltaDigest != "" {
			return ErrBinding
		}
	} else {
		if metadata.Patched == nil || !validFullCheckoutArchiveMetadata(*metadata.Patched) ||
			metadata.Patched.ArchiveDigest != manifest.Sources.Patched.ArchiveDigest {
			return ErrBinding
		}
		if !sha256Pattern.MatchString(manifest.Sources.DeltaDigest) {
			return ErrBinding
		}
	}
	return nil
}

func validFullCheckoutArchiveMetadata(metadata ApplicationArchiveMetadata) bool {
	return sha256Pattern.MatchString(metadata.ArchiveDigest) && metadata.ArchiveBytes >= 512 &&
		metadata.ArchiveBytes <= MaxApplicationSourceBytes && metadata.ContentBytes >= 0 &&
		metadata.ContentBytes <= MaxApplicationSourceContentBytes && metadata.ContentBytes <= metadata.ArchiveBytes &&
		metadata.Entries > 0 && metadata.Entries <= MaxApplicationSourceEntries
}

func RequiredProvenanceDigests(manifest Manifest) ([]string, error) {
	required := map[string]bool{}
	if !IsFullCheckoutManifest(manifest) {
		required[manifest.Sources.Original.ArchiveDigest] = true
		if manifest.Action != ValidateReport {
			required[manifest.Sources.Patched.ArchiveDigest] = true
		}
	} else {
		if err := ValidateApplicationSourceMetadata(manifest); err != nil {
			return nil, err
		}
		content, err := json.Marshal(manifest.ApplicationSourceMetadata)
		if err != nil {
			return nil, err
		}
		required[Digest(content)] = true
	}
	if manifest.Action != ValidateReport {
		required[manifest.Sources.DiffDigest] = true
		if manifest.Sources.PatchDigest != "" {
			required[manifest.Sources.PatchDigest] = true
		}
		if manifest.Sources.DeltaDigest != "" {
			required[manifest.Sources.DeltaDigest] = true
		}
	}
	for _, file := range manifest.Files {
		required[file.Digest] = true
	}
	result := make([]string, 0, len(required))
	for digest := range required {
		if !sha256Pattern.MatchString(digest) {
			return nil, ErrEvidence
		}
		result = append(result, digest)
	}
	slices.Sort(result)
	return result, nil
}

func applicationObjectDigest(kind string, content []byte, identityLength int) string {
	hasher := sha1.New()
	if identityLength == 64 {
		hasher = sha256.New()
	}
	_, _ = fmt.Fprintf(hasher, "%s %d\x00", kind, len(content))
	_, _ = hasher.Write(content)
	return hex.EncodeToString(hasher.Sum(nil))
}

func validateRelativeSymlinkTarget(linkPath, target string) error {
	if target == "" || len(target) > maxFullCheckoutSymlinkBytes || !utf8.ValidString(target) ||
		path.IsAbs(target) || filepath.IsAbs(target) || strings.Contains(target, "\\") ||
		strings.ContainsFunc(target, unicode.IsControl) {
		return ErrEvidence
	}
	resolved := path.Clean(path.Join(path.Dir(linkPath), target))
	if resolved == "." || resolved == ".." || strings.HasPrefix(resolved, "../") || strings.HasPrefix(resolved, "/") ||
		!sourceValidPath(resolved) {
		return ErrEvidence
	}
	return nil
}

func verifyStagedSymlinksInsideRoot(sourceDirectory string) error {
	root, err := os.OpenRoot(sourceDirectory)
	if err != nil {
		return ErrIntegrity
	}
	defer func() { _ = root.Close() }()
	return fs.WalkDir(root.FS(), ".", func(relPath string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if relPath == "." || entry.Type()&os.ModeSymlink == 0 {
			return nil
		}
		_, err := resolveStagedPathInsideRoot(root, relPath, 0)
		return err
	})
}

func resolveStagedPathInsideRoot(root *os.Root, relPath string, depth int) (string, error) {
	if depth > maxFullCheckoutSymlinkDepth {
		return "", ErrEvidence
	}
	var resolved []string
	parts := strings.Split(relPath, "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(resolved) == 0 {
				return "", ErrEvidence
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
			return "", ErrEvidence
		}
		if info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		target, err := root.Readlink(current)
		if err != nil {
			return "", ErrEvidence
		}
		if err := validateRelativeSymlinkTarget(current, target); err != nil {
			return "", err
		}
		parentParts := resolved[:len(resolved)-1]
		remaining := make([]string, 0, len(parentParts)+len(strings.Split(target, "/"))+len(parts)-i-1)
		remaining = append(remaining, parentParts...)
		remaining = append(remaining, strings.Split(target, "/")...)
		remaining = append(remaining, parts[i+1:]...)
		return resolveStagedPathInsideRoot(root, strings.Join(remaining, "/"), depth+1)
	}
	out := strings.Join(resolved, "/")
	if !sourceValidPath(out) {
		return "", ErrEvidence
	}
	return out, nil
}

type stagedDiskEntry struct {
	name     string
	typeflag byte
	mode     int64
	linkname string
}

type countingArchiveWriter struct {
	writer io.Writer
	count  int64
}

func (w *countingArchiveWriter) Write(content []byte) (int, error) {
	if int64(len(content)) > MaxApplicationSourceBytes-w.count {
		return 0, ErrLimit
	}
	n, err := w.writer.Write(content)
	w.count += int64(n)
	return n, err
}

func computeDirectoryArchiveMetadata(ctx context.Context, directory string) (ApplicationArchiveMetadata, error) {
	var items []stagedDiskEntry
	err := filepath.WalkDir(directory, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil || ctx.Err() != nil {
			return ErrIntegrity
		}
		if filename == directory {
			return nil
		}
		rel, relErr := filepath.Rel(directory, filename)
		if relErr != nil {
			return ErrIntegrity
		}
		slashRel := filepath.ToSlash(rel)
		if !sourceValidPath(slashRel) || len(items) >= MaxApplicationSourceEntries {
			return ErrIntegrity
		}
		if entry.Type()&os.ModeSymlink != 0 {
			target, linkErr := os.Readlink(filename)
			if linkErr != nil {
				return ErrIntegrity
			}
			if validErr := validateRelativeSymlinkTarget(slashRel, target); validErr != nil {
				return ErrIntegrity
			}
			items = append(items, stagedDiskEntry{name: slashRel, typeflag: tar.TypeSymlink, mode: 0777, linkname: target})
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return ErrIntegrity
		}
		if entry.IsDir() {
			items = append(items, stagedDiskEntry{name: slashRel, typeflag: tar.TypeDir, mode: 0755})
			return nil
		}
		if !info.Mode().IsRegular() {
			return ErrIntegrity
		}
		mode := int64(0644)
		if info.Mode().Perm()&0111 != 0 {
			mode = 0755
		}
		items = append(items, stagedDiskEntry{name: slashRel, typeflag: tar.TypeReg, mode: mode})
		return nil
	})
	if err != nil {
		return ApplicationArchiveMetadata{}, err
	}
	if err := verifyStagedSymlinksInsideRoot(directory); err != nil {
		return ApplicationArchiveMetadata{}, err
	}
	slices.SortFunc(items, func(a, b stagedDiskEntry) int {
		return strings.Compare(a.name, b.name)
	})
	hasher := sha256.New()
	counted := &countingArchiveWriter{writer: hasher}
	tw := tar.NewWriter(counted)
	meta := ApplicationArchiveMetadata{Entries: len(items)}
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return ApplicationArchiveMetadata{}, err
		}
		hdr := &tar.Header{
			Name: item.name, Mode: item.mode, Typeflag: item.typeflag,
			Linkname: item.linkname, ModTime: time.Unix(0, 0), Format: tar.FormatPAX,
		}
		var content []byte
		switch item.typeflag {
		case tar.TypeReg:
			content, err = os.ReadFile(filepath.Join(directory, filepath.FromSlash(item.name)))
			if err != nil {
				return ApplicationArchiveMetadata{}, ErrIntegrity
			}
			if int64(len(content)) > MaxApplicationSourceContentBytes-meta.ContentBytes {
				return ApplicationArchiveMetadata{}, ErrLimit
			}
			meta.ContentBytes += int64(len(content))
			hdr.Size = int64(len(content))
		case tar.TypeSymlink:
			linkLen := int64(len(item.linkname))
			if linkLen > MaxApplicationSourceContentBytes-meta.ContentBytes {
				return ApplicationArchiveMetadata{}, ErrLimit
			}
			meta.ContentBytes += linkLen
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return ApplicationArchiveMetadata{}, err
		}
		if len(content) > 0 {
			if _, err := tw.Write(content); err != nil {
				return ApplicationArchiveMetadata{}, err
			}
		}
	}
	if err := tw.Close(); err != nil {
		return ApplicationArchiveMetadata{}, err
	}
	meta.ArchiveBytes = counted.count
	meta.ArchiveDigest = fmt.Sprintf("sha256:%x", hasher.Sum(nil))
	if !validFullCheckoutArchiveMetadata(meta) {
		return ApplicationArchiveMetadata{}, ErrLimit
	}
	return meta, nil
}

func applicationDirectoryTree(ctx context.Context, directory string, identityLength int) (string, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return "", ErrIntegrity
	}
	sort.Slice(entries, func(i, j int) bool {
		first, second := entries[i].Name(), entries[j].Name()
		if entries[i].IsDir() {
			first += "/"
		}
		if entries[j].IsDir() {
			second += "/"
		}
		return first < second
	})
	tree := make([]byte, 0)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		fullPath := filepath.Join(directory, entry.Name())
		mode, identity := "40000", ""
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			mode = "120000"
			target, linkErr := os.Readlink(fullPath)
			if linkErr != nil {
				return "", ErrIntegrity
			}
			identity = applicationObjectDigest("blob", []byte(target), identityLength)
		case entry.IsDir():
			identity, err = applicationDirectoryTree(ctx, fullPath, identityLength)
		default:
			info, infoErr := entry.Info()
			if infoErr != nil || !info.Mode().IsRegular() {
				return "", ErrIntegrity
			}
			mode = "100644"
			if info.Mode().Perm()&0111 != 0 {
				mode = "100755"
			}
			var content []byte
			content, err = os.ReadFile(fullPath)
			if err == nil {
				identity = applicationObjectDigest("blob", content, identityLength)
			}
		}
		if err != nil {
			return "", ErrIntegrity
		}
		rawIdentity, err := hex.DecodeString(identity)
		if err != nil {
			return "", ErrIntegrity
		}
		tree = append(tree, []byte(mode+" "+entry.Name()+"\x00")...)
		tree = append(tree, rawIdentity...)
	}
	return applicationObjectDigest("tree", tree, identityLength), nil
}
