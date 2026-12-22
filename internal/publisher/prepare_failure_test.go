package publisher

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

func assertNothingPrepared(t *testing.T, p *Publisher) {
	t.Helper()
	sandboxes, err := os.ReadDir(p.tempRoot)
	if err != nil || len(sandboxes) != 0 {
		t.Fatalf("sandboxes left behind = %v, err = %v", sandboxes, err)
	}
	err = filepath.WalkDir(p.artifactRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr == nil && (entry.Name() == bundleFileName || entry.Name() == preparedMetadataName) {
			t.Errorf("failed preparation persisted %s", path)
		}
		return walkErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPrepareFailureLeavesNothingBehindAndCanBeRetried(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	failingBinary, err := exec.LookPath("false")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		fail    func(*Publisher)
		corrupt bool
	}{
		{name: "source objects fail fsck", corrupt: true, fail: func(p *Publisher) {
			p.commandRecord = func(args []string) {
				if slices.Contains(args, "fsck") {
					p.gitBinary = failingBinary
				}
			}
		}},
		{name: "fsck cannot run", fail: func(p *Publisher) {
			p.commandRecord = func(args []string) {
				if slices.Contains(args, "fsck") {
					p.gitBinary = filepath.Join(p.tempRoot, "missing")
				}
			}
		}},
		{name: "bundle exceeds the size limit", corrupt: true, fail: func(p *Publisher) { p.maxBundleBytes = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newTestPublisher(t)
			git, limit := p.gitBinary, p.maxBundleBytes
			request := fixture.prepareRequest("publication-failure", "prepare-failure", RemoteRef{Absent: true})
			tc.fail(p)
			if _, err := p.Prepare(t.Context(), request); err == nil || errors.Is(err, ErrPreparedArtifactCorrupt) != tc.corrupt {
				t.Fatalf("Prepare() error = %v, want corruption %t", err, tc.corrupt)
			}
			assertNothingPrepared(t, p)
			p.commandRecord, p.gitBinary, p.maxBundleBytes = nil, git, limit
			if _, err := p.Prepare(t.Context(), request); err != nil {
				t.Fatalf("retry after the failure: %v", err)
			}
		})
	}
}

func TestPrepareRefusesSourceBranchThatMoved(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	request := fixture.prepareRequest("publication-moved", "prepare-moved", RemoteRef{Absent: true})
	runTestGit(t, fixture.seed, fixedCommitEnvironment(), "commit", "--allow-empty", "-m", "advance source")
	runTestGit(t, fixture.seed, nil, "push", fixture.source.URL, "HEAD:"+request.SourceRef)
	p := newTestPublisher(t)
	if _, err := p.Prepare(t.Context(), request); !errors.Is(err, ErrSourceMoved) {
		t.Fatalf("Prepare() error = %v, want ErrSourceMoved", err)
	}
	assertNothingPrepared(t, p)
}

func TestPrepareDoesNotReplaceAnUnreadableReceipt(t *testing.T) {
	fixture := newRepositoryFixture(t, false)
	p := newTestPublisher(t)
	request := fixture.prepareRequest("publication-replay", "prepare-replay", RemoteRef{Absent: true})
	prepared, err := p.Prepare(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(filepath.Dir(prepared.BundlePath), preparedMetadataName)
	if err := os.WriteFile(receipt, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if replayed, err := p.Prepare(t.Context(), request); err == nil {
		t.Fatalf("replay = %#v, want an error", replayed)
	}
	if string(mustReadFile(t, receipt)) != "{" {
		t.Fatal("replay overwrote the receipt it could not read")
	}
}
