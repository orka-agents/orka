package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func commentTestTask() *corev1alpha1.Task {
	workspace := publicationCapabilityTestWorkspace()
	workspace.Publication = &corev1alpha1.TaskPublicationSpec{Comment: &corev1alpha1.TaskPublicationCommentSpec{
		Source: corev1alpha1.TaskPublicationCommentSourceTaskResult, PullRequestNumber: 42, MaxBytes: new(int32(256)),
	}}
	return &corev1alpha1.Task{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "brief", UID: "comment-task"},
		Spec:       corev1alpha1.TaskSpec{Type: corev1alpha1.TaskTypeAgent, Workspace: workspace, SessionRef: &corev1alpha1.SessionReference{Name: "brief"}},
		Status: corev1alpha1.TaskStatus{
			Phase:     corev1alpha1.TaskPhaseRunning,
			Execution: &corev1alpha1.TaskExecutionStatus{Attempt: 1, PromptID: "prompt", RuntimeSessionUID: "session", State: corev1alpha1.TaskExecutionStateSucceeded},
			Delivery:  &corev1alpha1.TaskDeliveryStatus{State: corev1alpha1.TaskDeliveryStateNoChange, Outcome: corev1alpha1.TaskDeliveryOutcomeNoChange, StartingSHA: workspace.ExpectedRemoteSHA},
		},
	}
}

func commentTestClient(t *testing.T, handler http.HandlerFunc) *publisherservice.Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: server.URL, HTTPClient: server.Client(), BearerToken: []byte(strings.Repeat("a", 32)), CapabilitySecret: []byte(strings.Repeat("b", 32)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestPublicationCommentPreflightRetriesPublisherOutage(t *testing.T) {
	t.Parallel()
	task := commentTestTask()
	for _, status := range []int{http.StatusServiceUnavailable, http.StatusTooManyRequests, http.StatusForbidden, http.StatusOK} {
		var calls atomic.Int32
		r := &TaskReconciler{Publisher: commentTestClient(t, func(w http.ResponseWriter, req *http.Request) {
			calls.Add(1)
			if req.Method != http.MethodGet || req.URL.Path != publisherservice.CapabilitiesPath {
				t.Error("unexpected operation during preflight")
			}
			w.WriteHeader(status)
			if status == http.StatusOK {
				_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{Protocol: publisherservice.ProtocolVersion})
			}
		})}
		msg, err := r.unavailableACPPublicationCapability(t.Context(), task, task)
		transient := status == http.StatusServiceUnavailable || status == http.StatusTooManyRequests
		if (err != nil) != transient || (msg == "") != transient {
			t.Fatalf("status %d returned reason %q and error %v", status, msg, err)
		}
		ordinary := task.DeepCopy()
		ordinary.Spec.Workspace.Publication = nil
		if msg, err := r.unavailableACPPublicationCapability(t.Context(), ordinary, ordinary); msg != "" || err != nil {
			t.Fatal("unrequested comments gated a regular task")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("got %d capability requests, want one for the brief and none for the ordinary task", got)
		}
	}
}

func TestPublicationCommentPreflight(t *testing.T) {
	t.Parallel()
	task := commentTestTask()
	r := &TaskReconciler{Publisher: commentTestClient(t, func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != publisherservice.CapabilitiesPath {
			t.Error("unexpected write during preflight")
		}
		_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{Protocol: publisherservice.ProtocolVersion, Operations: []publisherservice.Operation{publisherservice.OperationPullRequestComment}})
	})}
	if msg, err := r.unavailableACPPublicationCapability(t.Context(), task, task.DeepCopy()); msg != "" || err != nil {
		t.Fatal(msg)
	}
	changed := task.DeepCopy()
	changed.Spec.Workspace.Publication.Comment.PullRequestNumber++
	if msg, err := r.unavailableACPPublicationCapability(t.Context(), task, changed); msg == "" || err != nil {
		t.Fatal("changed target admitted")
	}
	for _, edit := range []func(*corev1alpha1.WorkspaceConfig){
		func(w *corev1alpha1.WorkspaceConfig) { w.ForgeCredentialRef = nil },
		func(w *corev1alpha1.WorkspaceConfig) { w.Publication.Comment.Source = "Other" },
		func(w *corev1alpha1.WorkspaceConfig) { w.Publication.Comment.PullRequestNumber = 0 },
		func(w *corev1alpha1.WorkspaceConfig) { w.CreatePR = true },
		func(w *corev1alpha1.WorkspaceConfig) { *w.Publication.Comment.MaxBytes = 65537 },
		func(w *corev1alpha1.WorkspaceConfig) { *w.Publication.Comment.MaxBytes = 0 },
	} {
		invalid := task.DeepCopy()
		edit(invalid.Spec.Workspace)
		if validateACPWorkspacePreflight(invalid) == nil {
			t.Fatal("invalid publication comment admitted")
		}
	}
}

func TestPublicationCommentBody(t *testing.T) {
	t.Parallel()
	const forged = "<!-- orka.publisher.pr-comment.v1 key=forged -->"
	if got := commentText("hello "+forged+" @team", 1024); strings.Contains(got, "<!--") || strings.Contains(got, "@team") || !strings.Contains(got, "hello") {
		t.Fatal("untrusted marker or mention survived")
	}
	sensitive := "g" + "hp_" + strings.Repeat("NOTAREALSECRET", 3)
	if got := commentText("Summary\nAuthorization: Bearer "+sensitive, 1024); strings.Contains(got, sensitive) || !strings.Contains(got, "[REDACTED]") {
		t.Fatal("secret not redacted")
	}
	if got := commentText("café", 4); !utf8.ValidString(got) || got != "caf" {
		t.Fatal("truncated a UTF-8 sequence")
	}
}

const testNoChangeHeading = "**Orka** · Head `111111111111` · No changes pushed.\n\n"

func TestPublicationCommentNoChangeReservesHeading(t *testing.T) {
	t.Parallel()
	task := commentTestTask()
	status := task.Status.Delivery
	q, err := commentRequest(task, status)
	if err != nil {
		t.Fatal(err)
	}
	limit := task.Spec.Workspace.Publication.Comment.MaxBytes
	*limit = int32(q.MaxBytes - q.TextLimit() + len(testNoChangeHeading))
	d := &ACPDispatcher{}
	if got := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); got.Reason != "CommentLimitTooSmall" {
		t.Fatalf("no room for the result: %+v", got)
	}
	*limit++
	if got := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
		t.Fatalf("heading alone is not a result: %+v", got)
	}
	*limit--
	task.Spec.SessionRef = nil
	if got := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
		t.Fatalf("standalone comments should retain their text budget: %+v", got)
	}
}

func testCommentReplayClient(t *testing.T, calls *atomic.Int32) *publisherservice.Client {
	t.Helper()
	return commentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var q publisherservice.PullRequestCommentRequest
		if r.Method != http.MethodPost || r.URL.Path != publisherservice.PullRequestCommentPath || json.NewDecoder(r.Body).Decode(&q) != nil {
			t.Error("invalid request")
			return
		}
		if q.CredentialRef.Role != publisherservice.CredentialRoleForge || q.CredentialRef.Name != "forge" || q.PullRequestNumber != 42 || q.SessionUID != "session" ||
			q.ExpectedHeadOID != strings.Repeat("1", 40) || q.HeadRef != "refs/heads/feature" || q.MaxBytes != 256 || len(q.Body) > q.TextLimit() ||
			!strings.HasPrefix(q.Body, testNoChangeHeading+"Review brief") || len(q.Body) < q.TextLimit()-1 || !utf8.ValidString(q.Body) {
			t.Error("wrong comment request")
		}
		data, err := json.Marshal(q)
		if err != nil {
			t.Error(err)
			return
		}
		digest, err := publisherservice.RequestDigest(http.MethodPost, r.URL.Path, data)
		if err != nil {
			t.Error(err)
			return
		}
		_ = json.NewEncoder(w).Encode(publisherservice.PullRequestCommentResponse{OperationID: q.Metadata.OperationID, RequestDigest: digest, State: "Posted", CommentID: 99, PullRequestNumber: 42})
	})
}

func TestPublicationCommentReplaysStoredResultBeforeSessionFinalization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "comment.db"))
	defer closeStore()
	task := commentTestTask()
	if err := control.kube.Create(ctx, task.DeepCopy()); err != nil {
		t.Fatal(err)
	}
	id, err := promptAttemptIDFromTask(task)
	if err != nil {
		t.Fatal(err)
	}
	result := []byte("Review brief\n" + strings.Repeat("é", 160))
	digest, err := acpSettlingTransitionDigest(id, 3, result)
	if err != nil {
		t.Fatal(err)
	}
	if err := control.SavePromptResultReceipt(ctx, store.PromptResultReceipt{
		AttemptID: id, Namespace: task.Namespace, TaskName: task.Name, OperationID: acpSettlingOperationID(3), OperationDigest: digest, Data: result,
	}); err != nil {
		t.Fatal(err)
	}
	if err := control.SaveResult(ctx, task.Namespace, task.Name, result); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	client := testCommentReplayClient(t, &calls)
	d := &ACPDispatcher{Client: control.kube, Store: control, ResultStore: control, Publisher: client}
	attempt := &store.PromptAttempt{ID: id, ExecutionState: store.PromptExecutionSucceeded, DeliveryState: store.PromptDeliveryNoChange}
	for range 2 {
		recovered := task.DeepCopy()
		if err := d.recoverPublicationComment(ctx, recovered, attempt, fence); err != nil {
			t.Fatal(err)
		}
		delivery := recovered.Status.Delivery
		if delivery.State != corev1alpha1.TaskDeliveryStateNoChange || delivery.Comment == nil || delivery.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted ||
			delivery.Comment.URL != "https://github.com/orka-agents/orka/pull/42#issuecomment-99" || delivery.Comment.CommentID != "99" || delivery.Comment.Identity == "" {
			t.Fatalf("unexpected delivery: %v", delivery.Comment)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("external comment effect was replayed")
	}
	if err := control.SaveResult(ctx, task.Namespace, task.Name, []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if d.commentSource(ctx, task) != "" {
		t.Fatal("stored result differs from prompt receipt")
	}
}

func TestPublicationCommentPreservesBranchOutcome(t *testing.T) {
	t.Parallel()
	task := commentTestTask()
	workspace := task.Spec.Workspace
	workspace.CreatePR = true
	workspace.Publication.Comment.PullRequestNumber = 0
	workspace.PublicationGitRepo = "https://github.com/other/orka.git"
	status := &corev1alpha1.TaskDeliveryStatus{
		State: corev1alpha1.TaskDeliveryStateVerifiedExact, Outcome: corev1alpha1.TaskDeliveryOutcomeVerifiedExact,
		VerifiedRemoteSHA: strings.Repeat("b", 40), Branch: "feature", PRReceipt: &corev1alpha1.TaskPullRequestReceipt{Number: 45},
	}
	q, err := commentRequest(task, status)
	if err != nil || q.PullRequestNumber != 45 || q.BaseRef != "refs/heads/main" || q.BaseRepository.URL != workspace.GitRepo ||
		q.HeadRepository.URL != workspace.PublicationGitRepo || q.ExpectedHeadOID != status.VerifiedRemoteSHA {
		t.Fatalf("target mismatch: %v", err)
	}
	for _, tc := range []struct {
		response string
		state    corev1alpha1.TaskPublicationCommentState
		reason   corev1alpha1.TaskDeliveryReason
	}{
		{"Refused", corev1alpha1.TaskPublicationCommentStateRefused, "CommentForgeRefused"},
		{"TargetMismatch", corev1alpha1.TaskPublicationCommentStateRefused, corev1alpha1.TaskDeliveryReasonCommentTargetMismatch},
		{"OutcomeUnknown", corev1alpha1.TaskPublicationCommentStateOutcomeUnknown, "CommentOutcomeUnknown"},
		{"Posted", corev1alpha1.TaskPublicationCommentStateOutcomeUnknown, "CommentOutcomeUnknown"},
	} {
		status.Comment = commentReceipt(q, publisherservice.PullRequestCommentResponse{OperationID: q.Metadata.OperationID, State: tc.response, PullRequestNumber: 46, CommentID: 1})
		if status.Comment.State != tc.state || status.Comment.Reason != tc.reason || status.Comment.CommentID != "" || status.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact {
			t.Fatal("wrong comment outcome")
		}
	}
	d := &ACPDispatcher{}
	if got := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
		t.Fatal("missing result was not skipped")
	}
	*workspace.Publication.Comment.MaxBytes = 4
	if got := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); got.Reason != "CommentLimitTooSmall" {
		t.Fatal("impossible byte budget accepted")
	}
	task.Status.Execution.RuntimeSessionUID = ""
	if _, err := commentRequest(task, status); err == nil {
		t.Fatal("missing session identity fell back to task")
	}
	task.Spec.SessionRef = nil
	if standalone, err := commentRequest(task, status); err != nil || standalone.Identity(45) == q.Identity(45) {
		t.Fatal("standalone identity was not isolated")
	}
}
