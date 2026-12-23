package publisher

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const mergeFetchCommand = "fetch"

const mergeRepositoryBytes int64 = 512 << 20

func LimitMergeGit(ctx context.Context, repo string, run func(context.Context, ...string) (string, error)) MergeGit {
	return func(args ...string) (string, error) {
		if len(args) == 0 || args[0] != mergeFetchCommand && args[0] != "merge-tree" {
			return run(ctx, args...)
		}
		if args[0] == mergeFetchCommand {
			args = append([]string{"-c", "fetch.unpackLimit=1", "-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)
		}
		return runWithMergeLimit(ctx, repo, mergeRepositoryBytes, func(bounded context.Context) (string, error) {
			return run(bounded, args...)
		})
	}
}

func runWithMergeLimit(ctx context.Context, repo string, limit int64, run func(context.Context) (string, error)) (string, error) {
	if err := checkMergeRepositorySize(ctx, repo, limit); err != nil {
		return "", err
	}
	bounded, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(50 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-bounded.Done():
				return
			case <-tick.C:
				if err := checkMergeRepositorySize(bounded, repo, limit); err != nil {
					cancel(err)
					return
				}
			}
		}
	}()
	out, err := run(bounded)
	close(done)
	<-stopped
	if cause := context.Cause(bounded); cause != nil {
		return "", cause
	}
	if sizeErr := checkMergeRepositorySize(ctx, repo, limit); sizeErr != nil {
		return "", sizeErr
	}
	return out, err
}

func checkMergeRepositorySize(ctx context.Context, repo string, remaining int64) error {
	root := filepath.Join(repo, "objects")
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if path != root && errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("scan merge objects: %w", walkErr)
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return invalid("base merge", "unexpected object storage entry")
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect merge object: %w", err)
		}
		if info.Size() > remaining {
			return invalid("base merge", "Git object storage exceeds the merge limit")
		}
		remaining -= info.Size()
		return nil
	})
}
