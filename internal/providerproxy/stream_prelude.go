package providerproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	StreamPreludeMaxEventBytes = 64 << 10
	preludeSkipAfterBytes      = 4 << 10
	preludeTypePrefixBytes     = 64
)

var preludeDataPrefixes = [...]struct {
	kind   string
	prefix []byte
}{
	{"response.created", []byte(`{"type":"response.created"`)},
	{"response.in_progress", []byte(`{"type":"response.in_progress"`)},
}

type PreludeVerdict uint8

const (
	PreludePending PreludeVerdict = iota
	PreludeEnded
	PreludeRateLimited
)

type StreamPrelude struct {
	line          []byte
	event         []byte
	data          []byte
	hasData       bool
	eventBytes    int
	prefixChecked bool
	skipping      bool
	preludeKind   string
	verdict       PreludeVerdict
}

func (p *StreamPrelude) Verdict() PreludeVerdict {
	return p.verdict
}

func (p *StreamPrelude) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 && p.verdict == PreludePending {
		end := bytes.IndexByte(b, '\n')
		chunk, lineEnds := b, end >= 0
		if lineEnds {
			chunk = b[:end]
		}
		if room := preludeSkipAfterBytes - len(p.line); !p.skipping && !p.prefixChecked && room > 0 && len(chunk) > room {
			chunk, lineEnds = chunk[:room], false
		}
		b = b[len(chunk):]
		if lineEnds {
			b = b[1:]
		}
		if !p.skipping {
			p.eventBytes += len(chunk)
			if lineEnds {
				p.eventBytes++
			}
			if p.eventBytes > StreamPreludeMaxEventBytes {
				p.decide(PreludeEnded)
				break
			}
			p.line = append(p.line, chunk...)
			p.checkPreludePrefix()
		}
		if !lineEnds || p.verdict != PreludePending {
			continue
		}
		if p.skipping {
			p.skipping = false
			p.hasData = true
			p.prefixChecked = false
			continue
		}
		p.endLine()
	}
	return n, nil
}

func (p *StreamPrelude) End() {
	if p.verdict != PreludePending || p.skipping {
		return
	}
	if len(p.line) > 0 {
		p.endLine()
	}
	if p.verdict == PreludePending {
		p.dispatch()
	}
}

func (p *StreamPrelude) checkPreludePrefix() {
	if p.prefixChecked || len(p.line) < preludeSkipAfterBytes {
		return
	}
	p.prefixChecked = true
	value, ok := bytes.CutPrefix(p.line, []byte("data:"))
	if !ok {
		return
	}
	kind := preludeDataKind(value)
	if kind == "" {
		return
	}
	if p.hasData || (len(p.event) > 0 && string(p.event) != kind) {
		p.decide(PreludeEnded)
		return
	}
	p.preludeKind = kind
	p.skipping = true
	p.line = p.line[:0]
}

func preludeDataKind(value []byte) string {
	compact := make([]byte, 0, preludeTypePrefixBytes)
	for _, c := range value {
		if len(compact) == cap(compact) {
			break
		}
		if c != ' ' && c != '\t' && c != '\r' {
			compact = append(compact, c)
		}
	}
	for _, candidate := range preludeDataPrefixes {
		rest, ok := bytes.CutPrefix(compact, candidate.prefix)
		if ok && len(rest) > 0 && (rest[0] == ',' || rest[0] == '}') {
			return candidate.kind
		}
	}
	return ""
}

func (p *StreamPrelude) endLine() {
	line := bytes.TrimSuffix(p.line, []byte{'\r'})
	p.line = p.line[:0]
	p.prefixChecked = false
	switch {
	case len(line) == 0:
		p.dispatch()
	case line[0] == ':':
	default:
		field, value, _ := bytes.Cut(line, []byte{':'})
		value = bytes.TrimPrefix(value, []byte{' '})
		switch string(field) {
		case "event":
			if p.preludeKind != "" && string(value) != p.preludeKind {
				p.decide(PreludeEnded)
				return
			}
			p.event = append(p.event[:0], value...)
		case "data":
			if p.preludeKind != "" {
				p.decide(PreludeEnded)
				return
			}
			if p.hasData {
				p.data = append(p.data, '\n')
			}
			p.data = append(p.data, value...)
			p.hasData = true
		}
	}
}

func (p *StreamPrelude) dispatch() {
	if p.hasData && p.preludeKind == "" {
		if verdict := classifyPreludeEvent(string(p.event), p.data); verdict != PreludePending {
			p.decide(verdict)
			return
		}
	}
	p.event = p.event[:0]
	p.data = p.data[:0]
	p.hasData = false
	p.eventBytes = 0
	p.preludeKind = ""
}

func (p *StreamPrelude) decide(verdict PreludeVerdict) {
	*p = StreamPrelude{verdict: verdict}
}

var rateLimitErrorCodes = map[string]bool{
	"rate_limit_exceeded": true,
	"429":                 true,
}

const rateLimitErrorType = "rate_limit_error"

func classifyPreludeEvent(name string, data []byte) PreludeVerdict {
	fields, ok := decodeUniqueObject(data)
	if !ok {
		return PreludeEnded
	}
	kind := name
	if raw, present := fields["type"]; present {
		dataType, ok := jsonString(raw)
		if !ok || (kind != "" && kind != dataType) {
			return PreludeEnded
		}
		kind = dataType
	}
	if _, present := fields["error"]; kind == "" && present {
		kind = "error"
	}
	var signals errorSignals
	switch kind {
	case "response.created", "response.in_progress":
		return PreludePending
	case "error":
		signals.code(fields["code"])
		signals.object(fields["error"])
	case "response.failed":
		signals.object(fields["error"])
		if !isJSONNull(fields["response"]) {
			response, ok := decodeUniqueObject(fields["response"])
			if !ok || !emptyOutput(response["output"]) || !noOutputTokens(response["usage"]) {
				return PreludeEnded
			}
			signals.object(response["error"])
		}
	default:
		return PreludeEnded
	}
	if signals.rateLimited() {
		return PreludeRateLimited
	}
	return PreludeEnded
}

type errorSignals struct {
	codes   []string
	types   []string
	invalid bool
}

func (s *errorSignals) code(raw json.RawMessage) {
	if isJSONNull(raw) {
		return
	}
	if text, ok := jsonString(raw); ok {
		s.codes = append(s.codes, text)
		return
	}
	var number json.Number
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&number) != nil {
		s.invalid = true
		return
	}
	s.codes = append(s.codes, number.String())
}

func (s *errorSignals) object(raw json.RawMessage) {
	if isJSONNull(raw) {
		return
	}
	if _, ok := jsonString(raw); ok {
		return
	}
	fields, ok := decodeUniqueObject(raw)
	if !ok {
		s.invalid = true
		return
	}
	s.code(fields["code"])
	if isJSONNull(fields["type"]) {
		return
	}
	errorType, ok := jsonString(fields["type"])
	if !ok {
		s.invalid = true
		return
	}
	s.types = append(s.types, errorType)
}

func (s *errorSignals) rateLimited() bool {
	if s.invalid {
		return false
	}
	if len(s.codes) > 0 {
		for _, code := range s.codes {
			if !rateLimitErrorCodes[code] {
				return false
			}
		}
		return true
	}
	if len(s.types) == 0 {
		return false
	}
	for _, errorType := range s.types {
		if errorType != rateLimitErrorType {
			return false
		}
	}
	return true
}

func emptyOutput(raw json.RawMessage) bool {
	if isJSONNull(raw) {
		return true
	}
	var items []json.RawMessage
	return json.Unmarshal(raw, &items) == nil && len(items) == 0
}

func noOutputTokens(raw json.RawMessage) bool {
	if isJSONNull(raw) {
		return true
	}
	usage, ok := decodeUniqueObject(raw)
	if !ok {
		return false
	}
	tokens := usage["output_tokens"]
	if isJSONNull(tokens) {
		return true
	}
	var count json.Number
	decoder := json.NewDecoder(bytes.NewReader(tokens))
	decoder.UseNumber()
	if decoder.Decode(&count) != nil {
		return false
	}
	value, err := count.Float64()
	return err == nil && value == 0
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func jsonString(raw json.RawMessage) (string, bool) {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func decodeUniqueObject(raw []byte) (map[string]json.RawMessage, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return nil, false
		}
		key, ok := token.(string)
		if !ok {
			return nil, false
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return nil, false
		}
		fields[key] = value
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, false
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return nil, false
	}
	return fields, true
}

func RetryAfter(header http.Header, now time.Time) (time.Duration, bool) {
	longest := time.Duration(-1)
	for _, name := range [...]string{"Retry-After-Ms", "X-Ms-Retry-After-Ms"} {
		for _, raw := range header.Values(name) {
			ms, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
			if err != nil || ms < 0 || math.IsNaN(ms) || math.IsInf(ms, 0) {
				continue
			}
			if ms >= float64(math.MaxInt64/int64(time.Millisecond)) {
				return math.MaxInt64, true
			}
			longest = max(longest, time.Duration(math.Ceil(ms))*time.Millisecond)
		}
	}
	for _, raw := range header.Values("Retry-After") {
		value := strings.TrimSpace(raw)
		if at, err := http.ParseTime(value); err == nil {
			longest = max(longest, at.Sub(now), 0)
			continue
		}
		seconds, err := strconv.ParseUint(value, 10, 64)
		if errors.Is(err, strconv.ErrRange) || (err == nil && seconds >= uint64(math.MaxInt64/int64(time.Second))) {
			return math.MaxInt64, true
		}
		if err == nil {
			longest = max(longest, time.Duration(seconds)*time.Second)
		}
	}
	return longest, longest >= 0
}
