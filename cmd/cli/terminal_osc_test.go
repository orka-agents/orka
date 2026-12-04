/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/cli/client"
)

func withMockTerminalOSC(t *testing.T, token string) {
	t.Helper()
	origTTY := oscTTYCheck
	origGetenv := oscGetenvFunc
	origNow := oscNowFunc
	origPID := oscPIDFunc
	origGetwd := oscGetwdFunc
	t.Cleanup(func() {
		oscTTYCheck = origTTY
		oscGetenvFunc = origGetenv
		oscNowFunc = origNow
		oscPIDFunc = origPID
		oscGetwdFunc = origGetwd
	})
	oscTTYCheck = func(io.Writer) bool { return true }
	oscGetenvFunc = func(key string) string {
		if key == envOSC7577Token {
			return token
		}
		return ""
	}
	oscNowFunc = func() time.Time { return time.Unix(1795543200, 0) }
	oscPIDFunc = func() int { return 4242 }
	oscGetwdFunc = func() (string, error) { return "/workspace/project", nil }
}

func TestFormatOSC7501(t *testing.T) {
	progress := 45
	seq, ok := formatOSC7501(oscStatusReport{
		State:    oscStateBlocked,
		ID:       "task/build_1",
		Kind:     oscBlockedPermission,
		Progress: &progress,
		Title:    "my-task\nwith-newline",
		Msg:      "Approve\ttool\x07run",
	})
	if !ok {
		t.Fatal("expected formatOSC7501 to succeed")
	}
	wantPrefix := "\x1b]7501;state=blocked:id=task/build_1:app=orka:kind=permission:progress=45:"
	if !strings.HasPrefix(seq, wantPrefix) {
		t.Fatalf("seq = %q, want prefix %q", seq, wantPrefix)
	}
	if !strings.HasSuffix(seq, "\x1b\\") {
		t.Fatalf("seq = %q, want ST terminator", seq)
	}
	wantTitle := base64.StdEncoding.EncodeToString([]byte("my-task with-newline"))
	wantMsg := base64.StdEncoding.EncodeToString([]byte("Approve toolrun"))
	if !strings.Contains(seq, "title="+wantTitle) {
		t.Fatalf("seq = %q, missing encoded title %q", seq, wantTitle)
	}
	if !strings.Contains(seq, "msg="+wantMsg) {
		t.Fatalf("seq = %q, missing encoded msg %q", seq, wantMsg)
	}
}

func TestFormatOSC7501ClearAndValidation(t *testing.T) {
	seq, ok := formatOSC7501(oscStatusReport{State: oscStateClear, ID: "task/one"})
	if !ok {
		t.Fatal("expected clear report to succeed")
	}
	if seq != "\x1b]7501;state=clear:id=task/one\x1b\\" {
		t.Fatalf("clear seq = %q", seq)
	}

	if _, ok := formatOSC7501(oscStatusReport{State: "bogus"}); ok {
		t.Fatal("expected invalid state to fail")
	}
	if _, ok := formatOSC7501(oscStatusReport{State: oscStateWorking, ID: "///"}); ok {
		t.Fatal("expected empty sanitized ID to fail")
	}

	idA := sanitizeOSC7501Segment("implement-rex-terminal-integration-a")
	idB := sanitizeOSC7501Segment("implement-rex-terminal-integration-b")
	if idA == idB {
		t.Fatalf("expected distinct shortened IDs, both were %q", idA)
	}
	if len(idA) > osc7501MaxSegLen || len(idB) > osc7501MaxSegLen {
		t.Fatalf("shortened IDs exceed max length %d: %q (%d), %q (%d)", osc7501MaxSegLen, idA, len(idA), idB, len(idB))
	}
}

func TestFormatOSC7577MatchesSpecMAC(t *testing.T) {
	token := "dummy-token-replace-me"
	clearSeq, ok := formatOSC7577Clear(74877, 1795543200, token)
	if !ok {
		t.Fatal("expected formatOSC7577Clear to succeed")
	}
	wantMAC := sha256.Sum256([]byte("pid=74877:time=1795543200:clear=1:" + token))
	wantClear := "\x1b]7577;pid=74877:time=1795543200:clear=1:mac=" + hex.EncodeToString(wantMAC[:]) + "\x1b\\"
	if clearSeq != wantClear {
		t.Fatalf("clearSeq = %q, want %q", clearSeq, wantClear)
	}

	seq, ok := formatOSC7577(74877, 1795543200, []string{"orka", "run", "--session", "chat-123"}, "/home/dev/repo", token)
	if !ok {
		t.Fatal("expected formatOSC7577 to succeed")
	}
	body := fmt.Sprintf(
		"pid=74877:time=1795543200:argv=%s,%s,%s,%s:cwd=%s",
		base64.StdEncoding.EncodeToString([]byte("orka")),
		base64.StdEncoding.EncodeToString([]byte("run")),
		base64.StdEncoding.EncodeToString([]byte("--session")),
		base64.StdEncoding.EncodeToString([]byte("chat-123")),
		base64.StdEncoding.EncodeToString([]byte("/home/dev/repo")),
	)
	sum := sha256.Sum256([]byte(body + ":" + token))
	wantSeq := "\x1b]7577;" + body + ":mac=" + hex.EncodeToString(sum[:]) + "\x1b\\"
	if seq != wantSeq {
		t.Fatalf("seq = %q, want %q", seq, wantSeq)
	}

	if _, ok := formatOSC7577(74877, 1795543200, []string{"./orka"}, "/tmp", token); ok {
		t.Fatal("expected relative program path to be rejected")
	}
	if _, ok := formatOSC7577(74877, 1795543200, []string{"orka", "bad\narg"}, "/tmp", token); ok {
		t.Fatal("expected control character in argv to be rejected")
	}
	if _, ok := formatOSC7577(74877, 1795543200, []string{"orka"}, "/tmp", "too-short"); ok {
		t.Fatal("expected short token to be rejected")
	}
}

func TestOrkaNoOSCDisablesEmission(t *testing.T) {
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")
	oscGetenvFunc = func(key string) string {
		if key == envOrkaNoOSC {
			return "1"
		}
		if key == envOSC7577Token {
			return "abcdefghijklmnopqrstuvwxyz123456"
		}
		return ""
	}
	var buf bytes.Buffer
	osc := newTerminalOSC(&buf)
	osc.ReportStatus(oscStatusReport{State: oscStateWorking, Title: "t"})
	osc.ReportResume([]string{"orka", "run", "--session", "chat-1"})
	if buf.Len() != 0 {
		t.Fatalf("expected no OSC output when %s is set, got %q", envOrkaNoOSC, buf.String())
	}
}

func TestTaskWaitEmitsOSCStatusAndResume(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"metadata": map[string]any{"name": "demo-task"},
				"status": map[string]any{
					"phase": "Running",
					"pendingApprovals": []map[string]any{
						{"id": "appr-1", "status": "pending"},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]any{"name": "demo-task"},
			"status":   map[string]any{"phase": "Succeeded"},
		})
	}))
	defer srv.Close()

	var stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	root.SetArgs([]string{"task", "wait", "demo-task", "--server", srv.URL})
	if err := root.Execute(); err != nil {
		t.Fatalf("task wait error = %v", err)
	}

	got := stderr.String()
	for _, want := range []string{
		"\x1b]7577;pid=4242:time=1795543200:argv=",
		"\x1b]7501;state=working:app=orka:",
		"\x1b]7501;state=done:app=orka:",
		"\x1b]7577;pid=4242:time=1795543200:clear=1:mac=",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stderr = %q, missing %q", got, want)
		}
	}
}

func TestTaskWaitSkipsResumeWhenTokenFlagPassed(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")

	srv := waitPhaseServer("Succeeded")
	defer srv.Close()

	var stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	root.SetArgs([]string{"task", "wait", "example-task", "--server", srv.URL, "--token", "secret-bearer-token"})
	if err := root.Execute(); err != nil {
		t.Fatalf("task wait error = %v", err)
	}

	got := stderr.String()
	if strings.Contains(got, "\x1b]7577;") {
		t.Fatalf("expected no OSC 7577 emission when --token is set, got %q", got)
	}
	if !strings.Contains(got, "\x1b]7501;state=done:app=orka:") {
		t.Fatalf("expected OSC 7501 done report, got %q", got)
	}
}

func TestTaskFollowEmitsOSCBlockedDoneAndResumeCursor(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":5,\"type\":\"ApprovalRequested\",\"severity\":\"warning\",\"summary\":\"Approve git push\"}\n\n")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":6,\"type\":\"ApprovalApproved\",\"severity\":\"info\",\"summary\":\"Approved\"}\n\n")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":7,\"type\":\"TaskSucceeded\",\"severity\":\"info\",\"summary\":\"Done\"}\n\n")
		_, _ = fmt.Fprint(w, "event: stream_complete\ndata: {}\n\n")
	}))
	defer srv.Close()

	var stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	root.SetArgs([]string{"task", "follow", "demo-task", "--server", srv.URL})
	if err := root.Execute(); err != nil {
		t.Fatalf("task follow error = %v", err)
	}

	got := stderr.String()
	afterCursor := base64.StdEncoding.EncodeToString([]byte("7"))
	for _, want := range []string{
		"\x1b]7501;state=working:app=orka:",
		"\x1b]7501;state=blocked:app=orka:kind=permission:",
		"\x1b]7501;state=done:app=orka:",
		afterCursor,
		"\x1b]7577;pid=4242:time=1795543200:clear=1:mac=",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stderr = %q, missing %q", got, want)
		}
	}
}

func TestTrackerEmitsChildOSC7501Records(t *testing.T) {
	withMockTerminalOSC(t, "")
	var buf bytes.Buffer
	tr := newTracker(&buf, VerbosityDefault, false)
	tr.osc = newTerminalOSC(&buf)

	tr.handleEvent(client.SSEEvent{Event: "tool_call", Data: `{"id":"call-1","name":"delegate_task","args":{"agent":"coder","prompt":"fix bug"}}`})
	tr.handleEvent(client.SSEEvent{Event: "tool_result", Data: `{"id":"call-1","name":"delegate_task","result":{"taskName":"fix-bug-1"}}`})
	tr.handleEvent(client.SSEEvent{Event: "tool_result", Data: `{"id":"call-2","name":"wait_for_task","result":{"name":"fix-bug-1","phase":"Succeeded"}}`})

	got := buf.String()
	for _, want := range []string{
		"\x1b]7501;state=working:id=task/call-1:app=orka:",
		"\x1b]7501;state=clear:id=task/call-1\x1b\\",
		"\x1b]7501;state=working:id=task/fix-bug-1:app=orka:",
		"\x1b]7501;state=done:id=task/fix-bug-1:app=orka:",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("tracker output = %q, missing %q", got, want)
		}
	}
}

func TestTrackerStopClearsUnfinishedChildAndFetchRespectsPhase(t *testing.T) {
	withMockTerminalOSC(t, "")
	var buf bytes.Buffer
	tr := newTracker(&buf, VerbosityDefault, false)
	tr.osc = newTerminalOSC(&buf)

	tr.handleEvent(client.SSEEvent{Event: "tool_call", Data: `{"id":"c1","name":"delegate_task","args":{"agent":"coder","name":"t-unfinished"}}`})
	tr.handleEvent(client.SSEEvent{Event: "tool_call", Data: `{"id":"c2","name":"delegate_task","args":{"agent":"coder","name":"t-failed"}}`})
	tr.handleEvent(client.SSEEvent{Event: "tool_result", Data: `{"id":"c3","name":"fetch_task_output","args":{"name":"t-failed"},"result":{"success":false,"error":"no result yet"}}`})
	tr.handleEvent(client.SSEEvent{Event: "tool_result", Data: `{"id":"c4","name":"fetch_task_output","args":{"name":"t-failed"},"result":{"success":true,"data":{"name":"t-failed","phase":"Failed"}}}`})
	tr.stop()

	got := buf.String()
	if strings.Contains(got, "\x1b]7501;state=done:id=task/t-unfinished:") {
		t.Fatalf("unfinished child should be cleared on stop, not marked done: %q", got)
	}
	if !strings.Contains(got, "\x1b]7501;state=clear:id=task/t-unfinished\x1b\\") {
		t.Fatalf("expected clear for unfinished child on stop, got %q", got)
	}
	if !strings.Contains(got, "\x1b]7501;state=error:id=task/t-failed:app=orka:") {
		t.Fatalf("expected error for failed fetch_task_output phase, got %q", got)
	}
}

func TestTaskFollowStreamCompleteFailureAndCleanEOF(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: stream_complete\ndata: {\"lastSeq\":9,\"type\":\"TaskFailed\"}\n\n")
	}))
	defer srv.Close()

	var stderr bytes.Buffer
	root := newRootCmd()
	root.SetOut(io.Discard)
	root.SetErr(&stderr)
	root.SetArgs([]string{"task", "follow", "demo-task", "--type", "ModelMessage", "--server", srv.URL})
	if err := root.Execute(); err != nil {
		t.Fatalf("task follow error = %v", err)
	}
	if !strings.Contains(stderr.String(), "\x1b]7501;state=error:app=orka:") {
		t.Fatalf("expected error from stream_complete TaskFailed, got %q", stderr.String())
	}

	eofSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":1,\"type\":\"ApprovalRequested\",\"severity\":\"warning\",\"summary\":\"Approve\"}\n\n")
	}))
	defer eofSrv.Close()

	stderr.Reset()
	root2 := newRootCmd()
	root2.SetOut(io.Discard)
	root2.SetErr(&stderr)
	root2.SetArgs([]string{"task", "follow", "demo-task", "--server", eofSrv.URL})
	if err := root2.Execute(); err != nil {
		t.Fatalf("task follow eof error = %v", err)
	}
	if strings.Contains(stderr.String(), "\x1b]7501;state=done:") {
		t.Fatalf("clean EOF without stream_complete must not emit done, got %q", stderr.String())
	}

	sessionSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":1,\"type\":\"TaskSucceeded\",\"severity\":\"info\",\"summary\":\"Turn 1 done\"}\n\n")
		_, _ = fmt.Fprint(w, "event: execution_event\ndata: {\"seq\":2,\"type\":\"TaskStarted\",\"severity\":\"info\",\"summary\":\"Turn 2 running\"}\n\n")
	}))
	defer sessionSrv.Close()

	stderr.Reset()
	root3 := newRootCmd()
	root3.SetOut(io.Discard)
	root3.SetErr(&stderr)
	root3.SetArgs([]string{"session", "follow", "demo-session", "--server", sessionSrv.URL})
	if err := root3.Execute(); err != nil {
		t.Fatalf("session follow error = %v", err)
	}
	gotSession := stderr.String()
	lastDone := strings.LastIndex(gotSession, "\x1b]7501;state=done:")
	lastWorking := strings.LastIndex(gotSession, "\x1b]7501;state=working:")
	if lastDone < 0 || lastWorking < lastDone {
		t.Fatalf("expected session follow to end in working after Turn 2 started (not re-emitting stale Turn 1 done), got %q", gotSession)
	}
}

func TestHasSensitiveResumeFlagsAndEnvContext(t *testing.T) {
	withMockTerminalOSC(t, "abcdefghijklmnopqrstuvwxyz123456")
	oscGetenvFunc = func(key string) string {
		switch key {
		case envOSC7577Token:
			return "abcdefghijklmnopqrstuvwxyz123456"
		case envServer:
			return "https://prod.orka.example"
		case envNamespace:
			return "prod-ns"
		}
		return ""
	}

	root := newRootCmd()
	if err := root.ParseFlags([]string{"--token-file", "/dev/stdin"}); err != nil {
		t.Fatalf("ParseFlags error = %v", err)
	}
	if !hasSensitiveResumeFlags(root) {
		t.Fatal("expected /dev/stdin token-file to be treated as sensitive")
	}

	root2 := newRootCmd()
	argv := appendSafeGlobalResumeFlags(root2, []string{"orka", "task", "follow", "demo"})
	joined := strings.Join(argv, " ")
	if !strings.Contains(joined, "--server https://prod.orka.example") || !strings.Contains(joined, "--namespace prod-ns") {
		t.Fatalf("expected env server/namespace in resume argv, got %q", joined)
	}
}

func TestFirstPendingApprovalSummaryUsesTargetToolAndAction(t *testing.T) {
	got := firstPendingApprovalSummary(map[string]any{
		"approvals": []any{
			map[string]any{
				"status":      "pending",
				"targetTool":  "github_push",
				"riskSummary": "Push branch to origin",
			},
		},
	})
	if got != "Approval required: github_push - Push branch to origin" {
		t.Fatalf("summary = %q", got)
	}
}

func TestResumeProgramNameResolvesRelativePath(t *testing.T) {
	origArgs := os.Args
	origExe := oscExecutableFunc
	t.Cleanup(func() {
		os.Args = origArgs
		oscExecutableFunc = origExe
	})

	oscExecutableFunc = func() (string, error) { return "/workspace/bin/orka", nil }
	os.Args = []string{"./orka"}
	if got := resumeProgramName(); got != "/workspace/bin/orka" {
		t.Fatalf("resumeProgramName() = %q, want /workspace/bin/orka", got)
	}

	os.Args = []string{"orka"}
	if got := resumeProgramName(); got != "orka" {
		t.Fatalf("resumeProgramName() = %q, want orka", got)
	}

	os.Args = []string{"/usr/local/bin/orka"}
	if got := resumeProgramName(); got != "/usr/local/bin/orka" {
		t.Fatalf("resumeProgramName() = %q, want /usr/local/bin/orka", got)
	}
}
