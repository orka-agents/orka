package providerproxy

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

const sampleResponseUsage = `{"input_tokens":1500,"input_tokens_details":{"cached_tokens":1024},"output_tokens":125,"output_tokens_details":{"reasoning_tokens":100},"total_tokens":1625}`

func usageFrame(kind, counts string) string {
	return "event: response." + kind + "\n" + `data: {"type":"response.` + kind + `","response":{"status":"` + kind + `","usage":` + counts + `}}` + "\n\n"
}

func TestResponsesUsageFragments(t *testing.T) {
	frame := usageFrame("completed", sampleResponseUsage)
	delta := `data: {"type":"response.output_text.delta","delta":"response.completed","usage":` + sampleResponseUsage + "}\n\n"
	for name, stream := range map[string]string{
		"LF":        frame,
		"CRLF":      strings.ReplaceAll(frame, "\n", "\r\n"),
		"CR":        strings.ReplaceAll(frame, "\n", "\r"),
		"multiline": strings.Replace(frame, `,"response"`, ",\ndata: \"response\"", 1),
		"data only": strings.TrimPrefix(frame, "event: response.completed\n"),
		"escaped":   strings.ReplaceAll(strings.TrimPrefix(frame, "event: response.completed\n"), "completed", `co\u006dpleted`),
		"deltas":    ": ping\n\n" + delta + frame + "data: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			for split := 0; split <= len(stream); split++ {
				var scan ResponsesUsageScanner
				var got bytes.Buffer
				w := io.MultiWriter(&scan, &got)
				for _, part := range []string{stream[:split], stream[split:]} {
					if n, err := io.WriteString(w, part); err != nil || n != len(part) {
						t.Fatalf("split %d: wrote %d, %v", split, n, err)
					}
				}
				u, ok := scan.Result()
				if !ok || u.Incomplete || u.InputTokens != 1500 || u.OutputTokens != 125 || u.CachedInputTokens == nil || *u.CachedInputTokens != 1024 || got.String() != stream {
					t.Fatalf("split %d: unexpected counts or modified stream: %+v, %v", split, u, ok)
				}
			}
		})
	}
}

func TestResponsesUsageMissingOptionalCounts(t *testing.T) {
	for _, kind := range []string{"completed", "incomplete", "failed"} {
		var scan ResponsesUsageScanner
		stream := usageFrame(kind, `{"input_tokens":0,"output_tokens":0,"total_tokens":0}`)
		for i := range len(stream) {
			_, _ = scan.Write([]byte{stream[i]})
		}
		u, ok := scan.Result()
		if !ok || u.Incomplete != (kind != "completed") || u.CachedInputTokens != nil || u.InputTokens != 0 || u.OutputTokens != 0 {
			t.Fatalf("%s: unexpected counts: %+v, %v", kind, u, ok)
		}
	}
}

func TestResponsesUsageRejectsAmbiguity(t *testing.T) {
	frame := usageFrame("completed", sampleResponseUsage)
	for name, stream := range map[string]string{
		"empty":                    "",
		"only delta":               `data: {"type":"response.output_text.delta","delta":"response.completed","usage":` + sampleResponseUsage + "}\n\n",
		"truncated":                strings.TrimSuffix(frame, "\n"),
		"truncated suffix":         frame + "data: {",
		"two completions":          frame + frame,
		"two events":               "event: response.completed\n" + frame,
		"status":                   strings.Replace(frame, `"status":"completed"`, `"status":"failed"`, 1),
		"event":                    strings.Replace(frame, "response.completed", "response.failed", 1),
		"duplicate type":           strings.Replace(frame, `"type"`, `"type":"response.failed","type"`, 1),
		"duplicate usage":          strings.Replace(frame, `"usage"`, `"usage":null,"usage"`, 1),
		"duplicate field":          strings.Replace(frame, `"input_tokens"`, `"input_\u0074okens":5,"input_tokens"`, 1),
		"duplicate detail":         strings.Replace(frame, `"cached_tokens"`, `"cached_tokens":0,"cached_tokens"`, 1),
		"null usage":               usageFrame("completed", "null"),
		"missing output":           usageFrame("completed", `{"input_tokens":3,"total_tokens":3}`),
		"null count":               strings.Replace(frame, "1024", "null", 1),
		"cache exceeds input":      strings.Replace(frame, "1024", "1501", 1),
		"reasoning exceeds output": strings.Replace(frame, ":100", ":126", 1),
		"fraction":                 strings.Replace(frame, "1024", "1.0", 1),
		"negative":                 strings.Replace(frame, "1024", "-1", 1),
		"string":                   strings.Replace(frame, "1024", `"4"`, 1),
		"overflow":                 usageFrame("completed", `{"input_tokens":1099511627777,"output_tokens":0,"total_tokens":1099511627777}`),
		"incorrect total":          strings.Replace(frame, "1625", "1624", 1),
		"oversize":                 "data: " + strings.Repeat("a", maxResponsesFrame) + "\n\n" + frame,
		"terminal error":           frame + "data: {\"type\":\"error\"}\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			var scan ResponsesUsageScanner
			if n, err := io.WriteString(&scan, stream); err != nil || n != len(stream) {
				t.Fatalf("observer blocked relay: %d, %v", n, err)
			}
			if _, ok := scan.Result(); ok {
				t.Fatal("accepted ambiguous usage")
			}
		})
	}
}

func BenchmarkResponsesUsage(b *testing.B) {
	delta := []byte("event: response.output_text.delta\n" + `data: {"type":"response.output_text.delta","delta":"some text"}` + "\n\n")
	stream := append(bytes.Repeat(delta, 1024), usageFrame("completed", sampleResponseUsage)...)
	b.ReportAllocs()
	b.SetBytes(int64(len(stream)))
	for b.Loop() {
		var scan ResponsesUsageScanner
		_, _ = scan.Write(stream)
		if _, ok := scan.Result(); !ok {
			b.Fatal("missing usage")
		}
	}
}
