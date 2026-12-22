package controller

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/labels"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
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
	publisherClient, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: server.URL, HTTPClient: server.Client(), BearerToken: []byte(strings.Repeat("a", 32)), CapabilitySecret: []byte(strings.Repeat("b", 32)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return publisherClient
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
	if got, clipped := commentText("review\x00complete", 1024); clipped || got != "review\uFFFDcomplete" {
		t.Fatal("comment contains an unsupported control or lost the surrounding text")
	}
	if got, clipped := commentText("review\x00complete", 8); !clipped || got != "review" {
		t.Fatal("comment split a replacement character at the byte limit")
	}
	const forged = "<!-- orka.publisher.pr-comment.v1 key=forged -->"
	if got, truncated := commentText("hello "+forged+" @team", 1024); truncated || strings.Contains(got, "<!--") || strings.Contains(got, "@team") || !strings.Contains(got, "hello") {
		t.Fatal("untrusted marker or mention survived")
	}
	sensitive := "g" + "hp_" + strings.Repeat("NOTAREALSECRET", 3)
	if got, _ := commentText("Summary\nAuthorization: Bearer "+sensitive, 1024); strings.Contains(got, sensitive) || !strings.Contains(got, "[REDACTED]") {
		t.Fatal("secret not redacted")
	}
	if got, truncated := commentText("café", 4); !truncated || !utf8.ValidString(got) || got != "caf" {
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
	if got, err := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); err != nil || got.Reason != "CommentLimitTooSmall" {
		t.Fatalf("no room for the result: %+v", got)
	}
	*limit++
	if got, err := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); err != nil || got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
		t.Fatalf("heading alone is not a result: %+v", got)
	}
	*limit--
	task.Spec.SessionRef = nil
	if got, err := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); err != nil || got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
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

func setupCommentDelivery(t *testing.T) (*controlTestStore, store.ControllerEpochFence, *corev1alpha1.Task) {
	t.Helper()
	ctx := t.Context()
	control, fence, closeStore := newACPSessionTestStore(t, filepath.Join(t.TempDir(), "comment.db"))
	t.Cleanup(closeStore)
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
	return control, fence, task
}

func TestPublicationCommentReplaysStoredResultBeforeSessionFinalization(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	publisherClient := testCommentReplayClient(t, &calls)
	d := &ACPDispatcher{Client: control.kube, Store: control, ResultStore: control, Publisher: publisherClient}
	id, err := promptAttemptIDFromTask(task)
	if err != nil {
		t.Fatal(err)
	}
	attempt := &store.PromptAttempt{ID: id, ExecutionState: store.PromptExecutionSucceeded, DeliveryState: store.PromptDeliveryNoChange}
	for range 2 {
		recovered := task.DeepCopy()
		if err := d.recoverPublicationComment(ctx, recovered, attempt, fence); err != nil {
			t.Fatal(err)
		}
		delivery := recovered.Status.Delivery
		if delivery.State != corev1alpha1.TaskDeliveryStateNoChange || delivery.Comment == nil || delivery.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted ||
			delivery.Comment.URL != "https://github.com/orka-agents/orka/pull/42#issuecomment-99" || delivery.Comment.CommentID != "99" || delivery.Comment.Identity == "" || !delivery.Comment.Truncated {
			t.Fatalf("unexpected delivery: %v", delivery.Comment)
		}
	}
	if calls.Load() != 1 {
		t.Fatal("external comment effect was replayed")
	}
	if err := control.SaveResult(ctx, task.Namespace, task.Name, []byte("changed")); err != nil {
		t.Fatal(err)
	}
	if value, err := d.commentSource(ctx, task); err != nil || value != "" {
		t.Fatal("stored result differs from prompt receipt")
	}
}

func TestPublicationCommentRecoversWithoutSource(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, mode := range []string{"replaced", "deleted", "never posted"} {
		t.Run(mode, func(t *testing.T) {
			control, fence, task := setupCommentDelivery(t)
			var calls atomic.Int32
			d := &ACPDispatcher{Client: control.kube, Store: control, ResultStore: control, Publisher: testCommentReplayClient(t, &calls)}
			var first *corev1alpha1.TaskPublicationCommentStatus
			var err error
			if mode != "never posted" {
				first, err = d.publishComment(ctx, task, fence, task.Status.Delivery)
				if err != nil || first == nil || first.CommentID != "99" || first.URL == "" || !first.Truncated {
					t.Fatalf("initial publication: %v, %v", first, err)
				}
			}
			if mode == "replaced" {
				err = control.SaveResult(ctx, task.Namespace, task.Name, []byte("changed"))
			} else {
				err = control.DeleteResult(ctx, task.Namespace, task.Name)
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := d.deliverPublicationComment(ctx, task, fence, task.Status.Delivery); err != nil {
				t.Fatal(err)
			}
			got := task.Status.Delivery.Comment
			if first == nil {
				if got == nil || got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable || calls.Load() != 0 {
					t.Fatalf("published without verified text: %v", got)
				}
				return
			}
			if got == nil || *got != *first || calls.Load() != 1 {
				t.Fatalf("lost committed receipt: %v, calls %d", got, calls.Load())
			}
			task.Spec.Workspace.Publication.Comment.PullRequestNumber++
			if got, err := d.publishComment(ctx, task, fence, task.Status.Delivery); !errors.Is(err, store.ErrConflict) || got != nil || calls.Load() != 1 {
				t.Fatal("reused a receipt after the target changed")
			}
		})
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
		status.Comment = commentReceipt(q, publisherservice.PullRequestCommentResponse{OperationID: q.Metadata.OperationID, State: tc.response, PullRequestNumber: 46, CommentID: 1}, false)
		if status.Comment.State != tc.state || status.Comment.Reason != tc.reason || status.Comment.CommentID != "" || status.Outcome != corev1alpha1.TaskDeliveryOutcomeVerifiedExact {
			t.Fatal("wrong comment outcome")
		}
	}
	d := &ACPDispatcher{}
	if got, err := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); err != nil || got.Reason != corev1alpha1.TaskDeliveryReasonCommentSourceUnavailable {
		t.Fatal("missing result was not skipped")
	}
	*workspace.Publication.Comment.MaxBytes = 4
	if got, err := d.publishComment(t.Context(), task, store.ControllerEpochFence{}, status); err != nil || got.Reason != "CommentLimitTooSmall" {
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

type commentReadFailure struct {
	*controlTestStore
	receipt bool
}

func (s commentReadFailure) GetPromptResultReceipt(ctx context.Context, id string) (*store.PromptResultReceipt, error) {
	if s.receipt {
		return nil, store.ErrNotReady
	}
	return s.controlTestStore.GetPromptResultReceipt(ctx, id)
}

func (s commentReadFailure) GetResult(context.Context, string, string) ([]byte, error) {
	return nil, store.ErrNotReady
}

func TestPublicationCommentStoreFailuresDoNotFinalize(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	d := &ACPDispatcher{Client: control.kube, APIReader: control.kube, Store: control, Publisher: testCommentReplayClient(t, &calls)}
	for _, receipt := range []bool{true, false} {
		d.ResultStore = commentReadFailure{control, receipt}
		if err := d.deliverPublicationComment(t.Context(), task, fence, task.Status.Delivery); !errors.Is(err, store.ErrNotReady) || task.Status.Delivery.Comment != nil || calls.Load() != 0 {
			t.Fatalf("failed read recorded a permanent outcome: %v", err)
		}
	}
	d.ResultStore = control
	if err := d.deliverPublicationComment(t.Context(), task, fence, task.Status.Delivery); err != nil || calls.Load() != 1 {
		t.Fatalf("recovered read: %v", err)
	}
}

type unavailableCommentReader struct{ client.Reader }

func (unavailableCommentReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return store.ErrNotReady
}

func TestPublicationCommentChecksLiveCancellation(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	d := &ACPDispatcher{Client: control.kube, APIReader: unavailableCommentReader{control.kube}, Store: control, ResultStore: control, Publisher: testCommentReplayClient(t, &calls)}
	if err := d.deliverPublicationComment(t.Context(), task, fence, task.Status.Delivery); err == nil || calls.Load() != 0 || task.Status.Delivery.Comment != nil {
		t.Fatal("lookup failure authorized a comment or ended delivery")
	}
	live := &corev1alpha1.Task{}
	if err := control.kube.Get(t.Context(), client.ObjectKeyFromObject(task), live); err != nil {
		t.Fatal(err)
	}
	live.Annotations = map[string]string{labels.AnnotationCancelRequested: "stop"}
	if err := control.kube.Update(t.Context(), live); err != nil {
		t.Fatal(err)
	}
	d.APIReader = control.kube
	if err := d.deliverPublicationComment(t.Context(), task, fence, task.Status.Delivery); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || task.Status.Delivery.Comment == nil || task.Status.Delivery.Comment.State != corev1alpha1.TaskPublicationCommentStateSkipped {
		t.Fatal("cancellation did not prevent a no-change comment")
	}
}

func TestPublicationCommentBeforeRecoveredFinalization(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	d := &ACPDispatcher{Client: control.kube, APIReader: control.kube, Store: control, ResultStore: control, Publisher: testCommentReplayClient(t, &calls)}
	e := task.Status.Execution
	e.RuntimeInstanceID = "runtime"
	e.RuntimeSessionGeneration = 1
	digest, err := taskScopedRuntimeSessionCleanupDigest(task.UID, e.Attempt, e.RuntimeInstanceID, e.RuntimeSessionUID, e.RuntimeSessionGeneration)
	if err != nil {
		t.Fatal(err)
	}
	e.RuntimeSessionCleanupDigest = digest
	id, err := promptAttemptIDFromTask(task)
	if err != nil {
		t.Fatal(err)
	}
	attempt := &store.PromptAttempt{ID: id, ExecutionState: store.PromptExecutionSucceeded, DeliveryState: store.PromptDeliveryNoChange}
	for range 2 {
		if err := d.finalizeRecoveredTerminalSession(t.Context(), task, attempt, fence); err != nil {
			t.Fatal(err)
		}
		if task.Status.Delivery.Comment == nil || task.Status.Delivery.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted || calls.Load() != 1 {
			t.Fatal("terminal settlement bypassed or repeated the brief")
		}
	}
}

func TestPublicationCommentRetriesInFlight(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	pub := commentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		var q publisherservice.PullRequestCommentRequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Metadata.OperationID != publicationOperationID(ACPCommentOperation, task) {
			t.Error("comment operation identity changed")
			return
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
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
	d := &ACPDispatcher{Client: control.kube, APIReader: control.kube, Store: control, ResultStore: control, Publisher: pub}
	if err := d.deliverPublicationComment(t.Context(), task, fence, task.Status.Delivery); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 || task.Status.Delivery.Comment == nil || task.Status.Delivery.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted {
		t.Fatalf("retryable publisher lookup finalized early: %v", task.Status.Delivery.Comment)
	}
}

func TestPublicationCommentAdmissionSharesProbeWithMerge(t *testing.T) {
	for _, base := range []string{"", strings.Repeat("2", 40)} {
		task := commentTestTask()
		task.Spec.Workspace.Ref = task.Spec.Workspace.ExpectedRemoteSHA
		task.Spec.Workspace.MergeSHA = base
		task.Status = corev1alpha1.TaskStatus{}
		if err := validateACPWorkspacePreflight(task); err != nil {
			t.Fatal(err)
		}
		frozen := task.DeepCopy()
		var calls atomic.Int32
		queue := &TaskReconciler{Publisher: commentTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			_ = json.NewEncoder(w).Encode(publisherservice.CapabilitiesResponse{
				Protocol: publisherservice.ProtocolVersion, BaseMerge: true,
				Operations: []publisherservice.Operation{publisherservice.OperationPullRequestComment},
			})
		})}
		check := func() {
			t.Helper()
			if reason, err := queue.unavailableACPPublicationCapability(t.Context(), frozen, task); err != nil || reason != "" {
				t.Fatalf("brief preflight: %s %v", reason, err)
			}
		}
		check()
		for _, state := range []corev1alpha1.TaskExecutionState{
			corev1alpha1.TaskExecutionStateQueued, corev1alpha1.TaskExecutionStateReserved,
		} {
			task.Status.Execution = &corev1alpha1.TaskExecutionStatus{State: state}
			for range 12 {
				check()
			}
		}
		task.Spec.Workspace.Publication.Comment.PullRequestNumber++
		if reason, err := queue.unavailableACPPublicationCapability(t.Context(), frozen, task); err != nil || reason == "" {
			t.Fatal("changed brief target was admitted")
		}
		if got := calls.Load(); got != 1 {
			t.Errorf("merge=%t made %d capability requests, want one", base != "", got)
		}
	}
}

func TestPublicationCommentReplaysAfterCancellation(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	ctx := t.Context()
	var calls atomic.Int32
	d := &ACPDispatcher{Client: control.kube, APIReader: control.kube, Store: control, ResultStore: control, Publisher: testCommentReplayClient(t, &calls)}
	first, err := d.publishComment(ctx, task, fence, task.Status.Delivery)
	if err != nil || first == nil || first.State != corev1alpha1.TaskPublicationCommentStatePosted {
		t.Fatalf("initial publication: %v, %v", first, err)
	}
	live := &corev1alpha1.Task{}
	if err := control.kube.Get(ctx, client.ObjectKeyFromObject(task), live); err != nil {
		t.Fatal(err)
	}
	live.Annotations = map[string]string{labels.AnnotationCancelRequested: "stop"}
	if err := control.kube.Update(ctx, live); err != nil {
		t.Fatal(err)
	}
	for _, recovered := range []*corev1alpha1.Task{task, live} {
		got, err := d.publishComment(ctx, recovered, fence, recovered.Status.Delivery)
		if err != nil || got == nil || *got != *first || !got.Truncated || got.CommentID != "99" || got.URL == "" || calls.Load() != 1 {
			t.Fatalf("lost committed receipt after cancellation: %v, %v, calls %d", got, err, calls.Load())
		}
	}
	*live.Spec.Workspace.Publication.Comment.MaxBytes -= 5
	if got, err := d.publishComment(ctx, live, fence, live.Status.Delivery); !errors.Is(err, store.ErrConflict) || got != nil || calls.Load() != 1 {
		t.Fatal("accepted a receipt for a different request")
	}
}

type commentFaultStore struct {
	*controlTestStore
	failAt store.ExternalEffectState
}

func (s *commentFaultStore) ReserveExternalEffect(ctx context.Context, req store.ReserveExternalEffectRequest) (*store.ExternalEffect, error) {
	if s.failAt == store.ExternalEffectPending {
		s.failAt = ""
		return nil, store.ErrNotReady
	}
	return s.controlTestStore.ReserveExternalEffect(ctx, req)
}

func (s *commentFaultStore) TransitionExternalEffect(ctx context.Context, tr store.ExternalEffectTransition) (*store.ExternalEffect, error) {
	if s.failAt == tr.NewState {
		s.failAt = ""
		return nil, store.ErrNotReady
	}
	return s.controlTestStore.TransitionExternalEffect(ctx, tr)
}

func TestPublicationCommentRetriesStoreFailure(t *testing.T) {
	t.Parallel()
	for _, state := range []store.ExternalEffectState{store.ExternalEffectPending, store.ExternalEffectInFlight, store.ExternalEffectFailed, store.ExternalEffectSucceeded} {
		t.Run(string(state), func(t *testing.T) {
			control, fence, task := setupCommentDelivery(t)
			fault := &commentFaultStore{controlTestStore: control, failAt: state}
			var calls atomic.Int32
			d := &ACPDispatcher{Client: control.kube, Store: fault, ResultStore: control, Publisher: testCommentReplayClient(t, &calls)}
			if state == store.ExternalEffectFailed {
				d.Publisher = commentTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(http.StatusForbidden)
				})
			}
			status := task.Status.Delivery
			err := d.deliverPublicationComment(t.Context(), task, fence, status)
			if !errors.Is(err, store.ErrNotReady) || status.Comment != nil || fault.failAt != "" {
				t.Fatalf("store failure became a terminal comment: %v, %v", status.Comment, err)
			}
			if state == store.ExternalEffectFailed || state == store.ExternalEffectSucceeded {
				if calls.Load() != 1 {
					t.Fatal("expected one publisher attempt before settlement failed")
				}
				return
			}
			if calls.Load() != 0 {
				t.Fatal("attempted publication before durable claim")
			}
			if err := d.deliverPublicationComment(t.Context(), task, fence, status); err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || status.Comment == nil || status.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted {
				t.Fatal("retry did not publish exactly once")
			}
		})
	}
}

func TestPublicationCommentRecoversAfterExpiredLease(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"confirmed", "missing", "wrong digest"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			control, fence, task := setupCommentDelivery(t)
			fault := &commentFaultStore{controlTestStore: control, failAt: store.ExternalEffectSucceeded}
			var writes, lookups atomic.Int32
			d := &ACPDispatcher{Client: control.kube, Store: fault, ResultStore: control, Publisher: testCommentReplayClient(t, &writes)}
			status := task.Status.Delivery
			if err := d.deliverPublicationComment(ctx, task, fence, status); !errors.Is(err, store.ErrNotReady) || writes.Load() != 1 || status.Comment != nil {
				t.Fatalf("expected publisher success before local interruption: %v", err)
			}
			identity := store.ExternalEffectIdentity{Kind: ACPCommentEffectKind, Namespace: task.Namespace, AggregateID: string(task.UID), OperationID: publicationOperationID(ACPCommentOperation, task)}
			if err := SettleExternalEffect(ctx, control, fence, identity, store.ExternalEffectOutcomeUnknown); err != nil {
				t.Fatal(err)
			}
			d.Publisher = commentTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != publisherservice.PullRequestCommentReceiptPath {
					t.Error("attempted another comment write")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				lookups.Add(1)
				var lookup struct {
					RequestDigest string `json:"requestDigest"`
				}
				if json.NewDecoder(r.Body).Decode(&lookup) != nil || lookup.RequestDigest == "" {
					t.Error("missing lookup digest")
				}
				switch mode {
				case "missing":
					w.WriteHeader(http.StatusNotFound)
					return
				case "wrong digest":
					lookup.RequestDigest = "sha256:" + strings.Repeat("0", 64)
				}
				_ = json.NewEncoder(w).Encode(publisherservice.PullRequestCommentResponse{OperationID: identity.OperationID, RequestDigest: lookup.RequestDigest, State: "Posted", CommentID: 99, PullRequestNumber: 42})
			})
			err := d.deliverPublicationComment(ctx, task, fence, status)
			if writes.Load() != 1 || lookups.Load() != 1 {
				t.Fatal("expected one write and one receipt lookup")
			}
			if mode == "wrong digest" {
				if err == nil || status.Comment != nil {
					t.Fatal("accepted a receipt for a different request")
				}
				return
			}
			if err != nil || status.Comment == nil {
				t.Fatalf("missing recovery status: %v", err)
			}
			if mode == "missing" {
				if status.Comment.State != corev1alpha1.TaskPublicationCommentStateOutcomeUnknown || status.Comment.CommentID != "" {
					t.Fatal("claimed success without a receipt")
				}
			} else if status.Comment.State != corev1alpha1.TaskPublicationCommentStatePosted || status.Comment.CommentID != "99" || status.Comment.URL == "" || !status.Comment.Truncated {
				t.Fatalf("lost publisher receipt: %v", status.Comment)
			}
		})
	}
}

func TestPublicationCommentReplaysPublisherRefusal(t *testing.T) {
	t.Parallel()
	control, fence, task := setupCommentDelivery(t)
	var calls atomic.Int32
	d := &ACPDispatcher{Client: control.kube, Store: control, ResultStore: control, Publisher: commentTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
	})}
	for range 2 {
		got, err := d.publishComment(t.Context(), task, fence, task.Status.Delivery)
		if err != nil || got == nil || got.State != corev1alpha1.TaskPublicationCommentStateRefused || got.Truncated || calls.Load() != 1 {
			t.Fatalf("publisher refusal: %v, %v, calls %d", got, err, calls.Load())
		}
	}
}
