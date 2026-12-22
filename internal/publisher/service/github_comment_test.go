package service

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/publisher"
)

func testCommentRequest() PullRequestCommentRequest {
	pr := githubTestIntent()
	return PullRequestCommentRequest{
		Metadata:       OperationMetadata{Namespace: testNamespace, TaskID: "task-one", OperationID: "op-one"},
		CredentialRef:  &CredentialReference{Name: "forge", Kind: CredentialForgeToken, Role: CredentialRoleForge},
		BaseRepository: pr.BaseRepository, HeadRepository: pr.HeadRepository, HeadRef: pr.HeadRef, ExpectedHeadOID: pr.ExpectedHeadOID,
		PullRequestNumber: 42, SessionUID: "session-one", Body: "Reviewed", MaxBytes: 256,
	}
}

type commentForge struct {
	limit      http.Header
	mu         sync.Mutex
	pr         githubPullRequest
	comments   []githubComment
	lostReply  bool
	moveHead   bool
	writes     []string
	status     int
	failRead   int
	readStatus int
	reads      int
}

func newCommentForge(t *testing.T) *commentForge {
	t.Helper()
	scenario := newGitHubPRTestScenario(t)
	return &commentForge{pr: githubTestPullRequest(scenario.base, scenario.head, 42, publisher.PullRequestOpen, githubTestSHA, "")}
}

func (f *commentForge) client(t *testing.T) *Client {
	t.Helper()
	return f.fixture(t).client
}

func (f *commentForge) fixture(t *testing.T) *serviceFixture {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+githubTestAuthorization {
			t.Error("unexpected authorization")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Method == http.MethodGet {
			f.reads++
			if f.reads == f.failRead {
				w.WriteHeader(f.readStatus)
				return
			}
		}
		const path = "/repos/acme/base"
		actor := githubCommentActor{ID: 7}
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			writeGitHubTestJSON(t, w, http.StatusOK, actor)
		case "GET " + path + "/pulls/42":
			writeGitHubTestJSON(t, w, http.StatusOK, f.pr)
		case "GET " + path + "/pulls":
			if r.URL.Query().Get("head") != "bot:orka-change" || r.URL.Query().Get("base") != "main" {
				t.Error("unexpected target query")
			}
			writeGitHubTestJSON(t, w, http.StatusOK, []githubPullRequest{f.pr})
		case "GET " + path + "/issues/42/comments":
			if r.URL.Query().Get("page") == "1" {
				w.Header().Set("Link", `<https://other.invalid>; rel="next"`)
				writeGitHubTestJSON(t, w, http.StatusOK, []githubComment{{ID: 999, User: githubCommentActor{ID: 8}, Body: "attacker\n\n" + testCommentRequest().marker(42)}})
				return
			}
			if f.moveHead {
				f.pr.Head.SHA = strings.Repeat("c", 40)
			}
			writeGitHubTestJSON(t, w, http.StatusOK, append([]githubComment{}, f.comments...))
		case "POST " + path + "/issues/42/comments", "PATCH " + path + "/issues/comments/99":
			f.writes = append(f.writes, r.Method)
			if f.status != 0 {
				for k := range f.limit {
					w.Header().Set(k, f.limit.Get(k))
				}
				writeGitHubTestJSON(t, w, f.status, map[string]string{"message": "private forge error"})
				return
			}
			var input struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				t.Error(err)
			}
			item := githubComment{ID: 99, User: actor, Body: input.Body, HTMLURL: f.pr.HTMLURL + "#issuecomment-99"}
			f.comments = []githubComment{item}
			if f.lostReply {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			code := http.StatusCreated
			if r.Method == http.MethodPatch {
				code = http.StatusOK
			}
			writeGitHubTestJSON(t, w, code, item)
		default:
			t.Error("unexpected forge request")
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	factory, err := NewGitHubPRReconcilerFactory(GitHubPRReconcilerFactoryConfig{APIBaseURL: server.URL, HTTPClient: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "forge"), []byte(githubTestAuthorization), 0600); err != nil {
		t.Fatal(err)
	}
	return newServiceFixtureWithOptions(t, factory, func(cfg *Config) { cfg.CredentialRoot = root })
}

func TestPublicationCommentFindsAcceptedWriteAfterLostReply(t *testing.T) {
	t.Parallel()
	f := newCommentForge(t)
	f.lostReply = true
	q := testCommentRequest()
	c := f.client(t)
	for _, state := range []string{"Posted", "Updated"} {
		q.Body = state
		q.Metadata.OperationID = "lost-" + state
		got, err := c.CommentPullRequest(t.Context(), q)
		if err != nil || got.State != state || got.CommentID != 99 {
			t.Fatalf("could not recover accepted %s: %v", state, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.writes, []string{"POST", "PATCH"}) {
		t.Fatal("duplicated ambiguous write")
	}
}

func TestPublicationCommentFakeForgeRoundTrip(t *testing.T) {
	t.Parallel()
	f := newCommentForge(t)
	c := f.client(t)
	caps, err := c.Capabilities(t.Context())
	if err != nil || !slices.Contains(caps.Operations, OperationPullRequestComment) {
		t.Fatal("missing comment capability", err)
	}
	q := testCommentRequest()
	q.Body = "First\r\nSecond"
	check := func(want string) {
		t.Helper()
		result, err := c.CommentPullRequest(t.Context(), q)
		if err != nil || result.State != want || result.CommentID != 99 || result.PullRequestNumber != 42 {
			t.Fatalf("comment receipt = %v, %v; want %s", result, err, want)
		}
	}
	check("Posted")
	check("Posted")
	c = f.client(t)
	check("Unchanged")
	q.Metadata.TaskID, q.Metadata.OperationID = "task-two", "op-two"
	q.Body = "Updated report"
	check("Updated")
	q.Metadata.TaskID, q.Metadata.OperationID = "task-three", "op-three"
	q.PullRequestNumber, q.BaseRef = 0, "refs/heads/main"
	check("Unchanged")
	f.mu.Lock()
	defer f.mu.Unlock()
	if !slices.Equal(f.writes, []string{"POST", "PATCH"}) || len(f.comments) != 1 || f.comments[0].Body != q.Body+"\n\n"+q.marker(42) {
		t.Fatalf("unexpected forge writes %v", f.writes)
	}
}

func TestPublicationCommentReadOnlyReceipt(t *testing.T) {
	t.Parallel()
	f := newCommentForge(t)
	fixture := f.fixture(t)
	ctx := t.Context()
	q := testCommentRequest()
	checkUnavailable := func(status int) {
		t.Helper()
		_, err := fixture.client.LookupCommentReceipt(ctx, q)
		if failure, ok := errors.AsType[*ClientError](err); !ok || failure.StatusCode != status {
			t.Fatalf("expected HTTP %d, got %v", status, err)
		}
	}
	checkUnavailable(http.StatusNotFound)
	if _, found, err := fixture.server.journal.readLocked(q.Metadata.OperationID); err != nil || found {
		t.Fatalf("lookup created a journal entry: %v", err)
	}
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := RequestDigest(http.MethodPost, PullRequestCommentPath, body)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.server.journal.begin(ctx, OperationPullRequestComment, q.Metadata, digest); err != nil {
		t.Fatal(err)
	}
	checkUnavailable(http.StatusNotFound)
	f.mu.Lock()
	if f.reads != 0 || len(f.writes) != 0 {
		t.Error("lookup touched the forge")
	}
	f.mu.Unlock()
	first, err := fixture.client.CommentPullRequest(ctx, q)
	if err != nil || first.State != "Posted" {
		t.Fatalf("comment did not commit: %v", err)
	}
	f.mu.Lock()
	reads := f.reads
	f.mu.Unlock()
	got, err := fixture.client.LookupCommentReceipt(ctx, q)
	if err != nil || got != first {
		t.Fatalf("lost receipt: %v", err)
	}
	q.Body += " changed"
	checkUnavailable(http.StatusConflict)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reads != reads || len(f.writes) != 1 {
		t.Fatal("receipt lookup attempted another forge operation")
	}
}

func TestPublicationCommentReplayAfterTargetChange(t *testing.T) {
	t.Parallel()
	q := testCommentRequest()
	match := githubComment{ID: 99, User: githubCommentActor{ID: 7}, Body: q.Body + "\n\n" + q.marker(42)}
	for _, tc := range []struct {
		name string
		edit func(*commentForge)
		want string
	}{
		{"head moved", func(f *commentForge) {
			f.pr.State = githubPullRequestStateOpen
			f.pr.Head.SHA = strings.Repeat("c", 40)
		}, "Unchanged"},
		{"closed", func(f *commentForge) { f.pr.State = "closed" }, "Unchanged"},
		{"author unavailable", func(f *commentForge) {
			f.pr.State = githubPullRequestStateOpen
			f.failRead, f.readStatus = 2, http.StatusNotFound
		}, commentOutcomeUnknown},
		{"comments unavailable", func(f *commentForge) {
			f.pr.State = githubPullRequestStateOpen
			f.failRead, f.readStatus = 3, http.StatusNotFound
		}, commentOutcomeUnknown},
		{"moved during replay", func(f *commentForge) {
			f.pr.State = githubPullRequestStateOpen
			f.comments = nil
			f.moveHead = true
		}, commentOutcomeUnknown},
		{"other author", func(f *commentForge) { f.comments[0].User.ID++ }, commentOutcomeUnknown},
		{"later edit", func(f *commentForge) { f.comments[0].Body = "changed " + f.comments[0].Body }, commentOutcomeUnknown},
		{"different URL", func(f *commentForge) { f.comments[0].HTMLURL = f.pr.HTMLURL + "#issuecomment-1" }, commentOutcomeUnknown},
		{"duplicate", func(f *commentForge) { f.comments = append(f.comments, f.comments[0]) }, commentOutcomeUnknown},
		{"wrong repository", func(f *commentForge) { f.pr.Base.Repo = f.pr.Head.Repo }, commentOutcomeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommentForge(t)
			f.pr.State = "closed"
			f.comments = []githubComment{match}
			f.comments[0].HTMLURL = f.pr.HTMLURL + "#issuecomment-99"
			tc.edit(f)
			fixture := f.fixture(t)
			data, err := json.Marshal(q)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := RequestDigest(http.MethodPost, PullRequestCommentPath, data)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := fixture.server.journal.begin(t.Context(), OperationPullRequestComment, q.Metadata, digest); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				got, err := fixture.client.CommentPullRequest(t.Context(), q)
				if err != nil || got.State != tc.want {
					t.Fatalf("comment state = %q, error = %v, want %s", got.State, err, tc.want)
				}
				if tc.want == "Unchanged" && (got.CommentID != 99 || got.PullRequestNumber != 42) || tc.want == commentOutcomeUnknown && got.CommentID != 0 {
					t.Fatal("incorrect comment identity")
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.writes) != 0 {
				t.Fatal("retry wrote to a changed pull request")
			}
		})
	}
}

func TestPublicationCommentRejectsUnsafeTargetsAndAmbiguousMarkers(t *testing.T) {
	t.Parallel()
	q := testCommentRequest()
	item := githubComment{User: githubCommentActor{ID: 7}, ID: 99, HTMLURL: "https://github.example/acme/base/pull/42#issuecomment-99", Body: "text\n\n" + q.marker(42)}
	for _, tc := range []struct {
		name, state string
		edit        func(*commentForge)
	}{
		{"move during pagination", "TargetMismatch", func(f *commentForge) { f.moveHead = true }},
		{"head moved", "TargetMismatch", func(f *commentForge) { f.pr.Head.SHA = strings.Repeat("b", 40) }},
		{"head repo", "TargetMismatch", func(f *commentForge) { f.pr.Head.Repo = f.pr.Base.Repo }},
		{"head branch", "TargetMismatch", func(f *commentForge) { f.pr.Head.Ref = "other" }},
		{"base repository", "TargetMismatch", func(f *commentForge) { f.pr.Base.Repo = f.pr.Head.Repo }},
		{"not open", "TargetMismatch", func(f *commentForge) { f.pr.State = "closed" }},
		{"wrong number", "TargetMismatch", func(f *commentForge) { f.pr.Number++ }},
		{"duplicate", "Refused", func(f *commentForge) { f.comments = []githubComment{item, item} }},
		{"malformed", "Refused", func(f *commentForge) { f.comments = []githubComment{item}; f.comments[0].Body += "more" }},
		{"foreign URL", "Refused", func(f *commentForge) {
			f.comments = []githubComment{item}
			f.comments[0].HTMLURL = "https://wrong.invalid"
		}},
		{"forge refusal", "Refused", func(f *commentForge) { f.status = http.StatusForbidden }},
		{"uncertain write", "OutcomeUnknown", func(f *commentForge) { f.status = http.StatusBadGateway }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCommentForge(t)
			tc.edit(f)
			result, err := f.client(t).CommentPullRequest(t.Context(), q)
			f.mu.Lock()
			defer f.mu.Unlock()
			if err != nil || result.State != tc.state || result.CommentID != 0 || (f.status == 0 && len(f.writes) != 0) {
				t.Fatalf("result=%v err=%v writes=%v", result, err, f.writes)
			}
		})
	}
}

func TestPublicationCommentMatchesCanonicalCaseFoldedRepository(t *testing.T) {
	t.Parallel()
	repo := githubTestRepository(101, "Acme/Project")
	expected, err := parseGitHubRepositoryIntent(publisher.Repository{Provider: githubProvider, ID: githubTestHost + "/acme/project", URL: repo.CloneURL}, "refs/heads/main")
	if err != nil || verifyGitHubRepository(expected, &repo) != nil {
		t.Fatal("case-folded repository identity did not match")
	}
	expected.repositoryID = githubTestHost + "/other/project"
	if verifyGitHubRepository(expected, &repo) == nil {
		t.Fatal("accepted a different repository identity")
	}
}

func TestPublicationCommentIdentityAndInputValidation(t *testing.T) {
	t.Parallel()
	q := testCommentRequest()
	other := q
	other.Metadata.TaskID = "other"
	if q.Identity(42) != other.Identity(42) || q.Identity(42) == q.Identity(43) {
		t.Fatal("identity must follow Session and pull request")
	}
	other.SessionUID = "different"
	if q.Identity(42) == other.Identity(42) {
		t.Fatal("Session identity collision")
	}
	other = q
	other.BaseRepository.ID = "different"
	if q.Identity(42) == other.Identity(42) {
		t.Fatal("repository collision")
	}
	other = q
	other.Metadata.TaskID = "other"
	q.SessionUID, other.SessionUID = "", ""
	if q.Identity(42) == other.Identity(42) {
		t.Fatal("standalone Task identity collision")
	}
	server := &Server{}
	for _, edit := range []func(*PullRequestCommentRequest){
		func(v *PullRequestCommentRequest) { v.CredentialRef = nil },
		func(v *PullRequestCommentRequest) { v.CredentialRef.Role = CredentialRoleTargetWrite },
		func(v *PullRequestCommentRequest) { v.Body = "forged " + v.marker(42) },
		func(v *PullRequestCommentRequest) { v.MaxBytes = 1 },
		func(v *PullRequestCommentRequest) { v.MaxBytes = MaxCommentBytes + 1 },
		func(v *PullRequestCommentRequest) { v.ExpectedHeadOID = "not-a-commit" },
		func(v *PullRequestCommentRequest) { v.PullRequestNumber = 0 },
		func(v *PullRequestCommentRequest) { v.HeadRef = "refs/tags/v1" },
	} {
		input := testCommentRequest()
		edit(&input)
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err = server.decodeComment(data); err == nil {
			t.Fatal("invalid comment accepted")
		}
	}
}

func TestPublicationCommentRetriesLookupWithSameOperation(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		for lookup := 1; lookup <= 5; lookup++ {
			f := newCommentForge(t)
			f.failRead, f.readStatus = lookup, status
			q := testCommentRequest()
			c := f.client(t)
			_, err := c.CommentPullRequest(t.Context(), q)
			if failure, ok := errors.AsType[*ClientError](err); !ok || !failure.Response.Retryable {
				t.Fatalf("lookup %d HTTP %d must be retryable: %v", lookup, status, err)
			}
			for range 2 {
				got, err := c.CommentPullRequest(t.Context(), q)
				if err != nil || got.State != "Posted" || got.CommentID != 99 {
					t.Fatalf("lookup %d replay: %v, %v", lookup, got, err)
				}
			}
			f.mu.Lock()
			one := slices.Equal(f.writes, []string{http.MethodPost})
			f.mu.Unlock()
			if !one {
				t.Fatal("lookup retry duplicated a comment")
			}
		}
	}
}

func TestPublicationCommentPermanentLookupRefusal(t *testing.T) {
	t.Parallel()
	f := newCommentForge(t)
	f.failRead, f.readStatus = 2, http.StatusForbidden
	c := f.client(t)
	for range 2 {
		got, err := c.CommentPullRequest(t.Context(), testCommentRequest())
		if err != nil || got.State != "Refused" {
			t.Fatalf("permanent refusal: %v, %v", got, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.writes) != 0 || f.reads != 2 {
		t.Fatal("permanent refusal was not journaled")
	}
}

func TestPublicationCommentAllowsEscapedBodyAtLimit(t *testing.T) {
	t.Parallel()
	f := newCommentForge(t)
	q := testCommentRequest()
	q.MaxBytes = MaxCommentBytes
	q.Body = strings.Repeat("&", q.TextLimit())
	c := f.client(t)
	got, err := c.CommentPullRequest(t.Context(), q)
	if err != nil || got.State != "Posted" {
		t.Fatalf("bounded escaped body rejected: %v, %v", got, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.comments) != 1 || f.comments[0].Body != q.Body+"\n\n"+q.marker(42) || len(f.comments[0].Body) != MaxCommentBytes {
		t.Fatal("comment or marker changed during encoding")
	}
}

func TestPublicationCommentRateLimitedWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		status     int
		key, value string
	}{
		{"retry after", http.StatusForbidden, "Retry-After", "7"},
		{"quota", http.StatusForbidden, "X-RateLimit-Remaining", "0"},
		{"rate limit", http.StatusTooManyRequests, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodPatch} {
				f := newCommentForge(t)
				q := testCommentRequest()
				f.status = tc.status
				if tc.key != "" {
					f.limit = http.Header{}
					f.limit.Set(tc.key, tc.value)
				}
				want := "Posted"
				if method == http.MethodPatch {
					f.comments = []githubComment{{ID: 99, User: githubCommentActor{ID: 7}, Body: "previous\n\n" + q.marker(42), HTMLURL: f.pr.HTMLURL + "#issuecomment-99"}}
					want = "Updated"
				}
				c := f.client(t)
				result, err := c.CommentPullRequest(t.Context(), q)
				failure, ok := errors.AsType[*ClientError](err)
				if !ok || !failure.Response.Retryable || failure.StatusCode != http.StatusTooManyRequests {
					t.Errorf("%s rate limit became terminal: state=%s err=%v", method, result.State, err)
					continue
				}
				expected := time.Minute
				if tc.key == "Retry-After" {
					expected = 7 * time.Second
				}
				if failure.RetryAfter != expected {
					t.Fatalf("got delay %v, want %v", failure.RetryAfter, expected)
				}
				f.mu.Lock()
				f.status = 0
				f.limit = nil
				f.mu.Unlock()
				for range 2 {
					got, err := c.CommentPullRequest(t.Context(), q)
					if err != nil || got.State != want || got.CommentID != 99 {
						t.Fatalf("%s retry: %s, %v", method, got.State, err)
					}
				}
				f.mu.Lock()
				matched := slices.Equal(f.writes, []string{method, method})
				f.mu.Unlock()
				if !matched {
					t.Fatal("unexpected writes after retry and replay")
				}
			}
		})
	}
}

func TestPublicationCommentRateLimitReset(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	h := http.Header{}
	h.Set("X-RateLimit-Remaining", "0")
	h.Set("X-RateLimit-Reset", "1120")
	h.Set("Retry-After", "30")
	if got := githubRateLimitSeconds(http.StatusForbidden, h, now); got != 120 {
		t.Fatalf("reset wait %d", got)
	}
	h.Del("Retry-After")
	h.Set("X-RateLimit-Reset", "bad")
	if got := githubRateLimitSeconds(http.StatusForbidden, h, now); got != 60 {
		t.Fatalf("fallback wait %d", got)
	}
	if got := githubRateLimitSeconds(http.StatusInternalServerError, h, now); got != 0 {
		t.Fatal("ambiguous response treated as rate limit")
	}
}

func TestPublicationCommentRechecksAfterRateLimit(t *testing.T) {
	t.Parallel()
	for _, moved := range []bool{false, true} {
		f := newCommentForge(t)
		q := testCommentRequest()
		f.status = http.StatusTooManyRequests
		c := f.client(t)
		if _, err := c.CommentPullRequest(t.Context(), q); err == nil {
			t.Fatal("limit recorded as terminal")
		}
		f.mu.Lock()
		f.status = 0
		expected := "Unchanged"
		if moved {
			f.pr.Head.SHA = strings.Repeat("c", 40)
			expected = commentOutcomeUnknown
		} else {
			f.comments = []githubComment{{ID: 99, User: githubCommentActor{ID: 7}, Body: q.Body + "\n\n" + q.marker(42), HTMLURL: f.pr.HTMLURL + "#issuecomment-99"}}
		}
		f.mu.Unlock()
		got, err := c.CommentPullRequest(t.Context(), q)
		f.mu.Lock()
		count := len(f.writes)
		f.mu.Unlock()
		if err != nil || got.State != expected || count != 1 {
			t.Fatalf("after throttle: %s %v writes %d", got.State, err, count)
		}
	}
}
