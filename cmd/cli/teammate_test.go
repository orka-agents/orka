package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/cli/client"
)

const (
	teammateTestBearer = "teammate-cli-bearer"
	teammateTestText   = "Which failures started after the deployment?"
	teammateTestPath   = "/api/v1/teammates/installation"
	teammateTestStatus = `{"name":"installation","namespace":"team","uid":"uid-1","status":{"claimGeneration":3,` +
		`"stopGeneration":1,"epoch":4,"observedGeneration":5,"queued":2,"activeEntryID":"entry-9","agentUID":"agent-uid",` +
		`"serviceAccountUID":"account-uid","lastWakeTime":"2026-12-22T09:00:00Z",` +
		`"conditions":[{"type":"Ready","status":"False","reason":"InUse","message":"Agent is shared"}]}}`
)

type teammateCall struct {
	method, path, query, body string
}

type teammateServer struct {
	*httptest.Server
	mu    sync.Mutex
	calls []teammateCall
}

func newTeammateServer(t *testing.T, handle func(http.ResponseWriter, *http.Request) bool) *teammateServer {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	fake := &teammateServer{}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fake.mu.Lock()
		fake.calls = append(fake.calls, teammateCall{r.Method, r.URL.Path, r.URL.RawQuery, string(body)})
		fake.mu.Unlock()
		if handle != nil && handle(w, r) {
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + teammateTestPath:
			_, _ = io.WriteString(w, teammateTestStatus)
		case "POST " + teammateTestPath + "/messages":
			_, _ = io.WriteString(w, `{"entryID":"entry-1","state":"Pending"}`)
		case "POST " + teammateTestPath + "/suspend", "POST " + teammateTestPath + "/resume":
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.Close)
	return fake
}

func (s *teammateServer) seen() []teammateCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]teammateCall(nil), s.calls...)
}

func (s *teammateServer) run(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	var out, errOut bytes.Buffer
	root := newRootCmd()
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&out)
	root.SetErr(&errOut)
	root.SetArgs(append([]string{"--server", s.URL, "--token", teammateTestBearer, "--namespace", "team", "teammate"}, args...))
	err := root.Execute()
	require.NotContains(t, errOut.String(), teammateTestBearer)
	if err != nil {
		require.NotContains(t, err.Error(), teammateTestBearer)
	}
	return out.String(), errOut.String(), err
}

func decodeTeammateSend(t *testing.T, call teammateCall) client.SendTeammateMessageRequest {
	t.Helper()
	require.Equal(t, http.MethodPost, call.method)
	require.Equal(t, teammateTestPath+"/messages", call.path)
	require.Equal(t, "namespace=team", call.query)
	var request client.SendTeammateMessageRequest
	require.NoError(t, json.Unmarshal([]byte(call.body), &request))
	return request
}

func TestTeammateSendReadsStdinAndPinsTheUID(t *testing.T) {
	server := newTeammateServer(t, nil)
	out, errOut, err := server.run(t, teammateTestText+"\n", "send", "installation")
	require.NoError(t, err)
	require.Contains(t, out, "entry-1")
	require.Contains(t, out, "Pending")
	require.NotContains(t, out+errOut, teammateTestText)

	calls := server.seen()
	require.Len(t, calls, 2)
	require.Equal(t, teammateCall{http.MethodGet, teammateTestPath, "namespace=team", ""}, calls[0])
	request := decodeTeammateSend(t, calls[1])
	require.Equal(t, "uid-1", request.UID)
	require.Equal(t, teammateTestText, request.Text)
	require.NoError(t, uuid.Validate(request.IdempotencyKey))
}

func TestTeammateSendUsesANewKeyForEachMessage(t *testing.T) {
	server := newTeammateServer(t, nil)
	for range 2 {
		_, _, err := server.run(t, teammateTestText, "send", "installation", "--uid", "uid-1")
		require.NoError(t, err)
	}
	calls := server.seen()
	require.Len(t, calls, 2)
	require.NotEqual(t, decodeTeammateSend(t, calls[0]).IdempotencyKey, decodeTeammateSend(t, calls[1]).IdempotencyKey)
}

func TestTeammateSendRetryKeepsTheRequest(t *testing.T) {
	failures := map[string]func(http.ResponseWriter){
		"server error":     func(w http.ResponseWriter) { http.Error(w, teammateTestText, http.StatusServiceUnavailable) },
		"unusable receipt": func(w http.ResponseWriter) { _, _ = io.WriteString(w, teammateTestText) },
		"dropped connection": func(w http.ResponseWriter) {
			if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
				_ = conn.Close()
			}
		},
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			var posts atomic.Int64
			server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost || posts.Add(1) > 1 {
					return false
				}
				fail(w)
				return true
			})
			_, errOut, err := server.run(t, teammateTestText+"\n", "send", "installation")
			require.Error(t, err)
			require.NotContains(t, err.Error()+errOut, teammateTestText)

			lines := strings.Split(err.Error(), "\n")
			retry := strings.Fields(lines[len(lines)-1])
			require.Equal(t, []string{"orka", "teammate", "send", "installation", "--namespace", "team", "--uid", "uid-1", "--idempotency-key"}, retry[:9])
			_, _, err = server.run(t, teammateTestText+"\n", retry[2:]...)
			require.NoError(t, err)

			calls := server.seen()
			require.Len(t, calls, 3)
			require.Equal(t, calls[1], calls[2])
		})
	}
}

func TestTeammateSendRejectionHasNoRetryCommand(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodPost {
					return false
				}
				http.Error(w, teammateTestText+r.Header.Get("Authorization"), status)
				return true
			})
			out, errOut, err := server.run(t, teammateTestText, "send", "installation")
			require.Error(t, err)
			require.NotContains(t, err.Error(), "--idempotency-key")
			require.NotContains(t, out+errOut+err.Error(), teammateTestText)
		})
	}
}

func TestTeammateSendRejectsInputBeforeAnyRequest(t *testing.T) {
	private := "Private-Question"
	for _, tc := range []struct {
		name, stdin, want string
		args              []string
	}{
		{name: "empty", want: "the message is empty"},
		{name: "blank", stdin: " \n\t\n", want: "the message is empty"},
		{name: "not UTF-8", stdin: private + "\xff", want: "not valid UTF-8"},
		{name: "one byte over", stdin: strings.Repeat("é", teammateMessageMaxBytes/2) + "x\n", want: "exceeds 131072 bytes"},
		{name: "far over", stdin: strings.Repeat("x", 2*teammateMessageMaxBytes), want: "exceeds 131072 bytes"},
		{name: "message argument", args: []string{"installation", private}, want: "read from stdin"},
		{name: "message as the name", args: []string{private}, want: "valid Kubernetes object name"},
		{name: "key without uid", args: []string{"installation", "--idempotency-key", "key-1"}, want: "requires --uid"},
		{name: "empty uid", args: []string{"installation", "--uid", ""}, want: "--uid must be"},
		{name: "empty key", args: []string{"installation", "--uid", "uid-1", "--idempotency-key", ""}, want: "--idempotency-key must be"},
		{name: "unsafe key", args: []string{"installation", "--uid", "uid-1", "--idempotency-key", "key 1"}, want: "--idempotency-key must be"},
		{name: "output format", args: []string{"installation", "-o", "xml"}, want: "unsupported output format"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTeammateServer(t, nil)
			args := tc.args
			if args == nil {
				args = []string{"installation"}
			}
			_, errOut, err := server.run(t, tc.stdin, append([]string{"send"}, args...)...)
			require.ErrorContains(t, err, tc.want)
			require.NotContains(t, errOut+err.Error(), private)
			require.Empty(t, server.seen())
		})
	}
}

func TestTeammateSendPreservesTheMessage(t *testing.T) {
	limit := strings.Repeat("é", teammateMessageMaxBytes/2)
	for name, tc := range map[string]struct{ stdin, want string }{
		"no line break":      {stdin: "question", want: "question"},
		"one line break":     {stdin: "question\n", want: "question"},
		"Windows line break": {stdin: "question\r\n", want: "question"},
		"inner whitespace":   {stdin: "  first <b> & \"c\"\n\n\tsecond\n\n", want: "  first <b> & \"c\"\n\n\tsecond\n"},
		"at the limit":       {stdin: limit + "\r\n", want: limit},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateServer(t, nil)
			_, _, err := server.run(t, tc.stdin, "send", "installation", "--uid", "uid-1")
			require.NoError(t, err)
			calls := server.seen()
			require.Len(t, calls, 1)
			require.Equal(t, tc.want, decodeTeammateSend(t, calls[0]).Text)
		})
	}
}

func TestTeammateSendStdinCannotAlsoCarryACredential(t *testing.T) {
	for _, flag := range []string{"--token-file", "--txn-token-file"} {
		t.Run(flag, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			pipeStdin(t, teammateTestText)
			err := executeCLI(t, "--server", "http://orka.invalid", flag, "-", "teammate", "send", "installation")
			require.ErrorContains(t, err, flag+" - reads stdin, which orka teammate send uses for the message")
			require.NotContains(t, err.Error(), teammateTestText)
		})
	}
}

func TestTeammateSendJSONOutputIsTheReceipt(t *testing.T) {
	server := newTeammateServer(t, nil)
	out, _, err := server.run(t, teammateTestText, "send", "installation", "-o", "json")
	require.NoError(t, err)
	require.JSONEq(t, `{"entryID":"entry-1","state":"Pending"}`, out)
}

func teammatePages(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path != teammateTestPath+"/messages" {
		return false
	}
	page := map[string]string{
		"": `{"messages":[{"id":"m-1","entryID":"entry-1","order":1,"epoch":1,"kind":"message","role":"owner",` +
			`"text":"first\u001b[31m line\nsecond line","createdAt":"2026-12-22T09:12:00Z"}],"next":"m-1"}`,
		"m-1": `{"messages":[{"id":"m-2","entryID":"entry-1","order":2,"epoch":1,"kind":"reply","role":"assistant",` +
			`"text":"The second one.","createdAt":"2026-12-22T09:13:00Z"}],"next":"m-2"}`,
		"m-2": `{"messages":[],"next":"m-2"}`,
	}[r.URL.Query().Get("after")]
	_, _ = io.WriteString(w, page)
	return true
}

func TestTeammateMessagesPrintsOnePageAndTheCursor(t *testing.T) {
	server := newTeammateServer(t, teammatePages)
	out, errOut, err := server.run(t, "", "messages", "installation", "--limit", "1")
	require.NoError(t, err)
	for _, want := range []string{"m-1", "entry-1", "owner / message", "first[31m line", "second line"} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "\x1b")
	require.NotContains(t, out, "m-2")
	require.Equal(t, "Continue with --uid uid-1 --after m-1\n", errOut)
	calls := server.seen()
	require.Len(t, calls, 2)
	require.Equal(t, "limit=1&namespace=team&uid=uid-1", calls[1].query)
}

func TestTeammateMessagesAllReadsEveryPageForOneUID(t *testing.T) {
	server := newTeammateServer(t, teammatePages)
	out, _, err := server.run(t, "", "messages", "installation", "--all", "-o", "json")
	require.NoError(t, err)
	var page client.TeammateMessagePage
	require.NoError(t, json.Unmarshal([]byte(out), &page))
	require.Len(t, page.Messages, 2)
	require.Equal(t, "m-1", page.Messages[0].ID)
	require.Equal(t, "m-2", page.Messages[1].ID)
	require.Equal(t, "m-2", page.Next)
	calls := server.seen()
	require.Len(t, calls, 4)
	for _, call := range calls[1:] {
		require.Contains(t, call.query, "uid=uid-1")
	}
}

func TestTeammateMessagesAllRejectsARepeatedCursor(t *testing.T) {
	server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != teammateTestPath+"/messages" {
			return false
		}
		_, _ = io.WriteString(w, `{"messages":[{"id":"m-1","text":"`+teammateTestText+`"}],"next":"m-1"}`)
		return true
	})
	out, _, err := server.run(t, "", "messages", "installation", "--all")
	require.ErrorContains(t, err, "repeated a message cursor")
	require.NotContains(t, out+err.Error(), teammateTestText)
	require.Len(t, server.seen(), 3)
}

func TestTeammateMessagesReportsAnExpiredCursor(t *testing.T) {
	server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != teammateTestPath+"/messages" {
			return false
		}
		http.Error(w, teammateTestText, http.StatusGone)
		return true
	})
	_, _, err := server.run(t, "", "messages", "installation", "--after", "m-0")
	require.ErrorContains(t, err, "omit --after")
	require.NotContains(t, err.Error(), teammateTestText)
}

func TestTeammateMessagesEmpty(t *testing.T) {
	server := newTeammateServer(t, teammatePages)
	out, errOut, err := server.run(t, "", "messages", "installation", "--after", "m-2")
	require.NoError(t, err)
	require.Equal(t, "No messages.\n", out)
	require.Empty(t, errOut)
}

func TestTeammateMessagesRejectsLimit(t *testing.T) {
	server := newTeammateServer(t, nil)
	for _, limit := range []string{"0", "-1"} {
		_, _, err := server.run(t, "", "messages", "installation", "--limit", limit)
		require.ErrorContains(t, err, "--limit must be at least 1")
	}
	require.Empty(t, server.seen())
}

func TestTeammateStatusOutput(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	server := newTeammateServer(t, nil)
	out, _, err := server.run(t, "", "status", "installation")
	require.NoError(t, err)
	lastWake := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC).Local().Format("2006-01-02 15:04:05")
	shown := strings.Join(strings.Fields(out), " ")
	for _, want := range []string{
		"Name: installation", "Namespace: team", "UID: uid-1", "Ready: False / InUse — Agent is shared",
		"claimGeneration: 3", "stopGeneration: 1", "epoch: 4", "observedGeneration: 5", "queued: 2",
		"activeEntryID: entry-9", "agentUID: agent-uid", "serviceAccountUID: account-uid", "lastWakeTime: " + lastWake + " (",
	} {
		require.Contains(t, shown, want)
	}
	out, _, err = server.run(t, "", "status", "installation", "-o", "json")
	require.NoError(t, err)
	require.JSONEq(t, teammateTestStatus, out)
}

func TestTeammateStatusOutputWithoutOptionalFields(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	for name, tc := range map[string]struct {
		status, want string
		absent       []string
	}{
		"idle": {
			status: `{"claimGeneration":0,"stopGeneration":0,"epoch":0,"observedGeneration":0,"queued":0,"conditions":[]}`,
			want:   "queued: 0",
			absent: []string{"activeEntryID", "agentUID", "serviceAccountUID", "lastWakeTime", "Conditions"},
		},
		"older server": {
			status: `{"claimGeneration":3,"stopGeneration":0,"epoch":1,"observedGeneration":1,"conditions":[]}`,
			want:   "claimGeneration: 3",
			absent: []string{"queued", "activeEntryID", "lastWakeTime"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			detail := `{"name":"installation","namespace":"team","uid":"uid-1","status":` + tc.status + `}`
			server := newTeammateServer(t, func(w http.ResponseWriter, _ *http.Request) bool {
				_, _ = io.WriteString(w, detail)
				return true
			})
			out, _, err := server.run(t, "", "status", "installation")
			require.NoError(t, err)
			require.Contains(t, strings.Join(strings.Fields(out), " "), tc.want)
			for _, absent := range tc.absent {
				require.NotContains(t, out, absent)
			}
			out, _, err = server.run(t, "", "status", "installation", "-o", "json")
			require.NoError(t, err)
			require.JSONEq(t, detail, out)
		})
	}
}

func TestTeammateSuspendAndResumePinTheUID(t *testing.T) {
	for action, want := range map[string]string{
		"suspend": "Suspend requested for installation",
		"resume":  "Resume requested for installation",
	} {
		t.Run(action, func(t *testing.T) {
			server := newTeammateServer(t, nil)
			out, _, err := server.run(t, "", action, "installation")
			require.NoError(t, err)
			require.Contains(t, out, want)
			calls := server.seen()
			require.Len(t, calls, 2)
			require.Equal(t, teammateCall{http.MethodPost, teammateTestPath + "/" + action, "namespace=team", `{"uid":"uid-1"}`}, calls[1])

			_, _, err = server.run(t, "", action, "installation", "--uid", "uid-old")
			require.NoError(t, err)
			calls = server.seen()
			require.Len(t, calls, 3)
			require.Equal(t, `{"uid":"uid-old"}`, calls[2].body)
		})
	}
}
