package service

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/artifactcap"
	"github.com/orka-agents/orka/internal/publisher"
)

func TestBaseMergeWorkspaceAndCapability(t *testing.T) {
	repo := newRepositoryFixture(t, false)
	fixture := newServiceFixture(t)
	ctx := context.Background()
	if ok, err := fixture.client.SupportsBaseMerge(ctx); err != nil || !ok {
		t.Fatal("missing base merge capability")
	}
	var old CapabilitiesResponse
	if err := fixture.client.get(ctx, CapabilitiesPath, &old); err != nil || old.BaseMerge {
		t.Fatal("base merge leaked into older capabilities response")
	}
	runGit(t, repo.seed, "checkout", "-b", "feature")
	writeFile(t, filepath.Join(repo.seed, "keep.txt"), "feature\n", 0o644)
	runGitEnv(t, repo.seed, fixedGitEnv(), "commit", "-am", "feature")
	head := strings.TrimSpace(runGit(t, repo.seed, "rev-parse", "HEAD"))
	runGit(t, repo.seed, "push", repo.source.URL, "HEAD:refs/heads/feature")
	runGit(t, repo.seed, "checkout", "main")
	writeFile(t, filepath.Join(repo.seed, "keep.txt"), strings.Repeat("base\n", 220000), 0o644)
	writeFile(t, filepath.Join(repo.seed, "base.txt"), "clean\n", 0o644)
	runGit(t, repo.seed, "add", "--all")
	runGitEnv(t, repo.seed, fixedGitEnv(), "commit", "-m", "base")
	base := strings.TrimSpace(runGit(t, repo.seed, "rev-parse", "HEAD"))
	runGit(t, repo.seed, "push", repo.source.URL, "HEAD:"+testMainRef)
	request := WorkspacePrepareRequest{
		Metadata: OperationMetadata{Namespace: testNamespace, OperationID: "workspace-prepare-merge", TaskID: "task-merge"},
		Source:   repo.source, SourceRef: head, BaselineOID: head, Merge: &publisher.BaseMerge{Ref: testMainRef, OID: base},
	}
	got, err := fixture.client.PrepareWorkspace(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	if got.Merge == nil || got.Merge.Revision != base || !reflect.DeepEqual(got.Merge.Conflicts, []string{"keep.txt"}) {
		t.Fatal("missing merge or conflict metadata")
	}
	id := artifactcap.Identity{Namespace: testNamespace, TaskID: request.Metadata.TaskID}
	original := readWorkspaceTar(t, fixture.artifact.download(t, id, got.Artifact))
	merged := readWorkspaceTar(t, fixture.artifact.download(t, id, got.Merge.Artifact))
	if original["keep.txt"] != "feature\n" || original["base.txt"] != "" || merged["base.txt"] != "clean\n" || !strings.Contains(merged["keep.txt"], "<<<<<<<") {
		t.Fatal("missing head or merge content")
	}
	retry, err := fixture.client.PrepareWorkspace(ctx, request)
	if err != nil || !reflect.DeepEqual(got, retry) {
		t.Fatalf("replay: %v", err)
	}
	request.Metadata.OperationID = "workspace-fetch-retry"
	request.Merge.Ref = "refs/heads/unavailable"
	if _, err := fixture.client.PrepareWorkspace(ctx, request); err == nil {
		t.Fatal("failed fetch accepted")
	} else if failure, ok := errors.AsType[*ClientError](err); !ok || !failure.Response.Retryable {
		t.Fatalf("fetch failure must remain retryable: %v", err)
	}
	request.Metadata.OperationID = "workspace-prepare-not-on-base"
	request.Merge.Ref = "refs/heads/feature"
	_, err = fixture.client.PrepareWorkspace(ctx, request)
	assertClientCode(t, err, "invalid_request")
}

func TestBaseMergeWorkspaceCancellationIsRetryable(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := mergeWorkspaceFailure(ctx, publisher.ErrSourceMoved)
	_, response, cache := errorResponse(classifyPublisherError(err), OperationMetadata{}, "")
	if !errors.Is(err, context.Canceled) || cache || !response.Retryable {
		t.Fatalf("cancelled merge became a permanent response: %v", err)
	}
}

func TestBaseMergeWorkspaceErrorClassification(t *testing.T) {
	base := publisher.BaseMerge{Ref: "refs/heads/main", OID: strings.Repeat("a", 40)}
	start := apiError(ErrSCMTransport, "scm_unavailable", "Git operation could not be started", 503, true, nil)
	_, _, failed := base.Tree(func(args ...string) (string, error) {
		switch args[0] {
		case "fsck":
			return "", start
		case "rev-parse":
			if args[1] == "--is-shallow-repository" {
				return "false", nil
			}
		}
		return base.OID, nil
	}, "", strings.Repeat("b", 40))
	scan := base.Fetch(publisher.LimitMergeGit(t.Context(), t.TempDir(), func(context.Context, ...string) (string, error) {
		t.Fatal("Git ran without its object directory")
		return "", nil
	}), "")
	for _, tc := range []struct {
		name   string
		err    error
		status int
		retry  bool
	}{
		{"start", failed, 503, true},
		{"scan", scan, 502, true},
		{"moved", publisher.ErrSourceMoved, 400, false},
		{"invalid", publisher.ErrInvalidRequest, 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := mergeWorkspaceFailure(t.Context(), tc.err)
			status, response, cache := errorResponse(classifyPublisherError(err), OperationMetadata{}, "")
			if status != tc.status || cache == tc.retry || response.Retryable != tc.retry {
				t.Fatalf("status %d, code %s, retry %v, cache %v", status, response.Code, response.Retryable, cache)
			}
		})
	}
}
