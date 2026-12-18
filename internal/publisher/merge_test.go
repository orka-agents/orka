package publisher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/workspacedelta"
)

func mergeFixture(t *testing.T, conflict bool) (repositoryFixture, PrepareRequest) {
	t.Helper()
	f := newRepositoryFixture(t, false)
	f.target = f.source
	head := f.baselineOID
	if conflict {
		runTestGit(t, f.seed, nil, "checkout", "-b", "feature")
		mustWriteFile(t, filepath.Join(f.seed, "keep.txt"), "head change\n", 0o644)
		runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "-am", "head")
		head = strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD"))
		runTestGit(t, f.seed, nil, "checkout", "main")
	}
	runTestGit(t, f.seed, nil, "push", f.source.URL, head+":"+testPublicationRef)
	mustWriteFile(t, filepath.Join(f.seed, "keep.txt"), "changed\n", 0o644)
	mustWriteFile(t, filepath.Join(f.seed, "new.txt"), "new\n", 0o644)
	if err := os.Remove(filepath.Join(f.seed, "delete.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("keep.txt", filepath.Join(f.seed, "latest")); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, f.seed, nil, "add", "--all")
	runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "-m", "base")
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:refs/heads/main")
	request := f.prepareRequest("merge-publication", "prepare-merge", RemoteRef{OID: head})
	request.BaselineOID = head
	request.SourceRef = head
	request.Merge = &BaseMerge{OID: strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD")), Ref: "refs/heads/main"}
	return f, request
}

func TestBaseMergePublishAndVerify(t *testing.T) {
	for _, conflict := range []bool{false, true} {
		name := "clean"
		if conflict {
			name = "signed-resolution"
		}
		t.Run(name, func(t *testing.T) {
			f, r := mergeFixture(t, conflict)
			if conflict {
				r.SigningKey, _ = generateTestEd25519KeyPEM(t)
			}
			p := newTestPublisher(t)
			ctx := context.Background()
			prepared, err := p.Prepare(ctx, r)
			if err != nil {
				t.Fatal(err)
			}
			assertPreparedCommit(t, prepared, r.BaselineOID+" "+r.Merge.OID, r.CommitMessage, r.CommitTimestamp)
			transport := prepared
			transport.BundlePath = ""
			if err := p.RestorePrepared(ctx, transport, mustReadFile(t, prepared.BundlePath)); err != nil {
				t.Fatalf("restore prepared merge: %v", err)
			}
			different := r
			different.DeliberateEdits = []string{"new.txt"}
			if _, err := p.Prepare(ctx, different); !errors.Is(err, ErrIdempotencyConflict) {
				t.Fatalf("changed merge intent: %v", err)
			}
			claim := branchClaim(f.target, r.RemoteBefore)
			runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "--allow-empty", "-m", "advance base")
			runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:refs/heads/main")
			receipt, err := p.Publish(ctx, publishRequest(prepared, "publish-merge", claim))
			if err != nil || receipt.Outcome != PublishAcknowledged {
				t.Fatalf("publish: %v, %s", err, receipt.Outcome)
			}
			verified, err := p.Verify(ctx, verifyRequest(prepared, "verify-merge", claim))
			if err != nil || verified.Outcome != VerifiedExact {
				t.Fatalf("verify: %v, %s", err, verified.Outcome)
			}
		})
	}
}

func TestBaseMergeRefusesRewrittenBaseAtPush(t *testing.T) {
	f, r := mergeFixture(t, false)
	p := newTestPublisher(t)
	ctx := context.Background()
	prepared, err := p.Prepare(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	runTestGit(t, f.seed, nil, "push", f.source.URL, "+"+f.baselineOID+":refs/heads/main")
	if _, err := p.Publish(ctx, publishRequest(prepared, "publish-merge", branchClaim(f.target, r.RemoteBefore))); !errors.Is(err, ErrSourceMoved) {
		t.Fatalf("rewritten base: %v", err)
	}
	if _, err := newTestPublisher(t).Prepare(ctx, r); !errors.Is(err, ErrSourceMoved) {
		t.Fatalf("unreachable second parent: %v", err)
	}
}

func TestBaseMergeGuardsHeadAndResult(t *testing.T) {
	f, r := mergeFixture(t, false)
	ctx := context.Background()
	p := newTestPublisher(t)
	stale := r
	stale.RemoteBefore.OID = r.Merge.OID
	if _, err := p.Prepare(ctx, stale); err == nil {
		t.Fatal("wrong head lease accepted")
	}
	root := t.TempDir()
	copyTreeWithoutGit(t, f.seed, root)
	baseline, err := workspacedelta.Capture(root, workspacedelta.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, "keep.txt"), "different\n", 0o644)
	delta, err := workspacedelta.BuildWithLimits(baseline, root, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatal(err)
	}
	r.DeltaArtifact, r.DeltaArtifactDigest = delta.Artifact, delta.ArtifactDigest
	if _, err := p.Prepare(ctx, r); err == nil || !strings.Contains(err.Error(), "undeclared") {
		t.Fatalf("dropped clean changes: %v", err)
	}
	r.DeliberateEdits = []string{"keep.txt", "new.txt", "delete.txt", "latest"}
	prepared, err := p.Prepare(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	box, err := p.newSandbox("wrong-parent")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = box.Close() }()
	prepared.Merge = nil
	if _, err := p.importBundle(ctx, box, prepared); !errors.Is(err, ErrPreparedArtifactCorrupt) {
		t.Fatalf("stripped merge intent: %v", err)
	}
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:"+testPublicationRef)
	if _, err := p.Publish(ctx, publishRequest(prepared, "publish-merge", branchClaim(f.target, r.RemoteBefore))); !errors.Is(err, ErrCASRejected) {
		t.Fatalf("moved head: %v", err)
	}
}

func TestBaseMergeRefusesUnresolvedMarkersAndControlFiles(t *testing.T) {
	f, r := mergeFixture(t, true)
	ctx := context.Background()
	root := t.TempDir()
	copyTreeWithoutGit(t, f.seed, root)
	baseline, err := workspacedelta.Capture(root, workspacedelta.Options{})
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(root, "keep.txt"), "<<<<<<< head\nleft\n=======\nright\n>>>>>>> base\n", 0o644)
	delta, err := workspacedelta.BuildWithLimits(baseline, root, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatal(err)
	}
	r.DeltaArtifact, r.DeltaArtifactDigest = delta.Artifact, delta.ArtifactDigest
	p := newTestPublisher(t)
	if _, err := p.Prepare(ctx, r); err == nil || !strings.Contains(err.Error(), "unresolved conflict") {
		t.Fatalf("unresolved markers: %v", err)
	}
	mustWriteFile(t, filepath.Join(f.seed, ".github", "workflows", "build.yml"), "name: build\n", 0o644)
	runTestGit(t, f.seed, nil, "add", "--all")
	runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "-m", "control path")
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:refs/heads/main")
	r.Merge.OID = strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD"))
	if _, err := p.Prepare(ctx, r); err == nil || !strings.Contains(err.Error(), "protected path") {
		t.Fatalf("control path accepted: %v", err)
	}
}

func TestBaseMergePreservesAnEmptyPatch(t *testing.T) {
	f := newRepositoryFixture(t, false)
	f.target = f.source
	ctx := context.Background()
	root := t.TempDir()
	copyTreeWithoutGit(t, f.seed, root)
	baseline, err := workspacedelta.Capture(root, workspacedelta.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := baseline.CaptureMerge(ctx, root, nil); err != nil {
		t.Fatal(err)
	}
	delta, err := workspacedelta.BuildWithLimits(baseline, root, workspacedelta.IntentWrite, workspacedelta.BuildLimits{})
	if err != nil {
		t.Fatal(err)
	}
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:"+testPublicationRef)
	runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "--allow-empty", "-m", "advance")
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:refs/heads/main")
	r := f.prepareRequest("empty-tree-merge", "prepare-empty-tree-merge", RemoteRef{OID: f.baselineOID})
	r.SourceRef = f.baselineOID
	r.Merge = &BaseMerge{OID: strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD")), Ref: "refs/heads/main"}
	r.DeltaArtifact, r.DeltaArtifactDigest = delta.Artifact, delta.ArtifactDigest
	prepared, err := newTestPublisher(t).Prepare(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	assertPreparedCommit(t, prepared, r.BaselineOID+" "+r.Merge.OID, r.CommitMessage, r.CommitTimestamp)
}

func TestBaseMergeProtectsRenamedDestination(t *testing.T) {
	f, r := mergeFixture(t, false)
	runTestGit(t, f.seed, nil, "checkout", "-b", "renamed", r.BaselineOID)
	if err := os.MkdirAll(filepath.Join(f.seed, ".github", "workflows"), 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, f.seed, nil, "mv", "keep.txt", ".github/workflows/build.yml")
	runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "-m", "rename in head")
	head := strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD"))
	p := newTestPublisher(t)
	box, err := p.newSandbox("renamed")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = box.Close() }()
	run := p.mergeRunner(t.Context(), box, filepath.Join(f.seed, ".git"))
	if _, _, err := r.Merge.Tree(run, r.Source.URL, head); err == nil || !strings.Contains(err.Error(), "protected") {
		t.Fatalf("base change followed a rename into a workflow: %v", err)
	}
}

func TestBaseMergeChecksResolvedAndDeclaredFiles(t *testing.T) {
	f, r := mergeFixture(t, true)
	p := newTestPublisher(t)
	box, err := p.newSandbox("markers")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = box.Close() }()
	repo := filepath.Join(f.seed, ".git")
	check := func() error {
		t.Helper()
		runTestGit(t, f.seed, nil, "add", "--all")
		tree := strings.TrimSpace(runTestGit(t, f.seed, nil, "write-tree"))
		return p.checkMergeTree(t.Context(), box, repo, r, tree)
	}
	t.Run("heading", func(t *testing.T) {
		mustWriteFile(t, filepath.Join(f.seed, "keep.txt"), "Installation\n============\n", 0o644)
		if err := check(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("large resolution", func(t *testing.T) {
		mustWriteFile(t, filepath.Join(f.seed, "keep.txt"), strings.Repeat("resolved\n", 140000), 0o644)
		if err := check(); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("indented markers", func(t *testing.T) {
		for _, marker := range []string{"   <<<<<<< HEAD", "\t>>>>>>> base", " \t||||||| ancestor"} {
			mustWriteFile(t, filepath.Join(f.seed, "keep.txt"), marker+"\n", 0644)
			if err := check(); err == nil || !strings.Contains(err.Error(), "unresolved") {
				t.Fatalf("accepted indented marker: %v", err)
			}
		}
	})
	t.Run("relocated markers", func(t *testing.T) {
		if err := os.Remove(filepath.Join(f.seed, "keep.txt")); err != nil {
			t.Fatal(err)
		}
		r.DeliberateEdits = []string{"moved[1].txt"}
		file := filepath.Join(f.seed, r.DeliberateEdits[0])
		mustWriteFile(t, file, strings.Repeat("text\n", 220000)+"<<<<<<< head\nleft\n=======\nright\n>>>>>>> base\n", 0o644)
		if err := check(); err == nil || !strings.Contains(err.Error(), "unresolved") {
			t.Fatalf("moved markers: %v", err)
		}
		mustWriteFile(t, file, "resolved\n", 0o644)
		if err := check(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestBaseMergeFetchInterruptionIsNotMovement(t *testing.T) {
	base := &BaseMerge{Ref: "refs/heads/main", OID: strings.Repeat("a", 40)}
	failure := func(...string) (string, error) { return "", context.DeadlineExceeded }
	if err := base.Fetch(failure, ""); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrSourceMoved) {
		t.Fatalf("interrupted fetch: %v", err)
	}
}

func TestBaseMergeAncestryInterruption(t *testing.T) {
	base := BaseMerge{Ref: "refs/heads/main", OID: strings.Repeat("b", 40)}
	run := func(args ...string) (string, error) {
		if args[0] == "merge-base" {
			return "", context.DeadlineExceeded
		}
		return base.OID, nil
	}
	if err := base.Fetch(run, ""); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrSourceMoved) {
		t.Fatalf("failed ancestry lookup became a branch movement: %v", err)
	}
}

func TestBaseMergeMultipleCommonAncestors(t *testing.T) {
	f := newRepositoryFixture(t, false)
	repo := filepath.Join(f.seed, ".git")
	tree := strings.TrimSpace(runTestGit(t, f.seed, nil, "rev-parse", "HEAD^{tree}"))
	commit := func(message string, parents ...string) string {
		t.Helper()
		args := make([]string, 0, 4+2*len(parents))
		args = append(args, "commit-tree", tree, "-m", message)
		for _, parent := range parents {
			args = append(args, "-p", parent)
		}
		return strings.TrimSpace(runTestGit(t, f.seed, fixedCommitEnvironment(), args...))
	}
	a, b := commit("left", f.baselineOID), commit("right", f.baselineOID)
	head, base := commit("one", a, b), commit("two", b, a)
	p := newTestPublisher(t)
	box, err := p.newSandbox("cross")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = box.Close() }()
	run := p.mergeRunner(t.Context(), box, repo)
	m := BaseMerge{Ref: "refs/heads/cross", OID: base}
	runTestGit(t, f.seed, nil, "push", f.source.URL, base+":"+m.Ref)
	got, conflicts, err := m.Tree(run, f.source.URL, head)
	if err != nil || got != tree || len(conflicts) != 0 {
		t.Fatalf("crossed parents: %s %v %v", got, conflicts, err)
	}
	if _, _, err := m.Tree(run, f.source.URL, commit("unrelated")); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("unrelated history: %v", err)
	}
}

func TestBaseMergeRepositoryBudget(t *testing.T) {
	for _, test := range []string{"fits", "before", "during", "after"} {
		t.Run(test, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			repo := t.TempDir()
			dir := filepath.Join(repo, "objects", "pack")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			mustWriteFile(t, filepath.Join(dir, "head.pack"), "head", 0600)
			write := func() { mustWriteFile(t, filepath.Join(dir, "tmp_pack"), "base", 0600) }
			if test == "before" {
				write()
			}
			called := false
			got, err := runWithMergeLimit(ctx, repo, 7, func(run context.Context) (string, error) {
				called = true
				if test == "after" || test == "during" {
					write()
				}
				if test == "during" {
					<-run.Done()
					return "", run.Err()
				}
				return "ok", nil
			})
			if test == "fits" {
				if err != nil || got != "ok" {
					t.Fatalf("valid budget: %v", err)
				}
			} else if !errors.Is(err, ErrInvalidRequest) || got != "" || called == (test == "before") {
				t.Fatalf("budget failed: %q called %t error %v", got, called, err)
			}
		})
	}
}

func TestBaseMergeBoundedFetches(t *testing.T) {
	f, req := mergeFixture(t, false)
	p := newTestPublisher(t)
	var commands [][]string
	p.commandRecord = func(args []string) { commands = append(commands, args) }
	prepared, err := p.Prepare(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	claim := branchClaim(f.target, req.RemoteBefore)
	if _, err := p.Publish(t.Context(), publishRequest(prepared, "publish-checked", claim)); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, f.seed, nil, "fetch", f.source.URL, testPublicationRef)
	runTestGit(t, f.seed, nil, "checkout", "--detach", "FETCH_HEAD")
	runTestGit(t, f.seed, fixedCommitEnvironment(), "commit", "--allow-empty", "-m", "followup")
	runTestGit(t, f.seed, nil, "push", f.source.URL, "HEAD:"+testPublicationRef)
	got, err := p.Verify(t.Context(), verifyRequest(prepared, "verify-checked", claim))
	if err != nil || got.Outcome != DeliveredSuperseded {
		t.Fatalf("verify moved head: %v, %s", err, got.Outcome)
	}
	headFetches := 0
	for _, cmd := range commands {
		if !slices.Contains(cmd, "fetch") {
			continue
		}
		if slices.Contains(cmd, req.SourceRef+":refs/orka/source") {
			headFetches++
		}
		if !slices.Contains(cmd, "fetch.unpackLimit=1") || slices.Contains(cmd, "--depth=1") {
			t.Errorf("unguarded merge fetch for %s", cmd[len(cmd)-1])
		}
	}
	if headFetches != 1 {
		t.Errorf("head fetched %d times during preparation, want one", headFetches)
	}
}

func TestBaseMergePrepareInterruption(t *testing.T) {
	_, request := mergeFixture(t, true)
	for _, tc := range []struct {
		name, command string
		occurrence    int
	}{
		{"head-fsck", "fsck", 1},
		{"base-fsck", "fsck", 2},
		{"conflict-check", "grep", 1},
		{"resolved-entry", "ls-tree", 1},
		{"resolution-check", "grep", 2},
		{"publication-diff", "diff", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPublisher(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			count := 0
			p.commandRecord = func(args []string) {
				if !slices.Contains(args, tc.command) || (tc.command == "ls-tree" && !slices.Contains(args, ":(literal)keep.txt")) {
					return
				}
				count++
				if count == tc.occurrence {
					cancel()
				}
			}
			_, err := p.Prepare(ctx, request)
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrInvalidRequest) || errors.Is(err, ErrSourceMoved) || errors.Is(err, ErrPreparedArtifactCorrupt) {
				t.Fatalf("interrupted after %d matching calls: %v", count, err)
			}
			p.commandRecord = nil
			if _, err := p.Prepare(t.Context(), request); err != nil {
				t.Fatalf("retry interrupted preparation: %v", err)
			}
		})
	}
}
