package redact

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

const (
	maxJSONDocumentDepth    = 64
	jsonContainerProbeBytes = 256
)

var errJSONDocumentTooDeep = errors.New("JSON document nests too deeply to redact by value")

func JSONDocument(document string, redactText func(string) string) (string, bool) {
	trimmed := strings.TrimSpace(document)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') || !json.Valid([]byte(trimmed)) {
		return document, false
	}
	rawBytes := []byte(trimmed)
	leaves, redactedLeaves, splitMask, err := collectSplitStringRedactions(rawBytes, redactText)
	if err != nil {
		return document, false
	}
	state := &jsonRedactionState{
		redactText:     redactText,
		leaves:         leaves,
		redactedLeaves: redactedLeaves,
		splitMask:      splitMask,
	}
	redacted, err := state.redactValue(rawBytes, 0)
	if err != nil {
		return document, false
	}
	start := strings.Index(document, trimmed)
	return document[:start] + string(redacted) + document[start+len(trimmed):], true
}

type jsonRedactionState struct {
	redactText     func(string) string
	leaves         []string
	redactedLeaves []string
	splitMask      map[int]bool
	leafIndex      int
}

func (s *jsonRedactionState) redactValue(raw []byte, depth int) ([]byte, error) {
	switch raw[0] {
	case '"':
		idx := s.leafIndex
		s.leafIndex++
		if s.splitMask[idx] {
			return []byte(`"` + redactedValue + `"`), nil
		}
		if idx < len(s.redactedLeaves) {
			if s.redactedLeaves[idx] == s.leaves[idx] {
				return raw, nil
			}
			return encodeJSONString(s.redactedLeaves[idx])
		}
		var value string
		if idx < len(s.leaves) {
			value = s.leaves[idx]
		} else if err := json.Unmarshal(raw, &value); err != nil {
			return nil, err
		}
		redacted := s.redactText(value)
		if redacted == value {
			return raw, nil
		}
		return encodeJSONString(redacted)
	case '{', '[':
		if depth >= maxJSONDocumentDepth {
			return nil, errJSONDocumentTooDeep
		}
		return s.redactContainer(raw, depth+1)
	default:
		if isJSONNumberStart(raw[0]) {
			value := string(raw)
			if redacted := s.redactText(value); redacted != value {
				return encodeJSONString(redacted)
			}
		}
		return raw, nil
	}
}

func isJSONNumberStart(b byte) bool {
	return b == '-' || (b >= '0' && b <= '9')
}

func (s *jsonRedactionState) redactContainer(raw []byte, depth int) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if _, err := decoder.Token(); err != nil {
		return nil, err
	}
	object := raw[0] == '{'
	var out bytes.Buffer
	out.Grow(len(raw))
	copied := 0
	for decoder.More() {
		var key []byte
		if object {
			previous := int(decoder.InputOffset())
			if _, err := decoder.Token(); err != nil {
				return nil, err
			}
			end := int(decoder.InputOffset())
			offset := bytes.IndexByte(raw[previous:end], '"')
			if offset < 0 {
				return nil, errors.New("JSON object key has no opening quote")
			}
			key = raw[previous+offset : end]
			redactedKey, err := redactJSONStringLeaf(key, s.redactText)
			if err != nil {
				return nil, err
			}
			out.Write(raw[copied : previous+offset])
			out.Write(redactedKey)
			copied = end
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, err
		}
		end := int(decoder.InputOffset())
		start := end - len(value)
		redacted, err := s.redactValue(value, depth)
		if err != nil {
			return nil, err
		}
		if object && jsonKeyRedactsValue(key, value, s.redactText) {
			redacted = []byte(`"` + redactedValue + `"`)
		}
		out.Write(raw[copied:start])
		out.Write(redacted)
		copied = end
	}
	out.Write(raw[copied:])
	return out.Bytes(), nil
}

func redactJSONStringLeaf(raw []byte, redactText func(string) string) ([]byte, error) {
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	redacted := redactText(value)
	if redacted == value {
		return raw, nil
	}
	return encodeJSONString(redacted)
}

func jsonKeyRedactsValue(key, value []byte, redactText func(string) string) bool {
	var decodedKey string
	if err := json.Unmarshal(key, &decodedKey); err != nil {
		return false
	}
	if isJSONNonSecretKey(decodedKey, value) {
		return false
	}
	canonicalKey, err := encodeJSONString(decodedKey)
	if err != nil {
		return false
	}
	probe := string(value)
	if (value[0] == '{' || value[0] == '[') && len(probe) > jsonContainerProbeBytes {
		probe = probe[:jsonContainerProbeBytes]
	}
	prefix := string(canonicalKey) + ":"
	return redactText(prefix+probe) != prefix+redactText(probe)
}

func isJSONNonSecretKey(key string, value []byte) bool {
	normalized := strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(key))
	if normalized == "tokenizer" || strings.HasSuffix(normalized, "tokenizer") {
		return true
	}
	if len(value) == 0 {
		return false
	}
	if value[0] == '{' {
		switch normalized {
		case "tokenusage", "tokenstats", "tokencounts", "tokenmetrics":
			return true
		}
		return false
	}
	if !isJSONNumberStart(value[0]) {
		return false
	}
	switch normalized {
	case "maxtokens", "maxoutputtokens", "maxinputtokens", "maxcompletiontokens", "contextwindowtokens",
		"prompttokens", "completiontokens", "inputtokens", "outputtokens", "cachedinputtokens",
		"cachewriteinputtokens", "totaltokens", "totaltokencount", "tokencount", "cachedtokens", "reasoningtokens":
		return true
	default:
		return false
	}
}

func collectSplitStringRedactions(raw []byte, redactText func(string) string) ([]string, []string, map[int]bool, error) {
	var leaves []string
	if err := collectJSONStringLeaves(raw, 0, &leaves); err != nil {
		return nil, nil, nil, err
	}
	if len(leaves) < 2 {
		return leaves, nil, nil, nil
	}
	joined := strings.Join(leaves, "\n")
	joinedRedacted := redactText(joined)
	if joinedRedacted == joined {
		return leaves, leaves, nil, nil
	}
	redactedLeaves := make([]string, len(leaves))
	for i, leaf := range leaves {
		redactedLeaves[i] = redactText(leaf)
	}
	if joinedRedacted == strings.Join(redactedLeaves, "\n") {
		return leaves, redactedLeaves, nil, nil
	}
	mask := make(map[int]bool)
	markSplitMatches(leaves, redactedLeaves, mask, redactText, joined, joinedRedacted)
	if len(mask) == 0 {
		for i := range leaves {
			mask[i] = true
		}
	}
	return leaves, redactedLeaves, mask, nil
}

func collectJSONStringLeaves(raw []byte, depth int, leaves *[]string) error {
	if len(raw) == 0 {
		return nil
	}
	switch raw[0] {
	case '"':
		var value string
		if err := json.Unmarshal(raw, &value); err != nil {
			return err
		}
		*leaves = append(*leaves, value)
		return nil
	case '{', '[':
		if depth >= maxJSONDocumentDepth {
			return errJSONDocumentTooDeep
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		if _, err := decoder.Token(); err != nil {
			return err
		}
		object := raw[0] == '{'
		for decoder.More() {
			if object {
				if _, err := decoder.Token(); err != nil {
					return err
				}
			}
			var value json.RawMessage
			if err := decoder.Decode(&value); err != nil {
				return err
			}
			if err := collectJSONStringLeaves(value, depth+1, leaves); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func markSplitMatches(leaves, redactedLeaves []string, mask map[int]bool, redactText func(string) string, joined, joinedRedacted string) {
	offsets := make([][2]int, len(leaves))
	cursor := 0
	for i, leaf := range leaves {
		offsets[i] = [2]int{cursor, cursor + len(leaf)}
		cursor += len(leaf) + 1
	}
	completed := pemPrivateKeyRe.FindAllStringIndex(joined, -1)
	tailStart := 0
	if len(completed) > 0 {
		tailStart = completed[len(completed)-1][1]
	}
	incomplete := pemPrivateHeadRe.FindAllStringIndex(joined[tailStart:], -1)
	pemSpans := make([][2]int, 0, len(completed)+len(incomplete))
	for _, span := range completed {
		pemSpans = append(pemSpans, [2]int{span[0], span[1]})
	}
	for _, span := range incomplete {
		pemSpans = append(pemSpans, [2]int{tailStart + span[0], tailStart + span[1]})
	}
	for _, span := range pemSpans {
		markLeavesOverlappingSpan(offsets, span[0], span[1], mask)
	}
	afterPEM := joined
	afterPEMRedacted := joinedRedacted
	if len(pemSpans) > 0 {
		var afterPEMBuf strings.Builder
		pos := 0
		for _, span := range pemSpans {
			afterPEMBuf.WriteString(joined[pos:span[0]])
			afterPEMBuf.WriteString(redactedValue)
			pos = span[1]
		}
		afterPEMBuf.WriteString(joined[pos:])
		afterPEM = afterPEMBuf.String()
		afterPEMRedacted = redactText(afterPEM)
	}
	var expectedBuf strings.Builder
	expectedOffsets := make([][2]int, len(leaves))
	afterCursor := 0
	spanIdx := 0
	delta := 0
	for i, bounds := range offsets {
		if mask[i] {
			continue
		}
		for spanIdx < len(pemSpans) && pemSpans[spanIdx][1] <= bounds[0] {
			delta += len(redactedValue) - (pemSpans[spanIdx][1] - pemSpans[spanIdx][0])
			spanIdx++
		}
		afterStart := bounds[0] + delta
		afterEnd := bounds[1] + delta
		expectedBuf.WriteString(afterPEM[afterCursor:afterStart])
		expStart := expectedBuf.Len()
		expectedBuf.WriteString(redactedLeaves[i])
		expectedOffsets[i] = [2]int{expStart, expectedBuf.Len()}
		afterCursor = afterEnd
	}
	expectedBuf.WriteString(afterPEM[afterCursor:])
	afterPEMExpected := expectedBuf.String()
	if afterPEMRedacted == afterPEMExpected {
		return
	}
	markJoinedDiffLeaves(expectedOffsets, mask, afterPEMExpected, afterPEMRedacted)
}

func markJoinedDiffLeaves(offsets [][2]int, mask map[int]bool, joined, joinedRedacted string) {
	markDisjointDiffSpans(offsets, mask, joined, joinedRedacted)
}

func markDisjointDiffSpans(offsets [][2]int, mask map[int]bool, expected, actual string) {
	expPos := 0
	actPos := 0
	for expPos < len(expected) || actPos < len(actual) {
		for expPos < len(expected) && actPos < len(actual) && expected[expPos] == actual[actPos] {
			expPos++
			actPos++
		}
		if expPos >= len(expected) && actPos >= len(actual) {
			break
		}
		diffStart := expPos
		if strings.HasPrefix(actual[actPos:], redactedValue) {
			actAfter := actPos + len(redactedValue)
			if nextExp, ok := resyncAfterRedaction(expected, expPos, actual, actAfter); ok {
				markDiffRange(offsets, mask, expected, diffStart, nextExp)
				expPos = nextExp
				actPos = actAfter
				continue
			}
		}
		markSingleDiffSpan(offsets, mask, expected, expPos, actual, actPos)
		return
	}
}

func resyncAfterRedaction(expected string, expPos int, actual string, actAfter int) (int, bool) {
	if actAfter >= len(actual) {
		return len(expected), true
	}
	nextMarker := strings.Index(actual[actAfter:], redactedValue)
	var anchor string
	if nextMarker < 0 {
		anchor = actual[actAfter:]
	} else {
		anchor = actual[actAfter : actAfter+nextMarker]
	}
	if anchor == "" {
		return 0, false
	}
	if idx := strings.Index(expected[expPos:], anchor); idx >= 0 {
		return expPos + idx, true
	}
	return 0, false
}

func markSingleDiffSpan(offsets [][2]int, mask map[int]bool, expected string, expPos int, actual string, actPos int) {
	suffix := 0
	for suffix < len(expected)-expPos && suffix < len(actual)-actPos &&
		expected[len(expected)-1-suffix] == actual[len(actual)-1-suffix] {
		suffix++
	}
	markDiffRange(offsets, mask, expected, expPos, len(expected)-suffix)
}

func markDiffRange(offsets [][2]int, mask map[int]bool, expected string, start, end int) {
	if end > start {
		markUnmaskedLeavesOverlappingSpan(offsets, start, end, mask)
		return
	}
	if start > 0 {
		start--
	}
	end = min(start+2, len(expected))
	markUnmaskedLeavesOverlappingSpan(offsets, start, end, mask)
}

func markUnmaskedLeavesOverlappingSpan(offsets [][2]int, start, end int, mask map[int]bool) {
	for i, bounds := range offsets {
		if mask[i] {
			continue
		}
		if bounds[1] > start && bounds[0] < end {
			mask[i] = true
		}
	}
}

func markLeavesOverlappingSpan(offsets [][2]int, start, end int, mask map[int]bool) {
	for i, bounds := range offsets {
		if bounds[1] > start && bounds[0] < end {
			mask[i] = true
		}
	}
}

func encodeJSONString(value string) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}
