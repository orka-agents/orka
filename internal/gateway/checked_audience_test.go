package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/orka-agents/orka/internal/store"
)

const (
	audienceTestUnconfirmed = "adapter did not confirm checked delivery"
	audienceTestChanged     = "room audience changed"
	audienceTestUnavailable = "room audience is unavailable"
	audienceTestRejected    = "room rejected the message"
)

type audienceTestAdapter struct {
	omitMessage  bool
	pinned       []string
	members      []string
	unreadable   bool
	rejectNext   bool
	loseResponse bool
	checks       int
	requests     []protocol.DeliveryRequest
	sends        []protocol.DeliveryRequest
	receipts     map[string]protocol.DeliveryResponse
}

func (a *audienceTestAdapter) join() {
	a.members = append(a.members, "guest-1")
}

func (a *audienceTestAdapter) RoundTrip(request *http.Request) (*http.Response, error) {
	var delivery protocol.DeliveryRequest
	if err := json.NewDecoder(request.Body).Decode(&delivery); err != nil {
		return nil, err
	}
	a.requests = append(a.requests, delivery)
	receipt := a.deliver(delivery)
	if a.omitMessage {
		receipt.Message = ""
	}
	if a.loseResponse {
		a.loseResponse = false
		return nil, errors.New("connection lost")
	}
	body, err := json.Marshal(receipt)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body))}, nil
}

func (a *audienceTestAdapter) deliver(delivery protocol.DeliveryRequest) protocol.DeliveryResponse {
	if receipt, ok := a.receipts[delivery.DeliveryID]; ok {
		return receipt
	}
	if delivery.Metadata[checkedDeliveryTestGateKey] != checkedDeliveryTestGateValue {
		return protocol.DeliveryResponse{Status: protocol.DeliveryStatusNonRetryableError, Message: "reply gate is missing"}
	}
	a.checks++
	if a.unreadable {
		return protocol.DeliveryResponse{Status: protocol.DeliveryStatusRetryableError, Message: audienceTestUnavailable}
	}
	if !slices.Equal(a.members, a.pinned) {
		return protocol.DeliveryResponse{Status: protocol.DeliveryStatusNonRetryableError, Message: audienceTestChanged}
	}
	if a.rejectNext {
		a.rejectNext = false
		return protocol.DeliveryResponse{Status: protocol.DeliveryStatusRetryableError, Message: audienceTestRejected}
	}
	a.sends = append(a.sends, delivery)
	receipt := protocol.DeliveryResponse{Status: protocol.DeliveryStatusDelivered, ProviderMessageID: "room:" + delivery.DeliveryID}
	a.receipts[delivery.DeliveryID] = receipt
	return receipt
}

func newAudienceTestFixture(t *testing.T) (*gatewayRestartFixture, *audienceTestAdapter) {
	t.Helper()
	s, _, adapter := newCheckedDeliveryService(t)
	room := &audienceTestAdapter{
		pinned:   []string{"user-1", "user-2"},
		members:  []string{"user-1", "user-2"},
		receipts: map[string]protocol.DeliveryResponse{},
	}
	f := &gatewayRestartFixture{
		checkedDeliveryFixture: &checkedDeliveryFixture{service: s, adapter: adapter},
		path:                   filepath.Join(t.TempDir(), "orka.db"),
		adapterClient:          &http.Client{Transport: room},
	}
	f.open(t)
	startRoomTurn(t, f.checkedDeliveryFixture)
	return f, room
}

func (f *gatewayRestartFixture) attempt(t *testing.T, id string) *store.GatewayDelivery {
	t.Helper()
	row, err := f.db.GetGatewayDelivery(t.Context(), "default", id)
	require.NoError(t, err)
	f.service.DeliveryStore = fixedClaimTimeStore{f.db, row.NextAttemptAt.Add(time.Second)}
	require.NoError(t, f.service.DeliverOnce(t.Context()))
	row, err = f.db.GetGatewayDelivery(t.Context(), "default", id)
	require.NoError(t, err)
	return row
}

func TestCheckedAudienceIsVerifiedByAdapterOnEveryAttempt(t *testing.T) {
	for _, tt := range []struct {
		name       string
		first      func(*audienceTestAdapter)
		firstError string
		second     func(*audienceTestAdapter)
		wantState  store.GatewayDeliveryState
		wantError  string
		wantSends  int
		wantChecks int
	}{
		{
			name:       "audience unchanged after rejection",
			first:      func(a *audienceTestAdapter) { a.rejectNext = true },
			firstError: audienceTestUnconfirmed,
			second:     func(*audienceTestAdapter) {},
			wantState:  store.GatewayDeliveryDelivered, wantSends: 1, wantChecks: 2,
		},
		{
			name:       "reader joins after rejection",
			first:      func(a *audienceTestAdapter) { a.rejectNext = true },
			firstError: audienceTestUnconfirmed,
			second:     func(a *audienceTestAdapter) { a.join() },
			wantState:  store.GatewayDeliveryDeadLettered, wantError: audienceTestUnconfirmed, wantChecks: 2,
		},
		{
			name:       "audience unreadable after rejection",
			first:      func(a *audienceTestAdapter) { a.rejectNext = true },
			firstError: audienceTestUnconfirmed,
			second:     func(a *audienceTestAdapter) { a.unreadable = true },
			wantState:  store.GatewayDeliveryRetryScheduled, wantError: audienceTestUnconfirmed, wantChecks: 2,
		},
		{
			name:       "audience readable again",
			first:      func(a *audienceTestAdapter) { a.unreadable = true },
			firstError: audienceTestUnconfirmed,
			second:     func(a *audienceTestAdapter) { a.unreadable = false },
			wantState:  store.GatewayDeliveryDelivered, wantSends: 1, wantChecks: 2,
		},
		{
			name:       "reader joins after lost response",
			first:      func(a *audienceTestAdapter) { a.loseResponse = true },
			firstError: "adapter request failed",
			second:     func(a *audienceTestAdapter) { a.join() },
			wantState:  store.GatewayDeliveryDelivered, wantSends: 1, wantChecks: 1,
		},
	} {
		for _, kind := range []string{protocol.DeliveryKindMessage, protocol.DeliveryKindFinal, protocol.DeliveryKindError} {
			t.Run(tt.name+"/"+kind, func(t *testing.T) {
				f, room := newAudienceTestFixture(t)
				id := f.queue(t, kind)
				tt.first(room)
				row := f.attempt(t, id)
				require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
				require.Equal(t, tt.firstError, row.LastError)

				f.restart(t)
				tt.second(room)
				row = f.attempt(t, id)
				require.Equal(t, tt.wantState, row.State)
				require.Equal(t, tt.wantError, row.LastError)
				require.Equal(t, 2, row.AttemptCount)
				require.Len(t, room.sends, tt.wantSends)
				require.Equal(t, tt.wantChecks, room.checks)
				require.Len(t, room.requests, 2)
				require.Equal(t, id, room.requests[0].DeliveryID)
				require.Equal(t, kind, room.requests[0].Kind)
				require.Equal(t, room.requests[0], room.requests[1])
			})
		}
	}
}

func TestCheckedAudienceIsVerifiedByAdapterOnOperatorRetry(t *testing.T) {
	for _, kind := range []string{protocol.DeliveryKindMessage, protocol.DeliveryKindFinal} {
		t.Run(kind, func(t *testing.T) {
			f, room := newAudienceTestFixture(t)
			id := f.queue(t, kind)
			room.join()
			for want := 1; want <= 2; want++ {
				row := f.attempt(t, id)
				require.Equal(t, store.GatewayDeliveryDeadLettered, row.State)
				require.Equal(t, audienceTestUnconfirmed, row.LastError)
				require.Equal(t, want, room.checks)
				require.Empty(t, room.sends)
				if want == 1 {
					_, err := f.service.RetryDelivery(t.Context(), "default", id)
					require.NoError(t, err)
				}
			}
		})
	}
}

func TestCheckedAudienceChangeStopsLaterReplies(t *testing.T) {
	f, room := newAudienceTestFixture(t)
	interim := f.queue(t, protocol.DeliveryKindMessage)
	require.Equal(t, store.GatewayDeliveryDelivered, f.attempt(t, interim).State)

	room.join()
	final := f.queue(t, protocol.DeliveryKindFinal)
	row := f.attempt(t, final)
	require.Equal(t, store.GatewayDeliveryDeadLettered, row.State)
	require.Equal(t, audienceTestUnconfirmed, row.LastError)
	require.Equal(t, 2, room.checks)
	require.Len(t, room.sends, 1)
	require.Equal(t, interim, room.sends[0].DeliveryID)
}

func TestCheckedAudienceRecordsTerminalErrorWithoutAdapterMessage(t *testing.T) {
	f, room := newAudienceTestFixture(t)
	room.omitMessage = true
	id := f.queue(t, protocol.DeliveryKindMessage)
	room.join()
	row := f.attempt(t, id)
	require.Equal(t, store.GatewayDeliveryDeadLettered, row.State)
	require.Equal(t, audienceTestUnconfirmed, row.LastError)
	require.Empty(t, room.sends)
}

func TestCheckedAudienceRecordsRetryWithoutAdapterMessage(t *testing.T) {
	f, room := newAudienceTestFixture(t)
	room.omitMessage = true
	room.unreadable = true
	id := f.queue(t, protocol.DeliveryKindMessage)
	row := f.attempt(t, id)
	require.Equal(t, store.GatewayDeliveryRetryScheduled, row.State)
	require.Equal(t, audienceTestUnconfirmed, row.LastError)
	require.Empty(t, room.sends)
}

func TestDeliveryErrorMessageKeepsAdapterTextOnlyForUncheckedDeliveries(t *testing.T) {
	result := &protocol.DeliveryResponse{Message: "private adapter detail"}
	require.Equal(t, result.Message, deliveryErrorMessage(result, protocol.DeliveryRequest{}))
	request := protocol.DeliveryRequest{Metadata: map[string]string{
		protocol.ReplyGateMetadataKey: protocol.ReplyGateCheckedV1,
	}}
	require.Equal(t, audienceTestUnconfirmed, deliveryErrorMessage(result, request))
}
