package publisher

import (
	"context"
	"strings"
	"testing"
)

func TestFailedMergeFetchNamesTheGitCommand(t *testing.T) {
	publisher := newTestPublisher(t)
	box, err := publisher.newSandbox("command-name")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = box.Close() })
	repo := t.TempDir()
	runTestGit(t, repo, nil, "init", "--bare", "--quiet")
	git := LimitMergeGit(t.Context(), repo, func(ctx context.Context, args ...string) (string, error) {
		result, err := publisher.runGit(ctx, box, repo, nil, nil, args...)
		return result.stdout, err
	})
	if _, err := git(mergeFetchCommand, "origin"); err == nil || !strings.HasPrefix(err.Error(), "git fetch: ") {
		t.Fatalf("error = %v, want it to name git fetch", err)
	}
}
