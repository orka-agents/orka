package providerproxy

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

const (
	maxResponsesFrame   = 1 << 20
	maxResponsesTokens  = 1 << 40
	responsesCompleted  = "response.completed"
	responsesIncomplete = "response.incomplete"
	responsesFailed     = "response.failed"
	responsesError      = "error"
)

type ResponsesUsage struct {
	InputTokens       int64
	OutputTokens      int64
	CachedInputTokens *int64
	Incomplete        bool
}

type ResponsesUsageScanner struct {
	line    []byte
	data    []byte
	event   []byte
	size    int
	hasData bool
	skipLF  bool
	seen    bool
	invalid bool
	usage   ResponsesUsage
}

func (s *ResponsesUsageScanner) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 && !s.invalid {
		if s.skipLF {
			s.skipLF = false
			if p[0] == '\n' {
				p = p[1:]
				continue
			}
		}
		end := bytes.IndexAny(p, "\r\n")
		length := end
		if end < 0 {
			length = len(p)
		}
		if length > maxResponsesFrame-s.size {
			s.invalid = true
			break
		}
		s.size += length
		if end < 0 {
			s.line = append(s.line, p...)
			break
		}
		line := p[:end]
		s.skipLF = p[end] == '\r'
		p = p[end+1:]
		if len(s.line) > 0 {
			line = append(s.line, line...)
		}
		s.readLine(line)
		s.line = s.line[:0]
	}
	if s.invalid {
		*s = ResponsesUsageScanner{invalid: true}
	}
	return n, nil
}

func (s *ResponsesUsageScanner) readLine(line []byte) {
	if len(line) == 0 {
		s.dispatch()
		s.data = s.data[:0]
		s.event = s.event[:0]
		s.size = 0
		s.hasData = false
		return
	}
	s.size++
	if s.size > maxResponsesFrame {
		s.invalid = true
		return
	}
	name, value, _ := bytes.Cut(line, []byte{':'})
	value = bytes.TrimPrefix(value, []byte{' '})
	switch string(name) {
	case "event":
		if len(s.event) != 0 {
			s.invalid = true
			return
		}
		s.event = append(s.event, value...)
	case "data":
		if s.hasData {
			s.data = append(s.data, '\n')
		}
		s.data = append(s.data, value...)
		s.hasData = true
	}
}

func usageTerminal(kind string) bool {
	switch kind {
	case responsesCompleted, responsesIncomplete, responsesFailed, responsesError:
		return true
	default:
		return false
	}
}

func (s *ResponsesUsageScanner) dispatch() {
	if !s.hasData || bytes.Equal(s.data, []byte("[DONE]")) {
		s.invalid = usageTerminal(string(s.event))
		return
	}
	if !usageTerminal(string(s.event)) && !bytes.Contains(s.data, []byte(responsesCompleted)) &&
		!bytes.Contains(s.data, []byte(responsesIncomplete)) && !bytes.Contains(s.data, []byte(responsesFailed)) &&
		!bytes.Contains(s.data, []byte(`"error"`)) && !bytes.Contains(s.data, []byte(`\u`)) {
		return
	}
	root, ok := decodeUniqueObject(s.data)
	kind, typed := jsonString(root["type"])
	if !ok || !typed || kind == "" || len(s.event) != 0 && kind != string(s.event) {
		s.invalid = true
		return
	}
	if !usageTerminal(kind) {
		return
	}
	if s.seen || kind == responsesError {
		s.invalid = true
		return
	}
	s.usage, s.seen = parseResponsesUsage(root["response"], kind)
	s.invalid = !s.seen
}

func (s *ResponsesUsageScanner) Result() (ResponsesUsage, bool) {
	if !s.seen || s.invalid || s.size != 0 {
		return ResponsesUsage{}, false
	}
	return s.usage, true
}

func parseResponsesUsage(raw json.RawMessage, event string) (ResponsesUsage, bool) {
	response, ok := decodeUniqueObject(raw)
	if !ok {
		return ResponsesUsage{}, false
	}
	if raw, exists := response["status"]; exists {
		status, ok := jsonString(raw)
		if !ok || status != strings.TrimPrefix(event, "response.") {
			return ResponsesUsage{}, false
		}
	}
	usage, usageOK := decodeUniqueObject(response["usage"])
	input, inputOK := parseResponsesCount(usage["input_tokens"])
	output, outputOK := parseResponsesCount(usage["output_tokens"])
	total, totalOK := parseResponsesCount(usage["total_tokens"])
	if !usageOK || !inputOK || !outputOK || !totalOK || total != input+output {
		return ResponsesUsage{}, false
	}
	cached, cachedOK := parseResponsesDetail(usage, "input_tokens_details", "cached_tokens", input)
	_, reasoningOK := parseResponsesDetail(usage, "output_tokens_details", "reasoning_tokens", output)
	if !cachedOK || !reasoningOK {
		return ResponsesUsage{}, false
	}
	return ResponsesUsage{InputTokens: input, OutputTokens: output, CachedInputTokens: cached, Incomplete: event != responsesCompleted}, true
}

func parseResponsesDetail(usage map[string]json.RawMessage, group, key string, limit int64) (*int64, bool) {
	raw, exists := usage[group]
	if !exists {
		return nil, true
	}
	details, ok := decodeUniqueObject(raw)
	if !ok {
		return nil, false
	}
	value, exists := details[key]
	if !exists {
		return nil, true
	}
	count, ok := parseResponsesCount(value)
	if !ok || count > limit {
		return nil, false
	}
	return &count, true
}

func parseResponsesCount(raw json.RawMessage) (int64, bool) {
	count, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil || count > maxResponsesTokens {
		return 0, false
	}
	return int64(count), true
}
