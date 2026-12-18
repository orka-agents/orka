package publisher

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

type MergeGit func(args ...string) (string, error)

func (p *Publisher) mergeRunner(ctx context.Context, box *sandbox, repo string) MergeGit {
	return func(args ...string) (string, error) {
		result, err := p.runGit(ctx, box, box.root, nil, nil, append([]string{"--git-dir=" + repo}, args...)...)
		if result.truncated {
			return "", invalid("base merge", "Git output exceeded its limit")
		}
		return result.stdout, err
	}
}

func (m BaseMerge) Validate(head string) error {
	if err := validateBranchRef(m.Ref); err != nil {
		return err
	}
	if err := validateObjectID("merge parent", m.OID); err != nil {
		return err
	}
	if err := validateObjectID("head", head); err != nil {
		return err
	}
	if len(m.OID) != len(head) || m.OID == head {
		return invalid("base merge", "requires distinct head and base commits of the same format")
	}
	return nil
}

func (r PrepareRequest) validateMerge() error {
	if r.Merge == nil {
		if len(r.DeliberateEdits) != 0 {
			return invalid("deliberate edits", "require a base merge")
		}
		return nil
	}
	if err := r.Merge.Validate(r.BaselineOID); err != nil {
		return err
	}
	if r.Source != r.Target || r.TargetRef == r.Merge.Ref || r.RemoteBefore != (RemoteRef{OID: r.BaselineOID}) || (r.RelativeRoot != "" && r.RelativeRoot != ".") {
		return invalid("base merge", "requires a root workspace, the same repository and a lease on the exact head branch")
	}
	for _, path := range r.DeliberateEdits {
		if err := validateWorkspacePath(path); err != nil {
			return err
		}
	}
	return nil
}

func (r PrepareRequest) parents() []string {
	if r.Merge == nil {
		return []string{r.BaselineOID}
	}
	return []string{r.BaselineOID, r.Merge.OID}
}

func (m *BaseMerge) recheckBase(run MergeGit, url string) error {
	if m == nil {
		return nil
	}
	return m.Fetch(run, url)
}

func (m BaseMerge) Fetch(run MergeGit, url string) error {
	if _, err := run("fetch", "--no-tags", "--no-recurse-submodules", "--", url, m.Ref+":refs/orka/merge-base"); err != nil {
		return fmt.Errorf("fetch merge base: %w", err)
	}
	commit, err := run("rev-parse", "--verify", m.OID+"^{commit}")
	if err != nil || strings.TrimSpace(commit) != m.OID {
		return operationError(ErrSourceMoved, "verify base commit", "the merge parent is not a commit", err)
	}
	if _, err := run("merge-base", "--is-ancestor", m.OID, "refs/orka/merge-base"); err != nil {
		return operationError(ErrSourceMoved, "verify base commit", "the merge parent is not reachable from the base branch", err)
	}
	return nil
}

func (m BaseMerge) Tree(run MergeGit, url, head string) (string, []string, error) {
	if err := m.Validate(head); err != nil {
		return "", nil, err
	}
	if err := m.Fetch(run, url); err != nil {
		return "", nil, err
	}
	if _, err := run("fsck", "--strict", "--no-reflogs", "--no-progress", m.OID); err != nil {
		return "", nil, operationError(ErrSourceMoved, "verify base objects", "strict fsck failed", err)
	}
	if err := checkMergePaths(run, "--merge-base", head, m.OID); err != nil {
		return "", nil, err
	}
	out, err := run("merge-tree", "--write-tree", "--name-only", "--no-messages", "-z", head, m.OID)
	if err != nil {
		exit, ok := errors.AsType[*exec.ExitError](err)
		if !ok || exit.ExitCode() != 1 {
			return "", nil, operationError(ErrSourceMoved, "merge base into head", "merge could not be computed", err)
		}
	}
	parts := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if !strings.HasSuffix(out, "\x00") || validateObjectID("merge tree", parts[0]) != nil || len(parts[0]) != len(head) || (len(parts) > 1) != (err != nil) {
		return "", nil, invalid("base merge", "incomplete merge result")
	}
	if err := checkMergePaths(run, head, parts[0]); err != nil {
		return "", nil, err
	}
	for _, path := range parts[1:] {
		if err := validateWorkspacePath(path); err != nil {
			return "", nil, err
		}
		if workspacedelta.ProtectedMergePath(path) {
			return "", nil, invalid("base merge", "conflict on a protected path")
		}
		marked, err := mergeFileHasMarkers(run, parts[0], path)
		if err != nil || !marked {
			return "", nil, invalid("base merge", "only text conflicts with explicit markers can be resolved")
		}
	}
	return parts[0], parts[1:], nil
}

func checkMergePaths(run MergeGit, revisions ...string) error {
	args := []string{"diff", "--no-ext-diff", "--no-textconv", "-z", "--no-renames", "--name-only"}
	paths, err := run(append(args, revisions...)...)
	if err != nil {
		return fmt.Errorf("inspect merge paths: %w", err)
	}
	for path := range strings.SplitSeq(strings.TrimSuffix(paths, "\x00"), "\x00") {
		if path == "" {
			continue
		}
		if err := validateWorkspacePath(path); err != nil {
			return err
		}
		if workspacedelta.ProtectedMergePath(path) {
			return invalid("base merge", "base changed a protected path")
		}
	}
	return nil
}

func mergeFileHasMarkers(run MergeGit, tree, path string) (bool, error) {
	_, err := run("grep", "--threads=1", "--no-textconv", "-a", "-E", "-q", "-e", "^(<{7,}|>{7,}|[|]{7,})([ \t\r]|$)", tree, "--", ":(literal)"+path)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

func checkMergeResolution(run MergeGit, tree, path string, conflict bool) error {
	entry, err := run("ls-tree", "-z", tree, "--", ":(literal)"+path)
	if err != nil {
		return invalid("base merge", "cannot verify resolved path")
	}
	if entry == "" || (!conflict && strings.HasPrefix(entry, "120000 blob ")) {
		return nil
	}
	if !strings.HasPrefix(entry, "100644 blob ") && !strings.HasPrefix(entry, "100755 blob ") {
		return invalid("base merge", "resolution must be a regular file or a deletion")
	}
	marked, err := mergeFileHasMarkers(run, tree, path)
	if err != nil || marked {
		return invalid("base merge", "unresolved conflict markers")
	}
	return nil
}

func (p *Publisher) checkMergeTree(ctx context.Context, box *sandbox, repo string, r PrepareRequest, tree string) error {
	run := p.mergeRunner(ctx, box, repo)
	merged, conflicts, err := r.Merge.Tree(run, r.Source.URL, r.BaselineOID)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool, len(r.DeliberateEdits)+len(conflicts))
	for _, path := range r.DeliberateEdits {
		allowed[path] = false
	}
	for _, path := range conflicts {
		allowed[path] = true
		if err := checkMergeResolution(run, tree, path, true); err != nil {
			return err
		}
	}
	diff, err := run("diff", "--no-ext-diff", "--no-textconv", "-z", "--no-renames", "--name-only", merged, tree)
	if err != nil {
		return invalid("base merge", "cannot verify the publication tree")
	}
	for path := range strings.SplitSeq(strings.TrimSuffix(diff, "\x00"), "\x00") {
		if path == "" {
			continue
		}
		conflict, ok := allowed[path]
		if !ok || workspacedelta.ProtectedMergePath(path) {
			return invalid("base merge", "undeclared or protected edit to merged tree")
		}
		if !conflict {
			if err := checkMergeResolution(run, tree, path, false); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *Publisher) verifyBundleParents(ctx context.Context, box *sandbox, repo string, prepared PreparedPublication) error {
	r := PrepareRequest{Source: prepared.Source, Target: prepared.Target, TargetRef: prepared.TargetRef, BaselineOID: prepared.BaselineOID, RemoteBefore: prepared.RemoteBefore, RelativeRoot: prepared.RelativeRoot, Merge: prepared.Merge}
	if err := r.validateMerge(); err != nil {
		return err
	}
	parents, err := p.mergeRunner(ctx, box, repo)("show", "-s", "--format=%P", prepared.CommitOID)
	if err != nil || strings.TrimSpace(parents) != strings.Join(r.parents(), " ") {
		return operationError(ErrPreparedArtifactCorrupt, "verify bundle parents", "commit does not have the requested parents", err)
	}
	return nil
}
