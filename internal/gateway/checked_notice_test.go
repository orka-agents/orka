package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	corev1alpha1 "github.com/orka-agents/orka/api/v1alpha1"
	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

func requireCheckedNotice(t *testing.T, f *checkedDeliveryFixture, want string) {
	t.Helper()
	require.NoError(t, f.service.DeliverOnce(t.Context()))
	sends := f.adapter.Deliveries()
	require.Len(t, sends, 1)
	require.Equal(t, protocol.DeliveryKindError, sends[0].Kind)
	require.Equal(t, want, sends[0].Text)
	require.Equal(t, checkedDeliveryTestGateValue, sends[0].Metadata[checkedDeliveryTestGateKey])
	row, err := f.db.GetGatewayDelivery(t.Context(), "default", sends[0].DeliveryID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayDeliveryDelivered, row.State)
	for surface, value := range map[string]any{"adapter": sends, "outbox": row} {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), checkedDeliveryTestMarker, surface)
	}
}

func TestCheckedNoticeDeliversFailureCategories(t *testing.T) {
	unsafe := checkedDeliveryTestMarker + " @everyone <!channel> https://user:" + "sample@example.com/x "
	for name, tt := range map[string]struct {
		phase  corev1alpha1.TaskPhase
		status string
	}{
		"cancelled":     {corev1alpha1.TaskPhaseCancelled, ""},
		"misconfigured": {corev1alpha1.TaskPhaseFailed, "runtime configuration is invalid"},
		"quota":         {corev1alpha1.TaskPhaseFailed, "insufficient_quota"},
		"timeout":       {corev1alpha1.TaskPhaseFailed, "deadline exceeded"},
		"rate limit":    {corev1alpha1.TaskPhaseFailed, "rate limit"},
		"context":       {corev1alpha1.TaskPhaseFailed, "token limit"},
		"unknown":       {corev1alpha1.TaskPhaseFailed, "opaque failure"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCheckedDeliveryFixture(t)
			f.task.Status.Message = unsafe + tt.status
			want := terminalErrorText(tt.phase, f.task.Status.Message)
			require.NotEqual(t, heldReply, want)
			f.finish(t, tt.phase, "")
			requireCheckedNotice(t, f, want)
		})
	}
}

func TestCheckedNoticeDeliversDeletedTaskReason(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	require.NoError(t, f.service.Client.Delete(t.Context(), f.task))
	require.NoError(t, f.service.ProjectTerminals(t.Context()))
	requireCheckedNotice(t, f, "The linked task was deleted before a response could be delivered.")
}

func TestCheckedNoticeReplacesUnsafeExpiryReason(t *testing.T) {
	for name, reason := range checkedDeliveryUnsafeTexts() {
		t.Run(name, func(t *testing.T) {
			f := newCheckedDeliveryFixture(t)
			require.NoError(t, f.service.expireGatewayEvent(t.Context(), f.event, "", reason, time.Now().UTC(), false))
			requireCheckedNotice(t, f, heldReply)
			event, err := f.db.GetGatewayEvent(t.Context(), "default", f.event.ID)
			require.NoError(t, err)
			require.Equal(t, heldReply, event.StateMessage)
		})
	}
}

func TestCheckedNoticeSurvivesOperatorRetry(t *testing.T) {
	f := newCheckedDeliveryFixture(t)
	deliveryID := f.queue(t, protocol.DeliveryKindError)
	before, err := f.db.GetGatewayDelivery(t.Context(), "default", deliveryID)
	require.NoError(t, err)

	original := f.service.HTTPClient
	f.service.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{}`)),
		}, nil
	})}
	require.NoError(t, f.service.DeliverOnce(t.Context()))
	f.requireNotSent(t, deliveryID)

	f.service.HTTPClient = original
	retried, err := f.service.RetryDelivery(t.Context(), "default", deliveryID)
	require.NoError(t, err)
	require.Equal(t, store.GatewayDeliveryPending, retried.State)
	requireCheckedNotice(t, f, before.Text)
	require.Equal(t, deliveryID, f.adapter.Deliveries()[0].DeliveryID)
}

func TestCheckedReplyRefusesIndirectEmbeds(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"bare attribute first":    `<img hidden src="https://example.com/x.png">`,
		"numbered attribute":      `<img data-1="a" src="https://example.com/x.png">`,
		"slash separator":         "<img/src=https://example.com/x.png>",
		"encoded tag":             "&lt;img hidden src=https://example.com/x.png&gt;",
		"image then definition":   "![chart]\n\n[chart]: https://example.com/x.png",
		"definition then image":   "[chart]: <https://example.com/x.png>\n\n![chart]",
		"scheme-less definition":  "![chart]\n[chart]: //example.com/x.png",
		"definition on next line": "![chart]\n[chart]:\n  https://example.com/x.png",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, checkedReplyAllowed(text))
		})
	}
}

func TestCheckedReplyKeepsTextNearEmbeds(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"fallback":        heldReply,
		"citation":        "The limit is 100 [1].\n\n[1]: https://example.com/docs",
		"negated list":    "Use `if (![open, closed].includes(state)) return`.",
		"comparison":      "Keep x <a and b> y in that order.",
		"code comparison": "The loop is `for (i = 0; i <b && ok == true; i++)` and then a > b.",
		"log prefix":      "![0] is false.\n[INFO]: error: retry later",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.True(t, checkedReplyAllowed(text))
		})
	}
}
