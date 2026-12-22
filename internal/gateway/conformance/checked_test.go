package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/gateway/protocol"
)

type checkedStubRequest struct {
	auth     string
	delivery protocol.DeliveryRequest
}

type checkedStub struct {
	requests []checkedStubRequest
	sends    []protocol.DeliveryRequest
	receipts map[string]protocol.DeliveryResponse
	override func(http.ResponseWriter, protocol.DeliveryRequest) bool
}

func newCheckedStub(t *testing.T, verified, interim bool) (*checkedStub, Target) {
	t.Helper()
	stub := &checkedStub{receipts: map[string]protocol.DeliveryResponse{}}
	caps := defaultCapabilities()
	caps.Capabilities.VerifiedAudience = verified
	caps.Capabilities.InterimDelivery = interim
	handler := testAdapterHandler("test-auth", caps, stub.deliver)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/deliveries" {
			body, _ := io.ReadAll(r.Body)
			recorded := checkedStubRequest{auth: r.Header.Get("Authorization")}
			if err := json.Unmarshal(body, &recorded.delivery); err != nil {
				t.Error("invalid wire JSON")
			}
			stub.requests = append(stub.requests, recorded)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	fixture := testDeliveryFixture()
	return stub, Target{
		BaseURL: server.URL, AuthorizationValue: "test-auth", HTTPClient: server.Client(),
		DeliveryFixture: &fixture, CheckedReplies: true,
	}
}

func (s *checkedStub) deliver(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var delivery protocol.DeliveryRequest
	if len(body) > protocol.MaxHTTPBodyBytes || json.Unmarshal(body, &delivery) != nil || protocol.ValidateDeliveryRequest(&delivery) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if s.override != nil && s.override(w, delivery) {
		return
	}
	if delivery.Metadata[protocol.ReplyGateMetadataKey] != protocol.ReplyGateCheckedV1 {
		writeTestJSON(w, http.StatusOK, protocol.DeliveryResponse{Status: protocol.DeliveryStatusNonRetryableError})
		return
	}
	receipt, exists := s.receipts[delivery.DeliveryID]
	if !exists {
		s.sends = append(s.sends, delivery)
		receipt = protocol.DeliveryResponse{Status: protocol.DeliveryStatusDelivered, ProviderMessageID: "provider:" + delivery.DeliveryID}
		s.receipts[delivery.DeliveryID] = receipt
	}
	writeTestJSON(w, http.StatusOK, receipt)
}

func (s *checkedStub) suffixes() []string {
	if len(s.requests) == 0 {
		return nil
	}
	prefix := strings.TrimSuffix(s.requests[0].delivery.DeliveryID, "auth")
	suffixes := make([]string, 0, len(s.requests))
	for _, recorded := range s.requests {
		suffixes = append(suffixes, strings.TrimPrefix(recorded.delivery.DeliveryID, prefix))
	}
	return suffixes
}

func TestCheckCheckedRepliesSequence(t *testing.T) {
	for _, tt := range []struct {
		name         string
		interim      bool
		wantSuffixes []string
		wantKinds    []string
	}{
		{
			name:         "final only",
			wantSuffixes: []string{"auth", "auth", "unstamped", "size-text", "size-body", "idempotency", "idempotency"},
			wantKinds:    []string{"final"},
		},
		{
			name: "interim", interim: true,
			wantSuffixes: []string{
				"auth", "auth", "unstamped", "size-text", "size-body",
				"message-size", "message-1", "message-1", "message-2", "idempotency", "idempotency", "message-1",
			},
			wantKinds: []string{"message", "message", "final"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stub, target := newCheckedStub(t, true, tt.interim)
			result := Check(t.Context(), target)
			if !result.Passed {
				t.Fatalf("Check() failed: %s", result.Message)
			}
			if got := stub.suffixes(); !reflect.DeepEqual(got, tt.wantSuffixes) {
				t.Fatalf("delivery sequence = %v, want %v", got, tt.wantSuffixes)
			}
			stamp := map[string]string{protocol.ReplyGateMetadataKey: protocol.ReplyGateCheckedV1}
			seen := map[string]protocol.DeliveryRequest{}
			for index, recorded := range stub.requests {
				delivery := recorded.delivery
				wantStamp := !strings.HasSuffix(delivery.DeliveryID, "-unstamped")
				if wantStamp && !reflect.DeepEqual(delivery.Metadata, stamp) {
					t.Errorf("probe %d metadata = %v", index, delivery.Metadata)
				}
				if !wantStamp && delivery.Metadata != nil {
					t.Errorf("probe %d unexpectedly carried metadata", index)
				}
				if (recorded.auth == "Bearer test-auth") != (index >= 2) {
					t.Errorf("probe %d used the wrong authentication", index)
				}
				if delivery.DeliveryID != delivery.IdempotencyID || delivery.ThreadID != target.DeliveryFixture.ThreadID ||
					delivery.OriginatingEvent != target.DeliveryFixture.OriginatingEventID {
					t.Errorf("probe %d changed identity or route", index)
				}
				if previous, exists := seen[delivery.DeliveryID]; exists && !reflect.DeepEqual(previous, delivery) {
					t.Errorf("probe %d reused an ID for a different delivery", index)
				}
				seen[delivery.DeliveryID] = delivery
			}
			kinds := make([]string, 0, len(stub.sends))
			for _, delivery := range stub.sends {
				kinds = append(kinds, delivery.Kind)
			}
			if !reflect.DeepEqual(kinds, tt.wantKinds) {
				t.Fatalf("provider sends = %v, want %v", kinds, tt.wantKinds)
			}
		})
	}
}

func TestCheckCheckedRepliesUsesFreshIDs(t *testing.T) {
	stub, target := newCheckedStub(t, true, false)
	for range 2 {
		if result := Check(t.Context(), target); !result.Passed {
			t.Fatalf("Check() failed: %s", result.Message)
		}
	}
	if len(stub.requests) != 14 || len(stub.sends) != 2 {
		t.Fatalf("requests = %d, sends = %d, want 14 and 2", len(stub.requests), len(stub.sends))
	}
	for index := range 7 {
		if stub.requests[index].delivery.DeliveryID == stub.requests[index+7].delivery.DeliveryID {
			t.Errorf("probe %d reused an ID across runs", index)
		}
	}
}

func TestCheckCheckedRepliesRejectsConfigurationBeforeNetwork(t *testing.T) {
	for name, mutate := range map[string]func(*Target){
		"missing fixture":              func(target *Target) { target.DeliveryFixture = nil },
		"missing thread":               func(target *Target) { target.DeliveryFixture.ThreadID = "" },
		"blank thread":                 func(target *Target) { target.DeliveryFixture.ThreadID = " \t" },
		"reference fixtures":           func(target *Target) { target.ReferenceFixtures = true },
		"reference fixtures, no route": func(target *Target) { target.ReferenceFixtures, target.DeliveryFixture = true, nil },
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			fixture := testDeliveryFixture()
			target := Target{
				BaseURL: "https://adapter.invalid", AuthorizationValue: "test-auth", CheckedReplies: true, DeliveryFixture: &fixture,
				HTTPClient: &http.Client{Transport: fixtureRoundTripper(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, errors.New("network must not be used")
				})},
			}
			mutate(&target)
			result := Check(t.Context(), target)
			if result.Passed || !strings.Contains(result.Message, "checked replies") {
				t.Errorf("Check() = %t %q, want a configuration refusal", result.Passed, result.Message)
			}
			if calls != 0 {
				t.Errorf("made %d network calls before refusal", calls)
			}
		})
	}
}

func TestCheckAudienceMismatchSendsNoDeliveries(t *testing.T) {
	for _, checked := range []bool{false, true} {
		for _, withFixture := range []bool{false, true} {
			if checked && !withFixture {
				continue
			}
			t.Run(map[bool]string{false: "legacy", true: "checked"}[checked]+map[bool]string{false: "/default", true: "/fixture"}[withFixture], func(t *testing.T) {
				stub, target := newCheckedStub(t, !checked, true)
				target.CheckedReplies = checked
				if !withFixture {
					target.DeliveryFixture = nil
				}
				result := Check(t.Context(), target)
				if result.Passed || !strings.Contains(result.Message, "verifiedAudience") || result.Capabilities == nil {
					t.Fatalf("Check() = %t %q, want an audience mismatch", result.Passed, result.Message)
				}
				if len(stub.requests) != 0 {
					t.Fatalf("mismatch made %d delivery requests, want 0", len(stub.requests))
				}
			})
		}
	}
}

func TestCheckCheckedRepliesRequiresPermanentUnstampedRefusal(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		response   protocol.DeliveryResponse
		wantPassed bool
	}{
		{"permanent result", http.StatusOK, protocol.DeliveryResponse{Status: protocol.DeliveryStatusNonRetryableError}, true},
		{"bad request", http.StatusBadRequest, protocol.DeliveryResponse{}, true},
		{"unprocessable", http.StatusUnprocessableEntity, protocol.DeliveryResponse{}, true},
		{"delivered", http.StatusOK, protocol.DeliveryResponse{Status: protocol.DeliveryStatusDelivered}, false},
		{"retryable result", http.StatusOK, protocol.DeliveryResponse{Status: protocol.DeliveryStatusRetryableError}, false},
		{"invalid result", http.StatusOK, protocol.DeliveryResponse{}, false},
		{"accepted", http.StatusAccepted, protocol.DeliveryResponse{}, false},
		{"redirect", http.StatusTemporaryRedirect, protocol.DeliveryResponse{}, false},
		{"unauthorized", http.StatusUnauthorized, protocol.DeliveryResponse{}, false},
		{"forbidden", http.StatusForbidden, protocol.DeliveryResponse{}, false},
		{"request timeout", http.StatusRequestTimeout, protocol.DeliveryResponse{}, false},
		{"too early", http.StatusTooEarly, protocol.DeliveryResponse{}, false},
		{"rate limited", http.StatusTooManyRequests, protocol.DeliveryResponse{}, false},
		{"server error", http.StatusInternalServerError, protocol.DeliveryResponse{}, false},
		{"credential echo", http.StatusBadRequest, protocol.DeliveryResponse{Message: "test-auth"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stub, target := newCheckedStub(t, true, true)
			stub.override = func(w http.ResponseWriter, delivery protocol.DeliveryRequest) bool {
				if delivery.Metadata != nil {
					return false
				}
				writeTestJSON(w, tt.status, tt.response)
				return true
			}
			result := Check(t.Context(), target)
			if result.Passed != tt.wantPassed {
				t.Fatalf("Check() passed = %t, want %t: %s", result.Passed, tt.wantPassed, result.Message)
			}
			if tt.wantPassed {
				return
			}
			if !strings.Contains(result.Message, "reply gate") {
				t.Errorf("Check() message = %q, want a reply gate failure", result.Message)
			}
			if got, want := stub.suffixes(), []string{"auth", "auth", "unstamped"}; !reflect.DeepEqual(got, want) || len(stub.sends) != 0 {
				t.Errorf("requests after refusal failure = %v with %d sends, want %v and 0", got, len(stub.sends), want)
			}
		})
	}
}

func TestCheckCheckedRepliesStopsAfterUncertainSend(t *testing.T) {
	for _, tt := range []struct {
		name       string
		failSuffix string
		wantLast   string
		wantFinals int
	}{
		{"first interim", "-message-1", "message-1", 0},
		{"second interim", "-message-2", "message-2", 0},
		{"final", "-idempotency", "idempotency", 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stub, target := newCheckedStub(t, true, true)
			stub.override = func(w http.ResponseWriter, delivery protocol.DeliveryRequest) bool {
				if !strings.HasSuffix(delivery.DeliveryID, tt.failSuffix) {
					return false
				}
				w.WriteHeader(http.StatusBadGateway)
				return true
			}
			result := Check(t.Context(), target)
			if result.Passed {
				t.Fatal("Check() accepted an uncertain send")
			}
			counts := map[string]int{}
			suffixes := stub.suffixes()
			for _, suffix := range suffixes {
				counts[suffix]++
			}
			if suffixes[len(suffixes)-1] != tt.wantLast || counts[tt.wantLast] != 1 || counts["idempotency"] != tt.wantFinals {
				t.Fatalf("requests after uncertain send = %v", suffixes)
			}
		})
	}
}

func TestCheckCheckedRepliesRejectsLostInterimReceiptAfterFinal(t *testing.T) {
	for _, test := range []struct {
		name     string
		response protocol.DeliveryResponse
	}{
		{"refused", protocol.DeliveryResponse{Status: protocol.DeliveryStatusNonRetryableError}},
		{"replaced", protocol.DeliveryResponse{Status: protocol.DeliveryStatusDelivered, ProviderMessageID: "different"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			stub, target := newCheckedStub(t, true, true)
			stub.override = func(w http.ResponseWriter, d protocol.DeliveryRequest) bool {
				if len(stub.sends) != 3 || !strings.HasSuffix(d.DeliveryID, "-message-1") {
					return false
				}
				writeTestJSON(w, http.StatusOK, test.response)
				return true
			}
			result := Check(t.Context(), target)
			if result.Passed || !strings.Contains(result.Message, "interim replay after terminal failed") {
				t.Fatalf("expected rejection of a lost interim receipt, got %+v", result)
			}
		})
	}
}
