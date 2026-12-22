package conformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/orka-agents/orka/internal/gateway/protocol"
)

func (target Target) validateCheckedReplies() error {
	if !target.CheckedReplies {
		return nil
	}
	if target.ReferenceFixtures {
		return errors.New("checked replies cannot be combined with reference fixtures")
	}
	if target.DeliveryFixture == nil {
		return errors.New("checked replies require an explicit delivery fixture")
	}
	if strings.TrimSpace(target.DeliveryFixture.ThreadID) == "" {
		return errors.New("checked replies require a delivery fixture with a thread")
	}
	return nil
}

func (target Target) verifyAudienceMode(capabilities protocol.Capabilities) error {
	if target.CheckedReplies && !capabilities.VerifiedAudience {
		return errors.New("checked replies require an adapter that advertises verifiedAudience")
	}
	if !target.CheckedReplies && capabilities.VerifiedAudience {
		return errors.New("adapter advertises verifiedAudience, which requires checked replies")
	}
	return nil
}

func (target Target) authorizedRequest(base protocol.DeliveryRequest) protocol.DeliveryRequest {
	if target.CheckedReplies {
		base.Metadata = map[string]string{protocol.ReplyGateMetadataKey: protocol.ReplyGateCheckedV1}
	}
	return base
}

func verifyUnstampedRefusal(ctx context.Context, client *http.Client, baseURL string, target Target, base protocol.DeliveryRequest) error {
	unstamped := base
	unstamped.DeliveryID = strings.TrimSuffix(base.DeliveryID, "-auth") + "-unstamped"
	unstamped.IdempotencyID = unstamped.DeliveryID
	unstamped.Metadata = nil
	body, err := json.Marshal(unstamped)
	if err != nil {
		return errors.New("missing reply gate probe could not be encoded")
	}
	responseBody, status, err := request(ctx, client, http.MethodPost, baseURL+"/v1/deliveries", target.AuthorizationValue, body)
	if err != nil {
		return errors.New(target.safeError("missing reply gate probe failed", err))
	}
	if containsCredential(responseBody, target.AuthorizationValue) {
		return errors.New("missing reply gate response contained sensitive data")
	}
	if permanentRefusalStatus(status) {
		return nil
	}
	if status != http.StatusOK {
		return fmt.Errorf("missing reply gate probe returned HTTP %d instead of a permanent refusal", status)
	}
	response, err := protocol.DecodeDeliveryResponse(responseBody)
	if err != nil || response.Status != protocol.DeliveryStatusNonRetryableError {
		return errors.New("adapter did not permanently refuse a delivery without the reply gate")
	}
	return nil
}

func permanentRefusalStatus(status int) bool {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestTimeout,
		http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	default:
		return status >= http.StatusBadRequest && status < http.StatusInternalServerError
	}
}
