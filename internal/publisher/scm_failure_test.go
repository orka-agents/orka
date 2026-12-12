package publisher

import (
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
)

func TestSCMFailureClassification(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		header http.Header
		err    error
		want   SCMFailure
	}{
		{name: "unauthorized", status: 401, want: AuthenticationRefused},
		{name: "forbidden", status: 403, want: PermissionDenied},
		{name: "not found", status: 404, want: RepositoryNotFound},
		{name: "throttled", status: 429, want: RateLimited},
		{name: "throttled forbidden", status: 403, header: http.Header{"Retry-After": {"60"}}, want: RateLimited},
		{name: "dial", err: &net.OpError{Op: "dial", Err: errors.New("transport diagnostic")}, want: Unreachable},
		{name: "server error", status: 500, want: UnknownSCMFailure},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ClassifySCMResponse(test.status, test.header, test.err); got != test.want || got.Message() == "" {
				t.Fatalf("failure = %q, want %q with a fixed message", got, test.want)
			}
		})
	}
	for _, test := range []struct {
		name   string
		stdout string
		stderr string
		want   SCMFailure
	}{
		{name: "stale lease", stdout: "!\trefs/heads/main:refs/heads/main\t[rejected] (stale info)\n", want: NonFastForward},
		{name: "non-fast-forward", stdout: "!\trefs/heads/main:refs/heads/main\t[rejected] (non-fast-forward)\n", want: NonFastForward},
		{name: "protected branch", stderr: "remote: error: GH006: Protected branch update failed for refs/heads/main.", want: ProtectedBranch},
		{name: "generic hook", stdout: "!\trefs/heads/main:refs/heads/main\t[remote rejected] (hook declined)\n", want: UnknownSCMFailure},
		{name: "git HTTP failure", stderr: "fatal: unable to access 'https://forge.example/repo': The requested URL returned error: 403", want: PermissionDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ClassifyGitFailure("push", test.stdout, test.stderr); got != test.want {
				t.Fatalf("failure = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSCMFailurePublishJournalReplay(t *testing.T) {
	for _, failure := range []SCMFailure{"", NonFastForward} {
		path := filepath.Join(t.TempDir(), "receipt.json")
		receipt := PublishReceipt{Outcome: PublishCASRejected, Failure: failure}
		if err := writeCanonicalDurable(path, publishJournal{Receipt: &receipt}); err != nil {
			t.Fatal(err)
		}
		journal, found, err := loadPublishJournal(path)
		if err != nil || !found || journal.Receipt == nil || journal.Receipt.Failure != failure || !errors.Is(publishReceiptError(*journal.Receipt), ErrCASRejected) {
			t.Fatalf("replay did not retain rejection with reason %q: %#v, %v", failure, journal.Receipt, err)
		}
	}
}
