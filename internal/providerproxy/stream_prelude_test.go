package providerproxy

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"
)

const (
	preludeCreated    = "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	preludeInProgress = "event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"output\":[]}}\n\n"
	preludeDelta      = "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hello\"}\n\n"
)

func TestStreamPreludeClassification(t *testing.T) {
	t.Parallel()
	oversized := "data: {\"padding\":\"" + strings.Repeat("x", StreamPreludeMaxEventBytes) + "\",\"type\":\"error\",\"code\":\"rate_limit_exceeded\"}\n\n"
	instructions := strings.Repeat("Follow the repository instructions. ", 9000)
	largeCreated := "event: response.created\ndata: {\"type\": \"response.created\", \"response\":{\"instructions\":\"" + instructions + "\",\"output\":[]}}\n\n"
	largeProgress := "data: {\"type\":\"response.in_progress\",\"response\":{\"instructions\":\"" + instructions + "\"}}\n\n"
	largeMismatch := "event: response.in_progress\ndata: {\"type\":\"response.created\",\"response\":{\"instructions\":\"" + instructions + "\"}}\n\n"
	largeTwoLines := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"instructions\":\"" + instructions + "\"}}\ndata: {}\n\n"
	largeUnknown := "data: {\"type\":\"response.output_item.added\",\"item\":{\"text\":\"" + instructions + "\"}}\n\n"
	refusal := "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n"
	for _, tc := range []struct {
		name      string
		stream    string
		written   PreludeVerdict
		afterEnd  PreludeVerdict
		chunkSize int
	}{
		{"error event after prelude", preludeCreated + preludeInProgress + "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"tokens\",\"code\":\"rate_limit_exceeded\",\"message\":\"limit\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"responses error event with top-level code", preludeCreated + "data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"limit\",\"param\":null,\"sequence_number\":2}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"response failed", preludeCreated + "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"resp_1\",\"status\":\"failed\",\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"limit\"},\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"response failed without response object", "data: {\"type\":\"response.failed\",\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"numeric code", "event: error\ndata: {\"error\":{\"code\":429,\"message\":\"limit\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"anthropic error type", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\",\"message\":\"limit\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"comments and CRLF", ": keep-alive\r\n\r\nevent: response.created\r\ndata: {\"type\":\"response.created\"}\r\n\r\nevent: error\r\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\r\n\r\n", PreludeRateLimited, PreludeRateLimited, 0},
		{"byte at a time", preludeCreated + "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 1},
		{"unterminated refusal settles only at end", preludeCreated + "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}", PreludePending, PreludeRateLimited, 0},
		{"prelude only", preludeCreated + preludeInProgress, PreludePending, PreludePending, 0},
		{"refusal after output", preludeCreated + preludeDelta + "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"other error code", preludeCreated + "event: error\ndata: {\"type\":\"error\",\"error\":{\"code\":\"server_error\",\"message\":\"rate limit\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"insufficient quota", "event: error\ndata: {\"error\":{\"type\":\"insufficient_quota\",\"code\":\"insufficient_quota\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"message text only", "event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"rate_limit_exceeded: retry later\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"string error", "event: error\ndata: {\"error\":\"rate_limit_exceeded\"}\n\n", PreludeEnded, PreludeEnded, 0},
		{"string error beside a top-level code", "data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"error\":\"quota\"}\n\n", PreludeEnded, PreludeEnded, 0},
		{"string error beside a nested code", "data: {\"type\":\"response.failed\",\"error\":\"quota\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"},\"output\":[]}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"conflicting codes", "data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"error\":{\"code\":\"server_error\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"conflicting types", "data: {\"type\":\"response.failed\",\"error\":{\"type\":\"rate_limit_error\"},\"response\":{\"error\":{\"type\":\"server_error\"}}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"event name disagrees with data type", "event: response.created\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\nevent: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"duplicate keys", "data: {\"type\":\"response.created\",\"type\":\"error\",\"code\":\"rate_limit_exceeded\"}\n\n", PreludeEnded, PreludeEnded, 0},
		{"malformed JSON", "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}\n\n", PreludeEnded, PreludeEnded, 0},
		{"failed response with output", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"},\"output\":[{\"type\":\"message\"}]}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"failed response with output tokens", "event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"error\":{\"code\":\"rate_limit_exceeded\"},\"output\":[],\"usage\":{\"output_tokens\":3}}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"chat completion chunk", "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[]}\n\n", PreludeEnded, PreludeEnded, 0},
		{"done marker", "data: [DONE]\n\n", PreludeEnded, PreludeEnded, 0},
		{"anthropic message start", "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{}}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"rate_limit_error\"}}\n\n", PreludeEnded, PreludeEnded, 0},
		{"oversized event", oversized, PreludeEnded, PreludeEnded, 0},
		{"large prelude events", largeCreated + largeProgress + refusal, PreludeRateLimited, PreludeRateLimited, 0},
		{"large prelude events in small chunks", largeCreated + largeProgress + refusal, PreludeRateLimited, PreludeRateLimited, 7},
		{"large prelude without a refusal", largeCreated + largeProgress, PreludePending, PreludePending, 0},
		{"large prelude cut off", largeCreated[:len(largeCreated)/2], PreludePending, PreludePending, 0},
		{"large prelude event name mismatch", largeMismatch + refusal, PreludeEnded, PreludeEnded, 0},
		{"large prelude with a second data line", largeTwoLines + refusal, PreludeEnded, PreludeEnded, 0},
		{"large output event", largeUnknown + refusal, PreludeEnded, PreludeEnded, 0},
		{"code decides over a rate-limit type name", "event: error\ndata: {\"error\":{\"type\":\"requests\",\"code\":\"rate_limit_exceeded\"}}\n\n", PreludeRateLimited, PreludeRateLimited, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var prelude StreamPrelude
			step := tc.chunkSize
			if step == 0 {
				step = len(tc.stream)
			}
			for start := 0; start < len(tc.stream); start += step {
				if _, err := prelude.Write([]byte(tc.stream[start:min(start+step, len(tc.stream))])); err != nil {
					t.Fatal(err)
				}
			}
			if got := prelude.Verdict(); got != tc.written {
				t.Fatalf("verdict after writes = %d, want %d", got, tc.written)
			}
			prelude.End()
			if got := prelude.Verdict(); got != tc.afterEnd {
				t.Fatalf("verdict after end = %d, want %d", got, tc.afterEnd)
			}
		})
	}
}

func TestStreamPreludeIgnoresBytesAfterVerdict(t *testing.T) {
	t.Parallel()
	var prelude StreamPrelude
	_, _ = prelude.Write([]byte(preludeDelta))
	if prelude.Verdict() != PreludeEnded {
		t.Fatalf("verdict = %d, want ended at the first output event", prelude.Verdict())
	}
	_, _ = prelude.Write([]byte("event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\"}}\n\n"))
	prelude.End()
	if prelude.Verdict() != PreludeEnded || prelude.line != nil || prelude.data != nil {
		t.Fatalf("verdict changed or buffers kept after the prelude ended: %d", prelude.Verdict())
	}
}

func TestRetryAfterParsing(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		header http.Header
		want   time.Duration
		ok     bool
	}{
		{"none", http.Header{}, 0, false},
		{"invalid", http.Header{"Retry-After": {"soon"}, "Retry-After-Ms": {"NaN"}}, 0, false},
		{"seconds", http.Header{"Retry-After": {"3"}}, 3 * time.Second, true},
		{"ms_rounds_up", http.Header{"Retry-After-Ms": {"1.2"}}, 2 * time.Millisecond, true},
		{"longest", http.Header{"Retry-After": {"1"}, "X-Ms-Retry-After-Ms": {"1500"}}, 1500 * time.Millisecond, true},
		{"past_date", http.Header{"Retry-After": {now.Add(-time.Minute).Format(http.TimeFormat)}}, 0, true},
		{"date", http.Header{"Retry-After": {now.Add(7 * time.Second).Format(http.TimeFormat)}}, 7 * time.Second, true},
		{"negative_ms", http.Header{"Retry-After-Ms": {"-5"}}, 0, false},
		{"seconds_past_int64", http.Header{"Retry-After": {"9223372036854775808"}}, math.MaxInt64, true},
		{"seconds_past_uint64", http.Header{"Retry-After": {"99999999999999999999"}}, math.MaxInt64, true},
		{"signed_seconds", http.Header{"Retry-After": {"+5"}}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := RetryAfter(tc.header, now)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Fatalf("got %v,%t want %v,%t", got, ok, tc.want, tc.ok)
			}
		})
	}
}
