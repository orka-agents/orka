package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const (
	teammateTestToken  = "teammate-test-bearer"
	teammateTestText   = "teammate-private-text"
	teammateTestEchoed = "teammate-echoed-body"
)

func teammateCalls(c *Client) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"get": func(ctx context.Context) error {
			_, err := c.GetTeammate(ctx, "installation")
			return err
		},
		"list": func(ctx context.Context) error {
			_, err := c.ListTeammateMessages(ctx, "installation", ListTeammateMessagesOptions{UID: "uid-1"})
			return err
		},
		"send": func(ctx context.Context) error {
			_, err := c.SendTeammateMessage(ctx, "installation", SendTeammateMessageRequest{
				UID: "uid-1", Text: teammateTestText, IdempotencyKey: "key-1",
			})
			return err
		},
		"suspend": func(ctx context.Context) error { return c.SuspendTeammate(ctx, "installation", "uid-1") },
		"resume":  func(ctx context.Context) error { return c.ResumeTeammate(ctx, "installation", "uid-1") },
	}
}

func requireNoPrivateTeammateText(t *testing.T, err error) {
	t.Helper()
	require.Error(t, err)
	for _, private := range []string{teammateTestToken, teammateTestText, teammateTestEchoed} {
		require.NotContains(t, err.Error(), private)
	}
}

func TestTeammateRequestContract(t *testing.T) {
	type seenRequest struct {
		method, path, query, contentType, body string
	}
	for _, tc := range []struct {
		name, response string
		call           func(context.Context, *Client) (any, error)
		want           seenRequest
		wantResult     any
	}{
		{
			name:     "status",
			response: `{"name":"installation","namespace":"team","uid":"uid-1","status":{"queued":2}}`,
			call:     func(ctx context.Context, c *Client) (any, error) { return c.GetTeammate(ctx, "installation") },
			want:     seenRequest{method: http.MethodGet, path: "/api/v1/teammates/installation", query: "namespace=team"},
			wantResult: &TeammateDetail{
				Name: "installation", Namespace: "team", UID: "uid-1", Status: map[string]any{"queued": float64(2)},
			},
		},
		{
			name: "messages",
			response: `{"messages":[{"id":"m-1","entryID":"e-1","order":3,"epoch":2,"kind":"message","role":"owner",` +
				`"text":"hello","createdAt":"2026-12-22T09:12:00Z"}],"next":"m-1"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.ListTeammateMessages(ctx, "installation", ListTeammateMessagesOptions{UID: "uid-1", After: "m&0", Limit: 5})
			},
			want: seenRequest{
				method: http.MethodGet, path: "/api/v1/teammates/installation/messages",
				query: "after=m%260&limit=5&namespace=team&uid=uid-1",
			},
			wantResult: &TeammateMessagePage{
				Messages: []TeammateMessage{{
					ID: "m-1", EntryID: "e-1", Order: 3, Epoch: 2, Kind: "message", Role: "owner",
					Text: "hello", CreatedAt: "2026-12-22T09:12:00Z",
				}},
				Next: "m-1",
			},
		},
		{
			name:     "send",
			response: `{"entryID":"e-1","state":"Pending"}`,
			call: func(ctx context.Context, c *Client) (any, error) {
				return c.SendTeammateMessage(ctx, "installation", SendTeammateMessageRequest{UID: "uid-1", Text: "hello", IdempotencyKey: "key-1"})
			},
			want: seenRequest{
				method: http.MethodPost, path: "/api/v1/teammates/installation/messages", query: "namespace=team",
				contentType: "application/json", body: `{"uid":"uid-1","text":"hello","idempotencyKey":"key-1"}`,
			},
			wantResult: &TeammateReceipt{EntryID: "e-1", State: "Pending"},
		},
		{
			name: "suspend",
			call: func(ctx context.Context, c *Client) (any, error) {
				return nil, c.SuspendTeammate(ctx, "installation", "uid-1")
			},
			want: seenRequest{
				method: http.MethodPost, path: "/api/v1/teammates/installation/suspend", query: "namespace=team",
				contentType: "application/json", body: `{"uid":"uid-1"}`,
			},
		},
		{
			name: "resume",
			call: func(ctx context.Context, c *Client) (any, error) {
				return nil, c.ResumeTeammate(ctx, "installation", "uid-1")
			},
			want: seenRequest{
				method: http.MethodPost, path: "/api/v1/teammates/installation/resume", query: "namespace=team",
				contentType: "application/json", body: `{"uid":"uid-1"}`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen seenRequest
			var authorization string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				seen = seenRequest{
					method: r.Method, path: r.URL.Path, query: r.URL.RawQuery,
					contentType: r.Header.Get("Content-Type"), body: string(body),
				}
				authorization = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusAccepted)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer server.Close()
			result, err := tc.call(t.Context(), NewWithNamespace(server.URL, teammateTestToken, "team"))
			require.NoError(t, err)
			require.Equal(t, tc.want, seen)
			require.Equal(t, "Bearer "+teammateTestToken, authorization)
			require.Equal(t, tc.wantResult, result)
		})
	}
}

func TestTeammateErrorsOmitPrivateText(t *testing.T) {
	for status, want := range map[int]string{
		http.StatusBadRequest:            "invalid",
		http.StatusUnauthorized:          "orka auth login",
		http.StatusForbidden:             "access denied",
		http.StatusNotFound:              "not enabled",
		http.StatusConflict:              "replaced",
		http.StatusPreconditionFailed:    "replaced",
		http.StatusGone:                  "omit --after",
		http.StatusRequestEntityTooLarge: "128 KiB",
		http.StatusTooManyRequests:       "retry after 30 seconds",
		http.StatusInternalServerError:   "Internal Server Error",
		http.StatusServiceUnavailable:    "retry after 30 seconds",
	} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Retry-After", "30")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, teammateTestEchoed+string(body)+r.Header.Get("Authorization"))
			}))
			defer server.Close()
			for name, call := range teammateCalls(NewWithNamespace(server.URL, teammateTestToken, "team")) {
				err := call(t.Context())
				requireNoPrivateTeammateText(t, err)
				var httpErr *HTTPResponseError
				require.ErrorAs(t, err, &httpErr, name)
				require.Equal(t, status, httpErr.StatusCode, name)
				require.ErrorContains(t, err, want, name)
			}
		})
	}
}

func TestTeammateInvalidResponsesOmitPrivateText(t *testing.T) {
	for name, response := range map[string]string{
		"not JSON":     teammateTestEchoed,
		"wrong type":   `"` + teammateTestEchoed + `"`,
		"wrong fields": `{"name":"` + teammateTestEchoed + `","messages":"` + teammateTestEchoed + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, response)
			}))
			defer server.Close()
			calls := teammateCalls(NewWithNamespace(server.URL, teammateTestToken, "team"))
			for _, call := range []string{"get", "list", "send"} {
				requireNoPrivateTeammateText(t, calls[call](t.Context()))
			}
		})
	}
}

func TestTeammateMalformedHTTPOmitsPrivateText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_, _ = io.WriteString(conn, teammateTestEchoed+"\r\n\r\n")
		_ = conn.Close()
	}))
	defer server.Close()
	for _, call := range teammateCalls(NewWithNamespace(server.URL, teammateTestToken, "team")) {
		requireNoPrivateTeammateText(t, call(t.Context()))
	}
}

func TestGetTeammateRejectsAnotherObject(t *testing.T) {
	for name, detail := range map[string]TeammateDetail{
		"name":      {Name: "other", Namespace: "team", UID: "uid-1"},
		"namespace": {Name: "installation", Namespace: "other", UID: "uid-1"},
		"uid":       {Name: "installation", Namespace: "team"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(detail)
			}))
			defer server.Close()
			_, err := NewWithNamespace(server.URL, "", "team").GetTeammate(t.Context(), "installation")
			require.ErrorContains(t, err, "does not describe the requested Teammate")
		})
	}
}

func TestTeammateRequestsDoNotFollowRedirects(t *testing.T) {
	for _, status := range []int{http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var targetRequests atomic.Int64
			target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				targetRequests.Add(1)
			}))
			defer target.Close()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.URL, status)
			}))
			defer server.Close()
			for _, call := range teammateCalls(NewWithNamespace(server.URL, teammateTestToken, "team")) {
				err := call(t.Context())
				requireNoPrivateTeammateText(t, err)
				require.ErrorContains(t, err, "HTTP "+strconv.Itoa(status))
			}
			require.Zero(t, targetRequests.Load())
		})
	}
}

func TestTeammateRecordResponseIsBounded(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(" ", teammateRecordMaxBytes+1))
	}))
	defer server.Close()
	_, err := NewWithNamespace(server.URL, "", "team").GetTeammate(t.Context(), "installation")
	require.ErrorContains(t, err, "exceeds")
}

func TestTeammateRequestReportsInterruption(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, call := range teammateCalls(NewWithNamespace("http://127.0.0.1:1", teammateTestToken, "team")) {
		require.ErrorIs(t, call(ctx), context.Canceled)
	}
}

func TestListTeammateMessagesReturnsAnEmptyList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"messages":null,"next":""}`)
	}))
	defer server.Close()
	page, err := NewWithNamespace(server.URL, "", "team").ListTeammateMessages(t.Context(), "installation", ListTeammateMessagesOptions{})
	require.NoError(t, err)
	require.NotNil(t, page.Messages)
	require.Empty(t, page.Messages)
}
