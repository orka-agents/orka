package workspacedelta

import (
	"context"
	"errors"
	"maps"
	"slices"
)

var (
	ErrIgnoredMergePath         = errors.New("merge would drop an ignored base path")
	ErrUnsupportedMergeConflict = errors.New("unsupported merge conflict")
)

type mergeSnapshot struct {
	entries   map[string]entry
	conflicts []string
}

func (s *Snapshot) CaptureMerge(ctx context.Context, root string, conflicts []string) error {
	if err := validateBaseline(ctx, s); err != nil {
		return err
	}
	merged, err := capture(ctx, root, s.options.withoutContentPolicy(), false, nil)
	if err != nil {
		return err
	}
	if err := compareProtectedEntries(ctx, s.entries, merged.entries); err != nil {
		return err
	}
	if filter := newIgnoreFilter(s); filter != nil {
		for _, path := range slices.Sorted(maps.Keys(merged.entries)) {
			current := merged.entries[path]
			if !current.protected && filter.skip(path, current.kind == EntryDirectory) {
				return ErrIgnoredMergePath
			}
		}
	}
	for _, path := range conflicts {
		if merged.entries[path].kind != EntryFile || ProtectedMergePath(path) {
			return ErrUnsupportedMergeConflict
		}
	}
	s.merge = &mergeSnapshot{entries: merged.entries, conflicts: slices.Clone(conflicts)}
	return nil
}

func (m *mergeSnapshot) edits(ctx context.Context, post *Snapshot) ([]string, error) {
	changes, deletions, _, err := compareEntries(ctx, m.entries, post.entries)
	if err != nil {
		return nil, err
	}
	edits := slices.Clone(m.conflicts)
	for _, change := range changes {
		if change.Kind != EntryDirectory {
			edits = append(edits, change.Path)
		}
	}
	for _, deletion := range deletions {
		if deletion.Kind != EntryDirectory {
			edits = append(edits, deletion.Path)
		}
	}
	slices.Sort(edits)
	return slices.Compact(edits), nil
}
