package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
)

func TestRepositoryMonitorCIEvidenceActionsJobLogTail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var blobAuthHeader string
	blobServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blobAuthHeader = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("2026-11-25T04:00:00.1234567Z line 1 ok\n2026-11-25T04:00:01.0000000Z password: |\n2026-11-25T04:00:01.0000001Z   super-secret-multiline-value\n2026-11-25T04:00:02.0000000Z line 2 secret=ghp_0123456789abcdefghijklmnopqrstuvwxyzAB\n\n2026-11-25T04:00:03.0000000Z FAIL TestFoo (0.01s)\n2026-11-25T04:00:03.0000001Z     foo_test.go:12: expected 2, got 1\n"))
	}))
	defer blobServer.Close()

	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/jobs/555/logs"):
			http.Redirect(w, r, blobServer.URL+"/signed-log", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer githubServer.Close()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = corev1alpha1.AddToScheme(scheme)
	monitor, secret := repositoryMonitorInventoryTestObjects("ci-job-logs")
	monitor.Spec.ForgeCredentialRef = &corev1.LocalObjectReference{Name: secret.Name}
	monitor.Spec.Repair.CIEvidence.Text = true
	monitor.Spec.Repair.CIEvidence.JobLogs = true

	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(monitor, secret).Build()
	r := &RepositoryMonitorReconciler{Client: cl, Scheme: scheme, GitHubAPIBaseURL: githubServer.URL}

	pr := repositoryMonitorPullRequest{Number: 12, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", BaseSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}
	failures := repositoryMonitorCIFailures{
		broke: true,
		introduced: []repositoryMonitorCIFailure{{
			id:         555,
			name:       "unit-tests",
			source:     "check_run:15368",
			appSlug:    "github-actions",
			headSHA:    pr.HeadSHA,
			status:     "completed",
			conclusion: "failure",
		}},
	}

	ev := r.repositoryMonitorCIEvidenceFor(ctx, monitor, "orka-agents/orka", pr, failures)
	if len(ev.Checks) != 1 {
		t.Fatalf("checks = %+v, want 1", ev.Checks)
	}
	if blobAuthHeader != "" {
		t.Fatalf("cross-origin redirect leaked Authorization header: %q", blobAuthHeader)
	}
	logTail := ev.Checks[0].LogTail
	if !strings.Contains(logTail, "FAIL TestFoo") || !strings.Contains(logTail, "foo_test.go:12") {
		t.Fatalf("expected failure lines in logTail, got:\n%s", logTail)
	}
	if strings.Contains(logTail, "ghp_0123456789") || strings.Contains(logTail, "super-secret-multiline-value") {
		t.Fatalf("secret token or multiline credential was not redacted in logTail:\n%s", logTail)
	}

	monitor.Spec.Repair.CIEvidence.JobLogs = false
	evOff := r.repositoryMonitorCIEvidenceFor(ctx, monitor, "orka-agents/orka", pr, failures)
	if len(evOff.Checks) != 1 || evOff.Checks[0].LogTail != "" {
		encoded, _ := json.Marshal(evOff)
		t.Fatalf("expected empty LogTail when jobLogs=false: %s", encoded)
	}
}

func TestRepositoryMonitorCIEvidenceLargeActionsJobLogTail(t *testing.T) {
	t.Parallel()
	line := "2026-11-25T04:00:00.0000000Z " + strings.Repeat("ok ", 30) + "\n"
	ending := "2026-11-25T04:00:03.0000000Z FAIL TestFoo (0.01s)\n"
	tests := []struct {
		name     string
		log      string
		wantTail bool
	}{
		{name: "over the tail window", log: strings.Repeat(line, (1<<20)/len(line)) + ending, wantTail: true},
		{name: "over the read limit", log: strings.Repeat(line, repositoryMonitorCIEvidenceJobLogMaxRead/len(line)+1) + ending},
		{name: "one line longer than the tail window", log: strings.Repeat("x", 1<<20)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(tt.log))
			}))
			defer server.Close()
			r := &RepositoryMonitorReconciler{}
			fetch := &repositoryMonitorEvidenceFetch{baseURL: server.URL, owner: "orka-agents", repo: "orka"}
			entry := &repositoryMonitorCheckEvidence{}
			r.repositoryMonitorAddActionsJobLogTail(context.Background(), fetch, 555, entry)
			if got := strings.HasSuffix(entry.LogTail, "FAIL TestFoo (0.01s)"); got != tt.wantTail {
				t.Fatalf("log tail ends with the failure = %v, want %v:\n%s", got, tt.wantTail, entry.LogTail)
			}
			if !tt.wantTail && entry.LogTail != "" {
				t.Fatalf("log tail = %q, want empty", entry.LogTail)
			}
			if !slices.Contains(entry.Truncated, repositoryMonitorEvidenceTruncatedFieldLogTail) {
				t.Fatalf("truncated = %v, want the log tail marked", entry.Truncated)
			}
		})
	}
}

func TestReadRepositoryMonitorLogTailKeepsWholeLines(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		log  string
		want string
		cut  bool
	}{
		{log: "", want: ""},
		{log: "a\nbcdef\n", want: "a\nbcdef\n"},
		{log: "aaaa\nbbbb\ncccc\n", want: "cccc\n", cut: true},
		{log: strings.Repeat("aaaa\n", 20) + "bbbb\n", want: "bbbb\n", cut: true},
	} {
		got, cut, err := readRepositoryMonitorLogTail(iotest.OneByteReader(strings.NewReader(tt.log)), 8, 1<<10)
		if err != nil || got != tt.want || cut != tt.cut {
			t.Fatalf("tail of %q = %q, cut %v, err %v; want %q, cut %v", tt.log, got, cut, err, tt.want, tt.cut)
		}
	}
	broken := io.MultiReader(strings.NewReader("line\n"), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, _, err := readRepositoryMonitorLogTail(broken, 8, 1<<10); err == nil {
		t.Fatal("a failed read must return an error")
	}
}
