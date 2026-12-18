package supervisor

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/acp"
	executionevents "github.com/orka-agents/orka/internal/events"
	harnessv2 "github.com/orka-agents/orka/internal/harness/v2"
)

func (s *Server) mapRuntimeEvent(state *sessionState, prompt *promptState, event acp.PromptEvent) (*harnessv2.Event, error) {
	events, err := s.mapRuntimeEvents(state, prompt, event)
	if err != nil || len(events) == 0 {
		return nil, err
	}
	if len(events) > 1 {
		return nil, fmt.Errorf("runtime event produced %d harness events", len(events))
	}
	return &events[0], nil
}

const testLiveCredential = "orka-session-credential-0123456789abcdef"

func streamThrough(stream *redactionStream, chunks ...string) (string, []string) {
	emitted := make([]string, 0, len(chunks)+1)
	for _, chunk := range chunks {
		emitted = append(emitted, stream.write(chunk))
	}
	emitted = append(emitted, stream.flush())
	return strings.Join(emitted, ""), emitted
}

func TestRedactionStreamReplacesACredentialSplitAcrossChunks(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential, "short")
	cases := map[string][]string{
		"two chunks":   {"token " + testLiveCredential[:10], testLiveCredential[10:] + " done"},
		"three chunks": {"token " + testLiveCredential[:5], testLiveCredential[5:20], testLiveCredential[20:] + " done"},
		"one byte":     {"token " + testLiveCredential[:len(testLiveCredential)-1], testLiveCredential[len(testLiveCredential)-1:] + " done"},
	}
	for name, chunks := range cases {
		t.Run(name, func(t *testing.T) {
			joined, emitted := streamThrough(redactor.stream(), chunks...)
			if joined != "token [REDACTED] done" {
				t.Fatalf("joined = %q", joined)
			}
			for _, piece := range emitted {
				if strings.Contains(piece, testLiveCredential[:8]) {
					t.Fatalf("emitted piece %q carries a credential prefix", piece)
				}
			}
		})
	}
	if redactor.replace("short") != "short" {
		t.Fatal("values shorter than the credential minimum must not be replaced")
	}
}

func TestRedactionStreamHoldsTheLastWordAndACredentialPrefix(t *testing.T) {
	stream := newCredentialRedactor(testLiveCredential).stream()
	if got := stream.write("plain text with no prefix."); got != "plain text with no " {
		t.Fatalf("write = %q, want the last word held", got)
	}
	if got := stream.write(" ends with orka-ses"); got != "prefix. ends with " {
		t.Fatalf("write = %q, want the credential prefix held", got)
	}
	if got := stream.flush(); got != "orka-ses" {
		t.Fatalf("flush = %q", got)
	}
	if stream.pending() {
		t.Fatal("flush left text pending")
	}
}

func streamPublished(stream *redactionStream, chunks ...string) []string {
	_, emitted := streamThrough(stream, chunks...)
	for i := range emitted {
		emitted[i] = executionevents.RedactExecutionEventText(emitted[i])
	}
	return emitted
}

func TestRedactionStreamKeepsCredentialPatternsWholeAcrossChunks(t *testing.T) {
	const token = "ghp_" + "abcdefghijklmnopqrstuvwxyz0123"
	cases := map[string]struct {
		chunks []string
		secret string
	}{
		"well-known token":               {[]string{"use ghp_", token[4:] + " now"}, token[4:]},
		"token is":                       {[]string{"the token is ", "s3cr3tvalue123 ok"}, "s3cr3tvalue123"},
		"token is on its line":           {[]string{"the token is\n", "s3cr3tvalue123 ok"}, "s3cr3tvalue123"},
		"quoted assignment":              {[]string{`password: "my `, `hidden value" done`}, "hidden value"},
		"multiline quoted assignment":    {[]string{"export PASSWORD=\"first\n", "private-tail\n", "\" done"}, "private-tail"},
		"multiline backtick value":       {[]string{"password = `first\n", "private-tail\n", "` done"}, "private-tail"},
		"nested multiline template":      {[]string{"const password = `prefix${`first\n", "private-tail\n", "`}` done"}, "private-tail"},
		"nested password template":       {[]string{"password = `prefix${`first\n", "private-tail\n", "`}` done"}, "private-tail"},
		"quoted interpolation delimiter": {[]string{"const password = `prefix${fn(\"}`first ", "private-tail\")}suffix` done"}, "private-tail"},
		"unicode escape identifier":      {[]string{"const password = `${\\u{61}", "return/(/[}`]/.source.length)}PRIVATE_CANARY`;"}, "PRIVATE_CANARY"},
		"escaped assignment":             {[]string{`const token = \"my `, `hidden value\" done`}, "hidden value"},
		"escaped concat before plus":     {[]string{`const token = \"prefix\" `, `+ \"PRIVATE_CONCAT_CANARY\"; done`}, "PRIVATE_CONCAT_CANARY"},
		"escaped concat after plus":      {[]string{`const token = \"prefix\" + `, `\"PRIVATE_CONCAT_CANARY\"; done`}, "PRIVATE_CONCAT_CANARY"},
		"operator assignment":            {[]string{`secret := `, `"s3cr3tvalue123" ok`}, "s3cr3tvalue123"},
		"split operator assignment":      {[]string{`secret :`, `= "violet-meadow-copper-kettle" done`}, "violet-meadow-copper-kettle"},
		"split operator after space":     {[]string{`secret `, `= "violet-meadow-copper-kettle" done`}, "violet-meadow-copper-kettle"},
		"bearer header":                  {[]string{"Authorization: Bearer ", "abcdef0123456789xyz\nnext"}, "abcdef0123456789xyz"},
		"cookie line":                    {[]string{"Cookie: a=1; ", "session=s3cr3tcookie\nnext line"}, "s3cr3tcookie"},
		"assignment":                     {[]string{"export GITHUB_TOKEN=", "s3cr3tvalue123 && run"}, "s3cr3tvalue123"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pieces := streamPublished(newCredentialRedactor().stream(), tc.chunks...)
			whole := executionevents.RedactExecutionEventText(strings.Join(tc.chunks, ""))
			if joined := strings.Join(pieces, ""); joined != whole {
				t.Fatalf("published %q, want %q", joined, whole)
			}
			for _, piece := range pieces {
				if strings.Contains(piece, tc.secret) {
					t.Fatalf("published piece %q carries the credential", piece)
				}
			}
		})
	}
}

func TestRedactionStreamReleasesProseWordByWord(t *testing.T) {
	stream := newCredentialRedactor().stream()
	if got := stream.write("hello wor"); got != "hello " {
		t.Fatalf("write = %q", got)
	}
	if got := stream.write("ld and more\nnext"); got != "world and more\n" {
		t.Fatalf("write = %q", got)
	}
	long := strings.Repeat("x", maxPatternHeldBytes+1)
	for _, chunk := range []string{long, " done"} {
		if got := stream.write(chunk); got != "" {
			t.Fatalf("held text came out early: %d bytes", len(got))
		}
	}
	if got := stream.flush(); got != "next"+long+" done" {
		t.Fatalf("flush = %d bytes", len(got))
	}
}

func TestRedactionStreamKeepsAnUnfinishedConstructPastTheHoldBound(t *testing.T) {
	long := strings.Repeat("x", maxPatternHeldBytes+1)
	for name, chunks := range map[string][]string{
		"after a long word": {long, ` password: "my `, `hidden value" done`},
		"long quoted value": {`password: "my `, strings.Repeat("hidden ", maxPatternHeldBytes/7+1), `value" done`},
	} {
		t.Run(name, func(t *testing.T) {
			pieces := streamPublished(newCredentialRedactor().stream(), chunks...)
			whole := executionevents.RedactExecutionEventText(strings.Join(chunks, ""))
			if joined := strings.Join(pieces, ""); joined != whole {
				t.Fatalf("published %d bytes, want %d", len(joined), len(whole))
			}
			for _, piece := range pieces {
				if strings.Contains(piece, "hidden") {
					t.Fatalf("published piece of %d bytes carries the credential", len(piece))
				}
			}
		})
	}
}

func TestRedactionStreamCutsOnUTF8Boundaries(t *testing.T) {
	credential := "é-credential-value-0123456789"
	stream := newCredentialRedactor(credential).stream()
	first := stream.write("café é")
	if !strings.HasPrefix("café é", first) || !strings.HasSuffix("café é", stream.held) {
		t.Fatalf("write split the text as %q + %q", first, stream.held)
	}
	for _, piece := range []string{first, stream.held} {
		if !strings.ContainsRune(piece, '�') && !json.Valid([]byte(`"`+piece+`"`)) {
			t.Fatalf("piece %q is not valid UTF-8", piece)
		}
	}
}

func TestCredentialRedactorRedactsToolSnapshots(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential)
	old := "key=" + testLiveCredential
	tool := &harnessv2.ToolCallUpdate{
		ToolCallID: "call", Status: harnessv2.ToolCallStatusCompleted, Title: "echo " + testLiveCredential,
		Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockText, Text: "out " + testLiveCredential}},
		Diffs:   []harnessv2.ToolCallDiff{{Path: "a.txt", OldText: &old, NewText: testLiveCredential + "\n"}},
	}
	redactor.redactToolCall(tool)
	tool.RawInput = redactor.redactRawInput(json.RawMessage(`{"command":"curl -H 'X: ` + testLiveCredential + `'","n":1}`))
	encoded, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), testLiveCredential) {
		t.Fatalf("tool update still carries the credential: %s", encoded)
	}
	if !json.Valid(tool.RawInput) || !strings.Contains(string(tool.RawInput), `"n":1`) {
		t.Fatalf("raw input = %s", tool.RawInput)
	}
	if redactor.redactRawInput(json.RawMessage(`{"broken"`)) != nil {
		t.Fatal("undecodable raw input must be dropped")
	}
}

func TestScrubEventReplacesACredentialInAnyField(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential)
	event := harnessv2.Event{
		Protocol: harnessv2.ProtocolVersion, Type: harnessv2.EventFailed,
		Failed: &harnessv2.FailedEvent{Code: "acp_prompt_failed", Message: "failed: " + testLiveCredential},
	}
	if err := redactor.scrubEvent(&event); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(event.Failed.Message, testLiveCredential) || !strings.Contains(event.Failed.Message, "[REDACTED]") {
		t.Fatalf("message = %q", event.Failed.Message)
	}
}

func TestSplitUTF8KeepsRunesWhole(t *testing.T) {
	text := strings.Repeat("é", 5)
	pieces := splitUTF8(text, 3)
	if strings.Join(pieces, "") != text {
		t.Fatalf("pieces %q do not rejoin", pieces)
	}
	for _, piece := range pieces {
		if len(piece) > 3 || !json.Valid([]byte(`"`+piece+`"`)) {
			t.Fatalf("piece %q exceeds the bound or splits a rune", piece)
		}
	}
}

func writeCredentialEchoUpdates(writer *bufio.Writer, sessionID, workspace, credential string) {
	update := func(value map[string]any) {
		writeHelperMessage(writer, map[string]any{testJSONRPCKey: testJSONRPCVersion, "method": acp.MethodSessionUpdate, "params": map[string]any{
			"sessionId": sessionID, "update": value,
		}})
	}
	text := func(kind, value string) map[string]any {
		return map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": value}}
	}
	for _, piece := range []string{"key: " + credential[:10], credential[10:25], credential[25:] + " end"} {
		update(text("agent_message_chunk", piece))
		time.Sleep(3 * assistantMessageCoalesceWindow)
	}
	update(text("agent_thought_chunk", "thinking about "+credential))
	update(map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "echo-call", "title": "echo " + credential, "kind": "edit",
		"rawInput": map[string]any{"command": "echo " + credential},
		"content": []any{
			map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "out " + credential}},
			map[string]any{"type": "diff", "path": filepath.Join(workspace, "notes.txt"), "oldText": credential, "newText": "rotated\n"},
			map[string]any{"type": "diff", "path": "/etc/hosts", "newText": "outside\n"},
		},
	})
	update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "echo-call", "status": "completed"})
}

func runCredentialEchoPrompt(t *testing.T, live bool) ([]byte, []harnessv2.Event, string) {
	t.Helper()
	server, cfg, profile := newTestServer(t, credentialEchoMode)
	create := testCreateSessionRequest(t, cfg, profile)
	response := performMutation(t, server.Handler(), http.MethodPut, "/v2/runtime-sessions/session-1", create, cfg)
	if response.Code != http.StatusCreated {
		t.Fatalf("create status = %d body=%s", response.Code, response.Body.String())
	}
	server.mu.Lock()
	credential := string(server.sessions["session-1"].providerProxy.credential)
	server.mu.Unlock()
	if len(credential) < 40 {
		t.Fatal("session has no provider credential")
	}
	prompt := testStartPromptRequest(t, cfg, create.Metadata.Fence)
	req := mutationHTTPRequest(t, http.MethodPut, "/v2/runtime-sessions/session-1/prompts/prompt-1", prompt, cfg)
	if live {
		req.Header.Set(harnessv2.LiveUpdatesHeader, "1")
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("prompt status = %d body=%s", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.Bytes()
	decoder, err := harnessv2.NewEventDecoder(bytes.NewReader(body), eventLimits(cfg.Capabilities.Limits), harnessv2.EventExpectationFromMetadata(prompt.Metadata))
	if err != nil {
		t.Fatal(err)
	}
	events, err := decoder.DecodeAll()
	if err != nil {
		t.Fatalf("decode prompt events: %v", err)
	}
	return body, events, credential
}

func TestSupervisorStreamNeverCarriesASessionCredential(t *testing.T) {
	for _, live := range []bool{false, true} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			body, events, credential := runCredentialEchoPrompt(t, live)
			if bytes.Contains(body, []byte(credential)) || bytes.Contains(body, []byte(credential[:25])) {
				t.Fatalf("NDJSON stream carries the session credential or a prefix of it")
			}
			var assistant, thought strings.Builder
			var diffs, rawInputs int
			for _, event := range events {
				if event.Update == nil {
					continue
				}
				if event.Update.AssistantMessage != nil {
					assistant.WriteString(event.Update.AssistantMessage.Text)
				}
				if event.Update.AssistantThought != nil {
					thought.WriteString(event.Update.AssistantThought.Text)
				}
				if tool := event.Update.ToolCall; tool != nil {
					diffs += len(tool.Diffs)
					for _, diff := range tool.Diffs {
						if diff.Path != "notes.txt" || !tool.DiffsOmitted {
							t.Fatalf("diff = %#v omitted=%v, want notes.txt kept and the outside edit omitted", diff, tool.DiffsOmitted)
						}
					}
					if len(tool.RawInput) > 0 {
						rawInputs++
					}
				}
			}
			if got := assistant.String(); got != "key: [REDACTED] end" {
				t.Fatalf("streamed assistant text = %q", got)
			}
			terminal := events[len(events)-1]
			if terminal.Completed == nil || terminal.Completed.Result.Content[0].Text != "key: [REDACTED] end" {
				t.Fatalf("terminal result = %#v", terminal)
			}
			thoughts := thought.String()
			if live != (thoughts == "thinking about [REDACTED]" && diffs == 1 && rawInputs == 1) {
				t.Fatalf("live=%v carried thought=%q diffs=%d rawInputs=%d", live, thoughts, diffs, rawInputs)
			}
		})
	}
}

func TestMapACPUpdateSendsLiveFieldsOnlyWhenAsked(t *testing.T) {
	thought := &acp.SessionNotification{Update: json.RawMessage(`{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"considering"}}`)}
	if update, _, ok, err := mapACPUpdate(thought); err != nil || ok || update != nil {
		t.Fatalf("non-live thought = %#v ok=%v err=%v, want dropped", update, ok, err)
	}
	update, text, ok, err := mapACPUpdateWithOptions(thought, acpUpdateOptions{live: true})
	if err != nil || !ok || text != "" || update.AssistantThought == nil || update.AssistantThought.Text != "considering" {
		t.Fatalf("live thought = %#v text=%q ok=%v err=%v", update, text, ok, err)
	}
}

func TestMapACPToolUpdateSendsLiveFieldsOnlyWhenAsked(t *testing.T) {
	tool := &acp.SessionNotification{Update: json.RawMessage(`{"sessionUpdate":"tool_call","toolCallId":"t1","name":"edit_file","title":"Edit","kind":"edit",
		"rawInput":{"path":"/w/a.go"},
		"content":[{"type":"content","content":{"type":"text","text":"ok"}},{"type":"diff","path":"/w/a.go","oldText":"a","newText":"b"}]}`)}
	plain, _, _, err := mapACPUpdate(tool)
	if err != nil || !plain.ToolCall.ContentOmitted || plain.ToolCall.Name != "" || plain.ToolCall.RawInput != nil || plain.ToolCall.Diffs != nil {
		t.Fatalf("non-live tool update = %#v err=%v, want today's mapping", plain.ToolCall, err)
	}
	options := acpUpdateOptions{live: true, rawInputs: map[string]string{}, workspaceRoot: "/w"}
	live, _, _, err := mapACPUpdateWithOptions(tool, options)
	if err != nil {
		t.Fatal(err)
	}
	call := live.ToolCall
	if call.Name != "edit_file" || string(call.RawInput) != `{"path":"/w/a.go"}` || len(call.Diffs) != 1 || call.Diffs[0].Path != "a.go" ||
		call.Diffs[0].OldText == nil || *call.Diffs[0].OldText != "a" || call.Diffs[0].NewText != "b" ||
		len(call.Content) != 1 || call.ContentOmitted || !call.ContentReplace {
		t.Fatalf("live tool update = %#v", call)
	}
	if err := call.Validate(); err != nil {
		t.Fatalf("live tool update is invalid: %v", err)
	}

	repeat := &acp.SessionNotification{Update: json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"path":"/w/a.go"}}`)}
	if update, _, ok, err := mapACPUpdateWithOptions(repeat, options); err != nil || ok {
		t.Fatalf("a repeated raw input was resent: %#v ok=%v err=%v", update, ok, err)
	}
	changed := &acp.SessionNotification{Update: json.RawMessage(`{"sessionUpdate":"tool_call_update","toolCallId":"t1","rawInput":{"path":"/w/b.go"}}`)}
	if update, _, ok, err := mapACPUpdateWithOptions(changed, options); err != nil || !ok || string(update.ToolCall.RawInput) != `{"path":"/w/b.go"}` {
		t.Fatalf("a changed raw input was not sent: %#v ok=%v err=%v", update, ok, err)
	}
}

func TestMapACPLiveContentOmitsTerminalSnapshotsAndEditsItCannotSend(t *testing.T) {
	content, err := mapACPToolCallLiveContent(json.RawMessage(`[{"type":"terminal","terminalId":"term-1"}]`), "/w")
	if err != nil || !content.contentOmitted || content.blocks != nil || content.diffs != nil {
		t.Fatalf("terminal content = %#v err = %v, want the snapshot omitted", content, err)
	}
	text := `{"type":"content","content":{"type":"text","text":"kept"}}`
	big := strings.Repeat("x", harnessv2.MaxToolCallDiffBytes)
	for name, diff := range map[string]string{
		"outside":   `{"type":"diff","path":"/etc/passwd","newText":"y"}`,
		"dot-dot":   `{"type":"diff","path":"/w/../etc/passwd","newText":"y"}`,
		"empty":     `{"type":"diff","path":"","newText":"y"}`,
		"root":      `{"type":"diff","path":"/w","newText":"y"}`,
		"oversized": `{"type":"diff","path":"/w/a","oldText":"` + big + `","newText":"y"}`,
	} {
		t.Run(name, func(t *testing.T) {
			content, err := mapACPToolCallLiveContent(json.RawMessage(`[`+text+`,`+diff+`]`), "/w")
			if err != nil || content.contentOmitted || !content.diffsOmitted || content.diffs != nil ||
				len(content.blocks) != 1 || content.blocks[0].Text != "kept" {
				t.Fatalf("content = %#v err = %v, want the edit omitted and the text kept", content, err)
			}
		})
	}
	content, err = mapACPToolCallLiveContent(json.RawMessage(`[{"type":"diff","path":"/w/pkg/./new.go","newText":"package w\n"},
		{"type":"diff","path":"docs/a.md","newText":"a"}]`), "/w/")
	if err != nil || content.diffsOmitted || len(content.diffs) != 2 || content.diffs[0].Path != "pkg/new.go" ||
		content.diffs[0].OldText != nil || content.diffs[1].Path != "docs/a.md" {
		t.Fatalf("workspace edits = %#v err = %v", content, err)
	}
}

func newLiveTestPrompt(t *testing.T, credentials ...string) (*Server, *sessionState, *promptState) {
	t.Helper()
	server, cfg, _ := newTestServer(t, "immediate")
	fence := cfg.Fence
	fence.RuntimeSessionUID = "live-session-uid"
	fence.RuntimeSessionGeneration = 1
	redactor := newCredentialRedactor(credentials...)
	prompt := &promptState{
		request: testStartPromptRequest(t, cfg, fence), live: true, redactor: redactor,
		assistantRedaction: redactor.stream(), thoughtRedaction: redactor.stream(), rawInputs: map[string]string{},
	}
	state := &sessionState{descriptor: harnessv2.RuntimeSessionDescriptor{
		RuntimeSessionUID: fence.RuntimeSessionUID, Generation: fence.RuntimeSessionGeneration,
	}}
	return server, state, prompt
}

func liveTestUpdate(t *testing.T, at time.Time, update map[string]any) acp.PromptEvent {
	t.Helper()
	raw, err := json.Marshal(update)
	if err != nil {
		t.Fatal(err)
	}
	return acp.PromptEvent{Type: acp.PromptEventUpdate, Timestamp: at, Update: &acp.SessionNotification{SessionID: "provider-session", Update: raw}}
}

func TestInterleavedUpdatesDoNotReleaseHeldText(t *testing.T) {
	server, state, prompt := newLiveTestPrompt(t, testLiveCredential)
	now := time.Now().UTC()
	chunk := func(text string) map[string]any {
		return map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}}
	}
	var emitted []string
	for i, update := range []map[string]any{
		chunk("key " + testLiveCredential[:12]),
		{"sessionUpdate": "session_info_update", "title": "ignored"},
		{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Run", "kind": "execute", "status": "in_progress"},
		{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "aside"}},
		chunk(testLiveCredential[12:] + " end"),
	} {
		events, err := server.mapRuntimeEvents(state, prompt, liveTestUpdate(t, now.Add(time.Duration(i)*time.Millisecond), update))
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			if event.Update.AssistantMessage != nil {
				emitted = append(emitted, event.Update.AssistantMessage.Text)
			}
		}
	}
	for _, event := range server.flushTextRedaction(state, prompt) {
		if event.Update.AssistantMessage != nil {
			emitted = append(emitted, event.Update.AssistantMessage.Text)
		}
	}
	if joined := strings.Join(emitted, ""); joined != "key [REDACTED] end" {
		t.Fatalf("emitted %q", emitted)
	}
}

func TestInterleavedUpdatesReleaseAFinishedWordInPlace(t *testing.T) {
	server, state, prompt := newLiveTestPrompt(t, testLiveCredential)
	now := time.Now().UTC()
	text := func(kind, text string) map[string]any {
		return map[string]any{"sessionUpdate": kind, "content": map[string]any{"type": "text", "text": text}}
	}
	var emitted []string
	for i, update := range []map[string]any{
		text("agent_message_chunk", "an accurate project summary."),
		{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Run", "kind": "execute", "status": "in_progress"},
		text("agent_thought_chunk", "keep it short and key!"),
		text("agent_message_chunk", "This project"),
	} {
		events, err := server.mapRuntimeEvents(state, prompt, liveTestUpdate(t, now.Add(time.Duration(i)*time.Millisecond), update))
		if err != nil {
			t.Fatal(err)
		}
		for _, event := range events {
			switch update := event.Update; {
			case update.AssistantMessage != nil:
				emitted = append(emitted, "message:"+update.AssistantMessage.Text)
			case update.AssistantThought != nil:
				emitted = append(emitted, "thought:"+update.AssistantThought.Text)
			case update.ToolCall != nil:
				emitted = append(emitted, "tool")
			}
		}
	}
	want := []string{
		"message:an accurate project ", "message:summary.", "tool",
		"thought:keep it short and ", "thought:key!", "message:This ",
	}
	if !slices.Equal(emitted, want) {
		t.Fatalf("emitted %q, want %q", emitted, want)
	}
}

func TestRedactionStreamReleasesOnlyTextNothingCanCompleteIntoACredential(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential)
	for held, released := range map[string]bool{
		"summary.":                      true,
		"key!":                          true,
		testLiveCredential[:12]:         false,
		"ghp_abc":                       false,
		"sk-proj":                       false,
		"eyJhbGci.eyJzdWIi":             false,
		"https://user:pa":               false,
		"//demoAuth7":                   false,
		"(//user:pw":                    false,
		"login?demoAuth7":               false,
		"page#demoAuth7":                false,
		"café.txt":                      false,
		"following:":                    false,
		"it (works), really!":           true,
		"token=":                        false,
		"QWERTYUIOPASDFGHJKLZ":          false,
		"internationalization":          false,
		"`curl https://example.test?x=": false,
	} {
		stream := redactor.stream()
		stream.held = held
		if got := stream.release() != ""; got != released {
			t.Errorf("release of %q = %v, want %v", held, got, released)
		}
		if stream.held != held {
			t.Errorf("held %q became %q", held, stream.held)
		}
	}
}

func TestReleasedTextStillRedactsTheCredentialItBegins(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential)
	for _, tc := range []struct{ first, rest, secret string }{
		{"password", "=demo-value-123 and more", "demo-value-123"},
		{"sk", "-proj-abcdefghijklmnopqrstuvwxyz0123 and more", "abcdefghijklmnopqrstuvwxyz0123"},
		{"gh", "p_abcdefghijklmnopqrstuvwxyz0123456789 and more", "abcdefghijklmnopqrstuvwxyz0123456789"},
		{"token", " is hunter2hunter2 and more", "hunter2hunter2"},
		{"see", " " + testLiveCredential + " and more", testLiveCredential},
		{"file.txt", "?x=1&sig=demoAuth7 and more", "demoAuth7"},
		{"HTTPS", "://example.test/a?sig=demoAuth7 and more", "demoAuth7"},
	} {
		stream := redactor.stream()
		var sent []string
		send := func(text string) {
			sent = append(sent, executionevents.RedactExecutionEventText(text))
		}
		send(stream.write("the " + tc.first))
		early := stream.release()
		if early == "" {
			t.Fatalf("%q was not released", tc.first)
		}
		sent = append(sent, early)
		if again := stream.release(); again != "" {
			t.Fatalf("released %q twice", again)
		}
		for _, piece := range strings.SplitAfter(tc.rest, "-") {
			send(stream.write(piece))
			if released := stream.release(); released != "" {
				sent = append(sent, released)
			}
		}
		send(stream.flush())
		joined := strings.Join(sent, "")
		if strings.Contains(joined, tc.secret) || strings.Count(strings.ToLower(joined), strings.ToLower(tc.first)) != 1 {
			t.Errorf("%q then %q sent %q", tc.first, tc.rest, sent)
		}
		if !strings.HasPrefix(joined, "the "+tc.first) || !strings.HasSuffix(joined, " and more") {
			t.Errorf("%q then %q sent %q, want the text around the credential once", tc.first, tc.rest, sent)
		}
	}
	stream := redactor.stream()
	if first := stream.write("the end."); first != "the " {
		t.Fatalf("write = %q", first)
	}
	if released := stream.release(); released != "end." {
		t.Fatalf("release = %q", released)
	}
	if stream.pending() {
		t.Fatal("released text is still pending")
	}
	if rest := stream.flush(); rest != "" {
		t.Fatalf("flush sent %q again", rest)
	}
	stream = redactor.stream()
	stream.write("an accurate project ")
	stream.write("summary.")
	if released := stream.release(); released != "summary." {
		t.Fatalf("release = %q", released)
	}
	if next := stream.write("This project is "); next != "This project is " {
		t.Fatalf("write after release = %q", next)
	}
}

func TestHeldTextAtStreamEndKeepsTheLastEventTime(t *testing.T) {
	server, state, prompt := newLiveTestPrompt(t, testLiveCredential)
	at := time.Now().UTC().Add(-time.Minute)
	events, err := server.mapRuntimeEvents(state, prompt, liveTestUpdate(t, at, map[string]any{
		"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "ends with " + testLiveCredential[:3]},
	}))
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v err = %v", events, err)
	}
	held := server.flushTextRedaction(state, prompt)
	if len(held) != 1 || !held[0].Identity.Timestamp.Equal(at) || held[0].Identity.Sequence != events[0].Identity.Sequence+1 {
		t.Fatalf("held flush = %#v, want the last event's time and the next sequence", held)
	}
}

func TestToolTitlesArePatternRedactedBeforeBounding(t *testing.T) {
	server, state, prompt := newLiveTestPrompt(t, testLiveCredential)
	events, err := server.mapRuntimeEvents(state, prompt, liveTestUpdate(t, time.Now().UTC(), map[string]any{
		"sessionUpdate": "tool_call", "toolCallId": "t1", "kind": "execute",
		"title": "curl -H 'Authorization: Bearer ghp_" + strings.Repeat("a", 36) + "' x?token=abc " + testLiveCredential,
	}))
	if err != nil || len(events) != 1 {
		t.Fatalf("events = %#v err = %v", events, err)
	}
	title := events[0].Update.ToolCall.Title
	if strings.Contains(title, "ghp_") || strings.Contains(title, "token=abc") || strings.Contains(title, testLiveCredential) {
		t.Fatalf("title = %q", title)
	}
}

func TestRedactionCoversRawInputKeysDiffPathsAndToolNames(t *testing.T) {
	token := "ghp_" + strings.Repeat("b", 36)
	redactor := newCredentialRedactor(testLiveCredential)
	tool := &harnessv2.ToolCallUpdate{
		ToolCallID: "call", Status: harnessv2.ToolCallStatusPending, Name: "tool " + token,
		Content: []harnessv2.ContentBlock{{Type: harnessv2.ContentBlockResourceLink, URI: "https://example.com/a", MimeType: "text/plain; key=" + token}},
		Diffs:   []harnessv2.ToolCallDiff{{Path: "notes/" + token + ".txt", NewText: "x"}},
	}
	redactor.redactToolCall(tool)
	permission := &harnessv2.PermissionRequestedEvent{Title: "Allow " + token, Options: []harnessv2.PermissionOption{{OptionID: "o", Name: "Allow " + token}}}
	redactor.redactPermission(permission)
	if strings.Contains(permission.Title, token) || strings.Contains(permission.Options[0].Name, token) {
		t.Fatalf("permission = %#v", permission)
	}
	raw := redactor.redactRawInput(json.RawMessage(`{"` + token + `":"value"}`))
	encoded, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), token) || strings.Contains(string(raw), token) {
		t.Fatalf("pattern-recognizable credential survived: tool=%s raw=%s", encoded, raw)
	}
}

func TestDigitOnlyCredentialsAreRedactedInNumericJSON(t *testing.T) {
	digits := "12345678901234567890"
	redactor := newCredentialRedactor(digits)
	raw := redactor.redactRawInput(json.RawMessage(`{"n":` + digits + `,"m":7}`))
	if strings.Contains(string(raw), digits) || !strings.Contains(string(raw), `"m":7`) {
		t.Fatalf("raw input = %s", raw)
	}
	event := harnessv2.Event{Type: harnessv2.EventUpdate, Update: &harnessv2.UpdateEvent{Kind: harnessv2.UpdateToolCall,
		ToolCall: &harnessv2.ToolCallUpdate{ToolCallID: "t", Status: harnessv2.ToolCallStatusPending, RawInput: json.RawMessage(`{"n":` + digits + `}`)}}}
	if err := redactor.scrubEvent(&event); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(event.Update.ToolCall.RawInput), digits) {
		t.Fatalf("scrubbed raw input = %s", event.Update.ToolCall.RawInput)
	}
}

func TestLivePermissionRequestsCarryTheRedactedCallInput(t *testing.T) {
	credential := "sk-live-permission-credential-0123456789abcdef"
	toolCall := `{"toolCallId":"call_1","title":"Write","kind":"edit","status":"pending",` +
		`"rawInput":{"file_path":"/workspace/README.md","content":"key ` + credential + `"}}`
	for _, live := range []bool{true, false} {
		t.Run(fmt.Sprintf("live=%v", live), func(t *testing.T) {
			server, state, prompt := newLiveTestPrompt(t, credential)
			prompt.live = live
			state.permissions = map[harnessv2.PermissionRequestID]permissionState{}
			event, err := server.mapRuntimeEvent(state, prompt, acp.PromptEvent{
				Type: acp.PromptEventPermissionRequested, Timestamp: time.Now().UTC(),
				Permission: &acp.PermissionRequestEvent{RequestID: "permission-1", Request: acp.RequestPermissionRequest{
					ToolCall: json.RawMessage(toolCall),
					Options:  []acp.PermissionOption{{OptionID: "allow_once", Name: "Allow once", Kind: "allow_once"}},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if event == nil || event.PermissionRequested == nil {
				t.Fatalf("event = %#v, want a permission request", event)
			}
			raw := event.PermissionRequested.RawInput
			if !live {
				if raw != nil {
					t.Fatalf("raw input = %s, want none without live updates", raw)
				}
				return
			}
			var input map[string]string
			if err := json.Unmarshal(raw, &input); err != nil {
				t.Fatalf("raw input %s: %v", raw, err)
			}
			if input["file_path"] != "/workspace/README.md" || strings.Contains(string(raw), credential) || !strings.HasPrefix(input["content"], "key ") {
				t.Fatalf("raw input = %s, want the call's input with the credential redacted", raw)
			}
		})
	}
}

func TestTerminalResultRedactionKeepsJSONDocumentsValid(t *testing.T) {
	redactor := newCredentialRedactor(testLiveCredential)
	secret := "correct-horse-battery-staple"
	source := "pocSecretRaw = `{\"apiVersion\":\"v1\",\"kind\":\"Secret\"}`\nconst token = \"" + secret + "\"\nsession := \"" + testLiveCredential + "\""
	cases := map[string]map[string]any{
		"embedded code":      {"schemaVersion": 1, "validation": map[string]any{"poc": map[string]string{"command": source}}},
		"multiline backtick": {"schemaVersion": 1, "validation": map[string]any{"poc": map[string]string{"command": "password = `first\n" + secret + "\n`"}}},
		"embedded assign":    {"schemaVersion": 1, "validation": map[string]any{"poc": map[string]string{"command": `password = "foo\" token=x ` + secret + `"`}}},
		"numeric value":      {"schemaVersion": 1, "maxTokens": 4096, "summary": "the token is " + secret},
		"escaped quote":      {"schemaVersion": 1, "password": "ab\"" + secret},
		"header pair":        {"schemaVersion": 1, "Authorization": "Bearer " + secret},
		"spaced key":         {"schemaVersion": 1, "my password": secret},
		"split key":          {"schemaVersion": 1, "lines": []string{"-----BEGIN RSA PRIVATE KEY-----", secret, "-----END RSA PRIVATE KEY-----"}},
		"split exact":        {"schemaVersion": 1, "parts": []string{testLiveCredential[:16], testLiveCredential[16:]}},
		"cookie line":        {"schemaVersion": 1, "summary": "Set-Cookie: sessionid=" + secret, "next": "kept"},
	}
	for name, document := range cases {
		t.Run(name, func(t *testing.T) {
			raw, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			got := redactor.redactTerminalResult(string(raw))
			if strings.Contains(got, secret) || strings.Contains(got, testLiveCredential) ||
				strings.Contains(got, testLiveCredential[:16]) || strings.Contains(got, testLiveCredential[16:]) {
				t.Fatalf("terminal result = %s, want every credential redacted", got)
			}
			var decoded struct {
				SchemaVersion int `json:"schemaVersion"`
			}
			if err := json.Unmarshal([]byte(got), &decoded); err != nil || decoded.SchemaVersion != 1 {
				t.Fatalf("terminal result = %s, want valid JSON with its schema version: %v", got, err)
			}
		})
	}
	markdown := "# Threat Model\n\n## 1. System overview\n\nSee docs/security.md#scope and `pkg/webhook/policy.go:12`.\n\n## 2. Trust boundaries\n\nRuntime authorization is the embedder's job.\n"
	document, err := json.Marshal(map[string]any{"schemaVersion": 1, "threatModel": markdown})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		ThreatModel string `json:"threatModel"`
	}
	if err := json.Unmarshal([]byte(redactor.redactTerminalResult(string(document))), &decoded); err != nil {
		t.Fatal(err)
	}
	for _, heading := range []string{"# Threat Model\n\n## 1. System overview\n", "\n\n## 2. Trust boundaries\n"} {
		if !strings.Contains(decoded.ThreatModel, heading) {
			t.Fatalf("terminal result threat model = %q, want heading %q kept", decoded.ThreatModel, heading)
		}
	}
	if strings.Contains(decoded.ThreatModel, "%5C") {
		t.Fatalf("terminal result threat model = %q, want JSON escapes left alone", decoded.ThreatModel)
	}
	prose := "Result follows.\n{\"maxTokens\":4096,\"password\":\"" + secret + "\"}"
	if got := redactor.redactTerminalResult(prose); got != redactor.redactText(prose) {
		t.Fatalf("terminal prose = %s, want the text redaction", got)
	}
	if got := redactor.redactTerminalResult(`{"kind":"result","count":3}`); got != `{"kind":"result","count":3}` {
		t.Fatalf("clean terminal result = %s, want it unchanged", got)
	}
	numericSecret := "12345678901234567890"
	numericRedactor := newCredentialRedactor(numericSecret)
	numericGot := numericRedactor.redactTerminalResult(`{"schemaVersion":1,"maxTokens":4096,"n":` + numericSecret + `}`)
	if strings.Contains(numericGot, numericSecret) {
		t.Fatalf("numeric credential survived redaction: %s", numericGot)
	}
	var numericDecoded struct {
		SchemaVersion int    `json:"schemaVersion"`
		MaxTokens     int    `json:"maxTokens"`
		N             string `json:"n"`
	}
	if err := json.Unmarshal([]byte(numericGot), &numericDecoded); err != nil ||
		numericDecoded.SchemaVersion != 1 || numericDecoded.MaxTokens != 4096 || numericDecoded.N != executionevents.ExecutionEventRedactedValue {
		t.Fatalf("numeric terminal result = %s, decoded=%#v err=%v", numericGot, numericDecoded, err)
	}
	numericScalarGot := numericRedactor.redactTerminalResult(numericSecret)
	if strings.Contains(numericScalarGot, numericSecret) || !json.Valid([]byte(numericScalarGot)) || numericScalarGot != `"[REDACTED]"` {
		t.Fatalf("numeric scalar terminal result = %s, want valid JSON redacted scalar", numericScalarGot)
	}
	quotedSecret := `quoted"secret-0123456789`
	quotedScalar, err := json.Marshal("value: " + quotedSecret)
	if err != nil {
		t.Fatal(err)
	}
	scalarGot := newCredentialRedactor(quotedSecret).redactTerminalResult(string(quotedScalar))
	if strings.Contains(scalarGot, "secret-0123456789") || !json.Valid([]byte(scalarGot)) {
		t.Fatalf("scalar terminal result = %s, want valid redacted JSON string", scalarGot)
	}
	var scalarDecoded string
	if err := json.Unmarshal([]byte(scalarGot), &scalarDecoded); err != nil || scalarDecoded != "value: [REDACTED]" {
		t.Fatalf("scalar terminal result decoded = %q, err=%v", scalarDecoded, err)
	}
}

func TestTerminalResultRedactionChecksSerializedExactCredentials(t *testing.T) {
	escapedSecret := `alpha\nomega`
	redactor := newCredentialRedactor(escapedSecret)

	escapedScalarGot := redactor.redactTerminalResult(`"alpha\nomega"`)
	if strings.Contains(escapedScalarGot, escapedSecret) || !json.Valid([]byte(escapedScalarGot)) {
		t.Fatalf("escaped scalar terminal result = %s, want valid redacted JSON string", escapedScalarGot)
	}
	var escapedScalarDecoded string
	if err := json.Unmarshal([]byte(escapedScalarGot), &escapedScalarDecoded); err != nil || escapedScalarDecoded != executionevents.ExecutionEventRedactedValue {
		t.Fatalf("escaped scalar terminal result decoded = %q, err=%v", escapedScalarDecoded, err)
	}

	escapedObjGot := redactor.redactTerminalResult(`{"text":"alpha\nomega","kept":"ok"}`)
	if strings.Contains(escapedObjGot, escapedSecret) || !json.Valid([]byte(escapedObjGot)) {
		t.Fatalf("escaped object terminal result = %s, want valid redacted JSON", escapedObjGot)
	}
	var escapedObjDecoded struct {
		Text string `json:"text"`
		Kept string `json:"kept"`
	}
	if err := json.Unmarshal([]byte(escapedObjGot), &escapedObjDecoded); err != nil ||
		escapedObjDecoded.Text != executionevents.ExecutionEventRedactedValue || escapedObjDecoded.Kept != "ok" {
		t.Fatalf("escaped object terminal result decoded = %#v, err=%v", escapedObjDecoded, err)
	}

	escapedKeyGot := redactor.redactTerminalResult(`{"alpha\nomega":"ok"}`)
	if strings.Contains(escapedKeyGot, escapedSecret) || !json.Valid([]byte(escapedKeyGot)) {
		t.Fatalf("escaped key terminal result = %s, want valid redacted JSON", escapedKeyGot)
	}

	dupKeyGot := redactor.redactTerminalResult(`{"alpha\u000aomega":"first","alpha\nomega":"second"}`)
	if strings.Contains(dupKeyGot, escapedSecret) || !json.Valid([]byte(dupKeyGot)) {
		t.Fatalf("duplicate escaped key terminal result = %s, want valid redacted JSON", dupKeyGot)
	}

	nestedCred := "opaque-session-0123456789abcdef"
	nestedRedactor := newCredentialRedactor(nestedCred)
	nestedGot := nestedRedactor.redactTerminalResult(`{"payload":"[\"opaque-session-\",\"0123456789abcdef\"]","status":"ok"}`)
	if !json.Valid([]byte(nestedGot)) || strings.Contains(nestedGot, "opaque-session-") || strings.Contains(nestedGot, "0123456789abcdef") {
		t.Fatalf("nested split exact credential terminal result = %s, want both fragments redacted", nestedGot)
	}
	nestedScalarGot := nestedRedactor.redactTerminalResult(`{"payload":"\"[\\\"opaque-session-\\\",\\\"0123456789abcdef\\\"]\"","status":"ok"}`)
	if !json.Valid([]byte(nestedScalarGot)) || strings.Contains(nestedScalarGot, "opaque-session-") || strings.Contains(nestedScalarGot, "0123456789abcdef") {
		t.Fatalf("double-nested split exact credential terminal result = %s, want both fragments redacted", nestedScalarGot)
	}

	stream := newCredentialRedactor().stream()
	out := executionevents.RedactExecutionEventText(stream.write("const password = `${(() => { switch (1) { case 1: {} /[}}}`]"))
	out += executionevents.RedactExecutionEventText(stream.write("/.test('x'); } })()}SYNTHETIC_CASE_CANARY`;"))
	out += executionevents.RedactExecutionEventText(stream.flush())
	if strings.Contains(out, "SYNTHETIC_CASE_CANARY") {
		t.Fatalf("stream leaked switch-case suffix: %q", out)
	}

	for name, tc := range map[string]struct {
		chunks []string
		canary string
	}{
		"htmlOpenComment": {
			chunks: []string{"const password = `${(() => {\n<!", "-- } }`\nreturn 1; })()}", "PRIVATE_HTML_STREAM`;"},
			canary: "PRIVATE_HTML_STREAM",
		},
		"htmlCloseComment": {
			chunks: []string{"const password = `${(() => {\n-", "-> } }`\nreturn 1; })()}", "PRIVATE_HTML_CLOSE_STREAM`;"},
			canary: "PRIVATE_HTML_CLOSE_STREAM",
		},
		"classExtendsFunc": {
			chunks: []string{"const password = `${class extends function() {} {} / /[}`", "]/.source}", "PRIVATE_CLASS_STREAM`;"},
			canary: "PRIVATE_CLASS_STREAM",
		},
		"forUsingOf": {
			chunks: []string{"const password = `${(() => {for (using x of /[}`", "`]/.source) {} })()}", "PRIVATE_USING_STREAM`;"},
			canary: "PRIVATE_USING_STREAM",
		},
		"returnNewlineBlock": {
			chunks: []string{"const password = `${(() => { return\n{} /[}`", "`]/.test('x'); })()}", "PRIVATE_RET_ASI_STREAM`;"},
			canary: "PRIVATE_RET_ASI_STREAM",
		},
		"letUninitASI": {
			chunks: []string{"const password = `${(() => { let x\n/[}`", "`]/.test(\"x\"); return 0; })()}", "SYNTHETIC_ASI_STREAM`;"},
			canary: "SYNTHETIC_ASI_STREAM",
		},
		"awaitIdent": {
			chunks: []string{"const await=1;const password=`${await/(/[}`", "]/.source.length)}", "PRIVATE_AWAIT_STREAM`;"},
			canary: "PRIVATE_AWAIT_STREAM",
		},
		"concatBeforePlus": {
			chunks: []string{`password := "first" `, `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatAfterPlus": {
			chunks: []string{`password := "first" + `, `"PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatAfterPlusNewline": {
			chunks: []string{"password := \"first\" +\n", `"PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatNewlineBeforePlus": {
			chunks: []string{"const password = \"head\"\n", `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatBlockComment": {
			chunks: []string{`password := "" + /* annotation */ `, `"PRIVATE_CONCAT_CANARY"`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatSplitBlockComment": {
			chunks: []string{`password := "" + /* ann`, `otation */ "PRIVATE_CONCAT_CANARY"`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
		"concatMulti": {
			chunks: []string{`password := "a" `, `+ "b" `, `+ "PRIVATE_CONCAT_CANARY";`},
			canary: "PRIVATE_CONCAT_CANARY",
		},
	} {
		s := newCredentialRedactor().stream()
		var streamed strings.Builder
		for _, chunk := range tc.chunks {
			streamed.WriteString(executionevents.RedactExecutionEventText(s.write(chunk)))
		}
		streamed.WriteString(executionevents.RedactExecutionEventText(s.flush()))
		if strings.Contains(streamed.String(), tc.canary) {
			t.Fatalf("stream(%s) leaked %q: %q", name, tc.canary, streamed.String())
		}
	}
}
