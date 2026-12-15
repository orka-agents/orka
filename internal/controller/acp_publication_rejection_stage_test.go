package controller

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/publisher"
	publisherservice "github.com/orka-agents/orka/internal/publisher/service"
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
	for _, err := range []error{
		unsafeDeltaClientError(""),
		unsafeDeltaClientError("internal/secret-dir/file.go"),
		&publisherservice.ClientError{StatusCode: 409, Response: publisherservice.ErrorResponse{Code: "source_moved", Message: "moved", Stage: "BaselineAddition"}},
		errors.New("workspace publisher transport failed"),
	} {
		reason := publicationPrepareFailureReason(err)
		if reason != "PublicationPrepareFailed" {
			t.Fatalf("publicationPrepareFailureReason(%v) = %q, want PublicationPrepareFailed", err, reason)
		}
		if strings.Contains(reason, "secret") {
			t.Fatalf("reason %q leaks publisher text", reason)
		}
	}
}
