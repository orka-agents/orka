package controller

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
	"github.com/orka-agents/orka/internal/store"
)

var taskDeliveryReasonPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._-]{0,127}$`)

func unsafeDeltaClientError(stage string) error {
	return fmt.Errorf("prepare publication: %w", &publisherservice.ClientError{StatusCode: 422, Response: publisherservice.ErrorResponse{
		Code: "unsafe_delta", Message: "workspace delta is unsafe or unsupported", Stage: stage,
	}})
}

func TestPublicationPrepareFailureReasonNamesEachRejectionStage(t *testing.T) {
	seen := make(map[string]bool)
	for _, stage := range publisher.DeltaRejectionStages() {
		err := unsafeDeltaClientError(string(stage))
		classified := classifyPublisherDeliveryError(publicationPrepareFailureReason(err), err)
		var deliveryErr *acpDeliveryError
		if !errors.As(classified, &deliveryErr) {
			t.Fatalf("classified error = %T, want acpDeliveryError", classified)
		}
		want := corev1alpha1.TaskDeliveryReason("UnsafeDelta" + string(stage))
		if deliveryErr.reason != want {
			t.Fatalf("reason = %q, want %q", deliveryErr.reason, want)
		}
		if !taskDeliveryReasonPattern.MatchString(string(deliveryErr.reason)) {
			t.Fatalf("reason %q does not satisfy the Task delivery reason schema", deliveryErr.reason)
		}
		if seen[string(deliveryErr.reason)] {
			t.Fatalf("reason %q is not unique", deliveryErr.reason)
		}
		seen[string(deliveryErr.reason)] = true
		if deliveryErr.state != corev1alpha1.TaskDeliveryStateDeliveryConflict || deliveryErr.message != err.Error() {
			t.Fatalf("delivery = %+v, want the unchanged conflict state and message", deliveryErr)
		}
	}
}

func TestPublicationPrepareFailureReasonFallsBackWithoutAKnownStage(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
	}{
		{unsafeDeltaClientError(""), "UnsafeDelta"},
		{unsafeDeltaClientError("internal/secret-dir/file.go"), "UnsafeDelta"},
		{&publisherservice.ClientError{StatusCode: 409, Response: publisherservice.ErrorResponse{Code: "source_moved", Message: "moved", Stage: "BaselineAddition"}}, "PublicationPrepareFailed"},
		{errors.New("workspace publisher transport failed"), "PublicationPrepareFailed"},
	} {
		reason := publicationPrepareFailureReason(test.err)
		if reason != test.want {
			t.Fatalf("publicationPrepareFailureReason(%v) = %q, want %q", test.err, reason, test.want)
		}
		if strings.Contains(reason, "secret") {
			t.Fatalf("reason %q leaks publisher text", reason)
		}
	}
}

func TestRecoveredPublicationPrepareKeepsUnclassifiedUnsafeDeltaCounted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	controlStore, fence := newBranchClaimReclamationStore(t)
	task := branchClaimReclamationTask("task-delta-rejected", "prompt-delta-rejected")
	workspace := &corev1alpha1.WorkspaceConfig{}
	attemptID := createTerminalBranchClaimReclamationAttempt(t, controlStore, fence, task, store.PromptDeliveryValidating)
	publication, _ := createStandaloneBranchClaimPublication(t, controlStore, fence, task, store.PublicationPreparing)
	publication.SourceRepositoryID = "github.com/orka/source"
	publication.SourceRef = strings.Repeat("b", 40)
	publication.SourceBaselineSHA = publication.SourceRef
	publication.PublicationCredentialRef = "publisher-credential"
	publication.ArtifactID = "rejected-delta"
	publication.ArtifactDigest = testControlDigestForDispatcher("rejected-delta")
	publication.ArtifactSizeBytes = 64
	publication.ArtifactMediaType = "application/vnd.orka.workspace-delta"
	publication.CommitIdentity = formatCommitIdentity(publisher.CommitAuthorName, publisher.CommitAuthorEmail)
	publication.CommitMessage = taskPublicationCommitMessage(task)
	publication.CommitTimestamp = time.Now().UTC()
	publication.RequestDigest = testControlDigestForDispatcher("publication-with-rejected-delta")
	publication, err := controlStore.CreatePublication(ctx, publication, fence)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != publisherservice.OperationPublicationPrepare.Path() {
			t.Errorf("unexpected Publisher request: %s %s", request.Method, request.URL.Path)
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = writer.Write([]byte(`{"code":"unsafe_delta","message":"workspace delta is unsafe or unsupported","retryable":false}`))
	}))
	t.Cleanup(server.Close)
	client, err := publisherservice.NewClient(publisherservice.ClientConfig{
		BaseURL: server.URL, BearerToken: []byte(strings.Repeat("b", 32)),
		CapabilitySecret: []byte(strings.Repeat("c", 32)), HTTPClient: server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	dispatcher := &ACPDispatcher{Store: controlStore, Publisher: client}
	updated, err := dispatcher.recoverPublicationPreparing(ctx, publication, persistedPublicationRecoveryContext{
		task: task, attemptID: attemptID, fence: fence, workspace: workspace,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.State != store.PublicationPreparationFailed || updated.TerminalReason != "UnsafeDelta" {
		t.Fatalf("recovered publication state=%q reason=%q", updated.State, updated.TerminalReason)
	}
	delta := harnessv2.WorkspaceDeltaDescriptor{Artifact: &harnessv2.ArtifactReference{Digest: publication.ArtifactDigest}}
	delivery := publicationTaskDeliveryStatus(workspace, harnessv2.WorkspaceBaseline{}, delta, updated, "test")
	task.Status.Phase = corev1alpha1.TaskPhaseFailed
	task.Status.Delivery = &delivery
	if delivery.Reason != "UnsafeDelta" || repositoryMonitorTaskRejectedBeforePublication(task) {
		t.Fatalf("recovered unsafe delta did not count toward the attempt budget: reason=%q", delivery.Reason)
	}
}
