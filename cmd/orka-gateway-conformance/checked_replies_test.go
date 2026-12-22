/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"encoding/json"
	"flag"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/orka-agents/orka/internal/gateway/protocol"
)

const (
	checkedCLIToken   = "checked-test-token"
	checkedCLIFixture = `{"accountId":"checked-account","contextId":"checked-context",` +
		`"threadId":"checked-thread","replyTarget":"checked-reply","originatingEventId":"checked-event"}`
)

type checkedCLIAdapter struct {
	acceptUnmarked bool

	mu        sync.Mutex
	refused   map[string]bool
	delivered map[string]bool
	unmarked  int
	misrouted int
}

func (a *checkedCLIAdapter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+checkedCLIToken {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch r.URL.Path {
	case "/v1/health":
		_ = json.NewEncoder(w).Encode(protocol.HealthResponse{Status: "ok"})
	case "/v1/capabilities":
		_ = json.NewEncoder(w).Encode(protocol.CapabilitiesResponse{
			ProtocolVersion: protocol.Version, AdapterName: "stub-adapter", AdapterVersion: "test",
			Capabilities: protocol.Capabilities{
				InboundText: true, OutboundText: true, Threads: true, SenderIdentity: true,
				IdempotentDelivery: true, VerifiedAudience: true,
			},
		})
	case "/v1/deliveries":
		a.deliver(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *checkedCLIAdapter) deliver(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	var delivery protocol.DeliveryRequest
	if err != nil || len(body) > protocol.MaxHTTPBodyBytes || json.Unmarshal(body, &delivery) != nil ||
		len(delivery.Text) > protocol.MaxTextBytes {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if delivery.AccountID != "checked-account" || delivery.ContextID != "checked-context" ||
		delivery.ThreadID != "checked-thread" || delivery.ReplyTarget != "checked-reply" ||
		delivery.OriginatingEvent != "checked-event" {
		a.misrouted++
	}
	marked := delivery.Metadata[protocol.ReplyGateMetadataKey] == protocol.ReplyGateCheckedV1
	if !marked {
		a.unmarked++
	}
	if !marked && !a.acceptUnmarked {
		a.refused[delivery.DeliveryID] = true
		_ = json.NewEncoder(w).Encode(protocol.DeliveryResponse{
			Status: protocol.DeliveryStatusNonRetryableError, Message: "delivery refused",
		})
		return
	}
	a.delivered[delivery.DeliveryID] = true
	_ = json.NewEncoder(w).Encode(protocol.DeliveryResponse{
		Status: protocol.DeliveryStatusDelivered, ProviderMessageID: "stub-" + delivery.DeliveryID,
	})
}

func writeCheckedCLIFixture(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private-checked-fixture.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal("could not create test fixture")
	}
	return path
}

func runCheckedCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	command := exec.Command(os.Args[0], append([]string{"-test.run=^TestCheckedRepliesCLIHelper$", "--"}, args...)...)
	command.Env = append(os.Environ(),
		"ORKA_GATEWAY_CHECKED_TEST_HELPER=1",
		"ORKA_GATEWAY_BEARER_TOKEN="+checkedCLIToken,
	)
	output, _ := command.CombinedOutput()
	return string(output), command.ProcessState.ExitCode()
}

func TestCheckedRepliesCLIHelper(_ *testing.T) {
	if os.Getenv("ORKA_GATEWAY_CHECKED_TEST_HELPER") != "1" {
		return
	}
	args := flag.Args()
	flag.CommandLine = flag.NewFlagSet("orka-gateway-conformance", flag.ExitOnError)
	os.Args = append([]string{"orka-gateway-conformance"}, args...)
	main()
	os.Exit(0)
}

func TestCheckedRepliesRejectInvalidFlagsBeforeNetwork(t *testing.T) {
	const (
		checkedFlag     = "--checked-replies"
		referenceFlag   = "--reference-fixtures"
		fixtureFlag     = "--delivery-fixture"
		missingThread   = "checked replies require a delivery fixture with a threadId\n"
		referenceDenied = "checked replies cannot be combined with reference fixtures\n"
	)
	const threadField = `"threadId":"checked-thread",`
	valid := writeCheckedCLIFixture(t, checkedCLIFixture)
	withThread := func(replacement string) string {
		return writeCheckedCLIFixture(t, strings.Replace(checkedCLIFixture, threadField, replacement, 1))
	}
	cases := []struct {
		name string
		args []string
		want string
	}{
		{"no fixture", []string{checkedFlag}, "checked replies require a delivery fixture\n"},
		{"empty fixture path", []string{checkedFlag, fixtureFlag, ""}, "checked replies require a delivery fixture\n"},
		{"reference fixtures", []string{checkedFlag, referenceFlag}, referenceDenied},
		{"both fixtures", []string{checkedFlag, referenceFlag, fixtureFlag, valid}, referenceDenied},
		{"no thread", []string{checkedFlag, fixtureFlag, withThread("")}, missingThread},
		{"empty thread", []string{checkedFlag, fixtureFlag, withThread(`"threadId":"",`)}, missingThread},
		{"blank thread", []string{checkedFlag, fixtureFlag, withThread(`"threadId":" \t ",`)}, missingThread},
		{"null thread", []string{checkedFlag, fixtureFlag, withThread(`"threadId":null,`)}, missingThread},
		{
			"caller metadata",
			[]string{checkedFlag, fixtureFlag, withThread(threadField + `"metadata":{"orkaReplyGate":"checked-v1"},`)},
			"invalid delivery fixture\n",
		},
		{
			"unreadable fixture",
			[]string{checkedFlag, fixtureFlag, filepath.Join(t.TempDir(), "private-missing")},
			"could not read delivery fixture\n",
		},
		{
			"unchecked conflict keeps its message",
			[]string{referenceFlag, fixtureFlag, valid},
			"delivery fixture cannot be combined with reference fixtures\n",
		},
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := requests.Load()
			output, code := runCheckedCLI(t, append([]string{"--endpoint", server.URL}, tc.args...)...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
			if output != tc.want {
				t.Errorf("output = %q, want %q", output, tc.want)
			}
			if requests.Load() != before {
				t.Error("invalid flags reached the network")
			}
		})
	}
}

func TestCheckedRepliesReachAdapter(t *testing.T) {
	cases := []struct {
		name           string
		checked        bool
		acceptUnmarked bool
		wantCode       int
	}{
		{name: "adapter enforces the marker", checked: true, wantCode: 0},
		{name: "adapter accepts a missing marker", checked: true, acceptUnmarked: true, wantCode: 1},
		{name: "flag omitted", wantCode: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &checkedCLIAdapter{
				acceptUnmarked: tc.acceptUnmarked,
				refused:        make(map[string]bool), delivered: make(map[string]bool),
			}
			server := httptest.NewServer(adapter)
			defer server.Close()
			args := []string{"--endpoint", server.URL, "--delivery-fixture", writeCheckedCLIFixture(t, checkedCLIFixture)}
			if tc.checked {
				args = append(args, "--checked-replies")
			}
			output, code := runCheckedCLI(t, args...)
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d; output = %s", code, tc.wantCode, output)
			}
			var result struct{ Passed bool }
			if err := json.Unmarshal([]byte(output), &result); err != nil || result.Passed != (tc.wantCode == 0) {
				t.Errorf("output is not the expected JSON result: %s", output)
			}
			for _, private := range []string{checkedCLIToken, "checked-account", "checked-context", "checked-thread"} {
				if strings.Contains(output, private) {
					t.Error("output leaked a credential or fixture identity")
				}
			}
			adapter.mu.Lock()
			defer adapter.mu.Unlock()
			if adapter.misrouted != 0 {
				t.Errorf("%d deliveries lost fixture routing", adapter.misrouted)
			}
			if tc.checked && adapter.unmarked == 0 {
				t.Error("checked run never probed a missing marker")
			}
			if !tc.checked && len(adapter.delivered) != 0 {
				t.Error("unchecked run sent a marked delivery")
			}
			if tc.wantCode == 0 && len(adapter.delivered) == 0 {
				t.Error("checked run sent no marked delivery")
			}
			for id := range adapter.refused {
				if adapter.delivered[id] {
					t.Error("refusal probe reused a delivered ID")
				}
			}
		})
	}
}
