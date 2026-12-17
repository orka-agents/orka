//go:build linux

package patchverification

import (
	"bytes"
	"context"
	"encoding/hex"
	"io"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

const (
	applicationTreeListingLimit = 40 << 20
	fullCheckoutGitApply        = "apply"
	sourceGitCommit             = "commit"
	gitModeTree                 = "40000"
	gitModeRegular              = "100644"
	gitModeExecutable           = "100755"
	gitModeSymlink              = "120000"
	gitModeSubmodule            = "160000"
)

func applicationApplyPatch(ctx context.Context, git *sourceGit, tree string, patch []byte) (string, error) {
	normalized, err := NormalizeApplicationPatch(patch)
	if err != nil {
		return "", err
	}
	for _, args := range [][]string{
		{"read-tree", tree}, {fullCheckoutGitApply, "--cached", "--check", "--whitespace=nowarn", "-"},
		{fullCheckoutGitApply, "--cached", "--whitespace=nowarn", "-"},
	} {
		var stdin []byte
		if args[0] == fullCheckoutGitApply {
			stdin = normalized
		}
		if _, err := git.run(ctx, stdin, 0, args...); err != nil {
			return "", err
		}
	}
	content, err := git.run(ctx, nil, 128, "write-tree")
	result := strings.TrimSpace(string(content))
	if err != nil || !gitIdentityPattern.MatchString(result) || len(result) != len(tree) {
		return "", ErrIntegrity
	}
	return result, nil
}

func PrepareFullCheckoutFromObjects(
	ctx context.Context, input PreparationInput, objectsDir, workRoot string,
) (*PreparationReport, error) {
	if err := ValidatePreparationInput(input); err != nil {
		return nil, PreparationFailure(PreparationInputDecode, err)
	}
	format := sourceSHA1
	if len(input.Manifest.Sources.Original.Commit) == 64 {
		format = sourceSHA256
	}
	gitRoot, err := os.MkdirTemp(workRoot, "git-*")
	if err != nil {
		return nil, PreparationFailure(PreparationWorkspace, err)
	}
	defer func() { _ = os.RemoveAll(gitRoot) }()
	git, err := sourceNewGitLauncher(ctx, gitRoot, format, []string{"/usr/bin/env"})
	if err != nil {
		return nil, PreparationFailure(PreparationGitInit, err)
	}
	tree, err := git.importCommit(ctx, objectsDir, input.Manifest.Sources.Original.Commit)
	if err != nil {
		return nil, PreparationFailure(PreparationGitImport, err)
	}
	if tree != input.Manifest.Sources.Original.Tree {
		return nil, PreparationFailure(PreparationGitImport, ErrIntegrity)
	}
	stageRoot, err := os.MkdirTemp(workRoot, "stage-*")
	if err != nil {
		return nil, PreparationFailure(PreparationWorkspace, err)
	}
	defer func() { _ = os.RemoveAll(stageRoot) }()
	return prepareFullCheckoutReport(ctx, git, input, stageRoot, tree)
}

func applicationTreeEntries(content []byte) ([]sourceTreeEntry, error) {
	if len(content) > applicationTreeListingLimit {
		return nil, ErrLimit
	}
	entries := make([]sourceTreeEntry, 0)
	seen := map[string]bool{}
	for len(content) != 0 {
		line, remaining, ok := bytes.Cut(content, []byte{0})
		if !ok || len(entries) >= MaxApplicationSourceEntries {
			return nil, ErrLimit
		}
		content = remaining
		header, name, ok := strings.Cut(string(line), "\t")
		fields := strings.Fields(header)
		if !ok || len(fields) != 3 || !sourceValidPath(name) || seen[name] ||
			!gitIdentityPattern.MatchString(fields[2]) {
			return nil, ErrEvidence
		}
		if strings.EqualFold(path.Base(name), gitmodulesFileName) && name != gitmodulesFileName {
			return nil, ErrEvidence
		}
		entry := sourceTreeEntry{name: name, kind: fields[1], identity: fields[2]}
		switch {
		case fields[0] == "040000" && entry.kind == sourceGitTree:
			entry.mode, entry.gitMode = 0755, gitModeTree
		case fields[0] == gitModeRegular && entry.kind == sourceGitBlob:
			entry.mode, entry.gitMode = 0644, gitModeRegular
		case fields[0] == gitModeExecutable && entry.kind == sourceGitBlob:
			entry.mode, entry.gitMode = 0755, gitModeExecutable
		case fields[0] == gitModeSymlink && entry.kind == sourceGitBlob:
			entry.mode, entry.gitMode = 0777, gitModeSymlink
		case fields[0] == gitModeSubmodule && entry.kind == sourceGitCommit:
			entry.mode, entry.gitMode = 0, gitModeSubmodule
		default:
			return nil, ErrEvidence
		}
		seen[name] = true
		entries = append(entries, entry)
	}
	return entries, nil
}

func materializedFullCheckoutEntries(entries []sourceTreeEntry) []sourceTreeEntry {
	out := make([]sourceTreeEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.gitMode == gitModeSubmodule || entry.name == gitmodulesFileName {
			continue
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(a, b sourceTreeEntry) int {
		return strings.Compare(a.name, b.name)
	})
	return out
}

func verifyTreeSymlinkEntries(entries []sourceTreeEntry, symlinkTargets map[string]string) error {
	entryByPath := make(map[string]sourceTreeEntry, len(entries))
	for _, entry := range entries {
		entryByPath[entry.name] = entry
	}
	for linkPath := range symlinkTargets {
		if err := resolveTreeSymlinkPath(linkPath, entryByPath, symlinkTargets, 0); err != nil {
			return err
		}
	}
	return nil
}

func resolveTreeSymlinkPath(relPath string, entries map[string]sourceTreeEntry, targets map[string]string, depth int) error {
	if depth > maxFullCheckoutSymlinkDepth {
		return ErrEvidence
	}
	var resolved []string
	parts := strings.Split(relPath, "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if len(resolved) == 0 {
				return ErrEvidence
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		resolved = append(resolved, part)
		current := strings.Join(resolved, "/")
		entry, exists := entries[current]
		if !exists || entry.gitMode != gitModeSymlink {
			continue
		}
		target, ok := targets[current]
		if !ok {
			return ErrEvidence
		}
		if err := validateRelativeSymlinkTarget(current, target); err != nil {
			return err
		}
		parentParts := resolved[:len(resolved)-1]
		remaining := make([]string, 0, len(parentParts)+len(strings.Split(target, "/"))+len(parts)-i-1)
		remaining = append(remaining, parentParts...)
		remaining = append(remaining, strings.Split(target, "/")...)
		remaining = append(remaining, parts[i+1:]...)
		return resolveTreeSymlinkPath(strings.Join(remaining, "/"), entries, targets, depth+1)
	}
	out := strings.Join(resolved, "/")
	if !sourceValidPath(out) {
		return ErrEvidence
	}
	return nil
}

func applicationVerifyEntries(entries []sourceTreeEntry, root string) error {
	children := map[string][]sourceTreeEntry{".": {}}
	directories := map[string]string{".": root}
	for _, entry := range entries {
		children[path.Dir(entry.name)] = append(children[path.Dir(entry.name)], entry)
		if entry.kind == sourceGitTree {
			directories[entry.name] = entry.identity
		}
	}
	for parent := range children {
		if _, ok := directories[parent]; !ok {
			return ErrIntegrity
		}
	}
	for name, identity := range directories {
		list := children[name]
		slices.SortFunc(list, func(a, b sourceTreeEntry) int {
			first, second := path.Base(a.name), path.Base(b.name)
			if a.kind == sourceGitTree {
				first += "/"
			}
			if b.kind == sourceGitTree {
				second += "/"
			}
			return strings.Compare(first, second)
		})
		content := []byte{}
		for _, entry := range list {
			mode := entry.gitMode
			if mode == "" {
				mode = gitModeRegular
				if entry.kind == sourceGitTree {
					mode = gitModeTree
				} else if entry.mode == 0755 {
					mode = gitModeExecutable
				}
			}
			digest, err := hex.DecodeString(entry.identity)
			if err != nil || len(entry.identity) != len(root) {
				return ErrIntegrity
			}
			content = append(content, []byte(mode+" "+path.Base(entry.name)+"\x00")...)
			content = append(content, digest...)
		}
		if applicationObjectDigest("tree", content, len(root)) != identity {
			return ErrIntegrity
		}
	}
	return nil
}

func applicationBatchBlobs(ctx context.Context, git *sourceGit, entries []sourceTreeEntry) (map[string][]byte, error) {
	ids := []string{}
	seen := map[string]bool{}
	for _, entry := range entries {
		if entry.kind == sourceGitBlob && !seen[entry.identity] {
			ids, seen[entry.identity] = append(ids, entry.identity), true
		}
	}
	if len(ids) == 0 {
		return nil, ErrEvidence
	}
	content, err := git.run(ctx, []byte(strings.Join(ids, "\n")+"\n"), MaxApplicationSourceContentBytes+8<<20, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	blobs := make(map[string][]byte, len(ids))
	total := int64(0)
	for _, id := range ids {
		header, rest, ok := bytes.Cut(content, []byte{'\n'})
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 || fields[0] != id || fields[1] != "blob" {
			return nil, ErrIntegrity
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil || size < 0 || size > MaxApplicationSourceContentBytes-total ||
			size >= int64(len(rest)) || rest[size] != '\n' {
			return nil, ErrLimit
		}
		blob := rest[:size]
		if applicationObjectDigest("blob", blob, len(id)) != id {
			return nil, ErrIntegrity
		}
		blobs[id], content, total = blob, rest[size+1:], total+size
	}
	if len(content) != 0 || ctx.Err() != nil {
		return nil, ErrIntegrity
	}
	return blobs, nil
}

type applicationArchiveWriter struct {
	writer io.Writer
	count  int64
}

func (writer *applicationArchiveWriter) Write(content []byte) (int, error) {
	if int64(len(content)) > MaxApplicationSourceBytes-writer.count {
		return 0, ErrLimit
	}
	n, err := writer.writer.Write(content)
	writer.count += int64(n)
	return n, err
}
