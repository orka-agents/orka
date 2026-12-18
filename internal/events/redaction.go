package events

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/orka-agents/orka/internal/redact"
)

const (
	ExecutionEventRedactedValue = "[REDACTED]"

	MaxExecutionEventSummaryChars     = 4 * 1024
	MaxExecutionEventContentTextChars = 32 * 1024
	MaxExecutionEventContentJSONBytes = 64 * 1024
)

var (
	executionEventKeyReplacer           = strings.NewReplacer("-", "", "_", "", ".", "", " ", "")
	executionEventAuthorizationHeaderRe = regexp.MustCompile(`(?i)\b(authorization\s*:\s*)[^\r\n]+`)
	executionEventTransactionHeaderRe   = regexp.MustCompile(`(?i)\b((?:txn-token|transaction-token)\s*:\s*)[A-Za-z0-9._~+/=-]+`)
	executionEventCookieHeaderRe        = regexp.MustCompile(`(?i)\b((?:cookie|set-cookie)\s*:\s*)[^\r\n]+`)
	executionEventAbsoluteURLRe         = regexp.MustCompile("(?i)\\b[a-z][a-z0-9+.-]*://[^\\s<>\\\"'`]+")
	executionEventSchemeRelativeURLRe   = regexp.MustCompile("(?i)(^|[[:space:]<({\\[=:'\"`,;])//[^[:space:]<>\"'`]+")
	executionEventPathRelativeURLRe     = regexp.MustCompile("(?i)\\b(?:[^/[:space:]<>\\\"'`?#]+/)+[^[:space:]<>\\\"'`?#]*(?:\\?[^[:space:]<>\\\"'`]+|#[^[:space:]<>\\\"'`]+)")
	executionEventSingleRelativeURLRe   = regexp.MustCompile("(?i)\\b[^/[:space:]<>\\\"'`?#]+(?:\\?[^[:space:]<>\\\"'`=]*=[^[:space:]<>\\\"'`]+|#[^[:space:]<>\\\"'`]+)")
	executionEventURLSchemeRe           = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*:$`)
	executionEventRelativeURLRe         = regexp.MustCompile("(?i)(^|[[:space:]<({\\[=:'\"`,;])(?:/[^/[:space:]<>\"'`][^[:space:]<>\"'`]*|\\?[^[:space:]<>\"'`]+)")
)

type SanitizedExecutionEventPayload struct {
	Summary     string
	Content     json.RawMessage
	ContentText string
	Truncation  *ExecutionEventTruncation
}

func RedactExecutionEventText(value string) string {
	return redactExecutionEventTextPlain(redact.SensitiveText(value))
}

func redactExecutionEventTextPlain(value string) string {
	redacted := executionEventAuthorizationHeaderRe.ReplaceAllString(value, `${1}`+ExecutionEventRedactedValue)
	redacted = executionEventTransactionHeaderRe.ReplaceAllString(redacted, `${1}`+ExecutionEventRedactedValue)
	redacted = executionEventCookieHeaderRe.ReplaceAllString(redacted, `${1}`+ExecutionEventRedactedValue)
	redacted = stripExecutionEventURLQueries(redacted)
	return redacted
}

func RedactExecutionEventPlainText(value string) string {
	return redactExecutionEventTextPlain(redact.SensitiveTextPlain(value))
}

func RedactExecutionEventResultText(value string) string {
	if document, ok := redact.JSONDocument(value, RedactExecutionEventPlainText); ok {
		return document
	}
	if scalar, ok := redact.JSONScalar(value, RedactExecutionEventPlainText); ok {
		return scalar
	}
	return RedactExecutionEventText(value)
}

func stripExecutionEventURLQueries(value string) string {
	value = replaceExecutionEventURLs(executionEventAbsoluteURLRe, value, stripExecutionEventURLQuery)
	value = replaceExecutionEventURLs(executionEventSchemeRelativeURLRe, value, stripPrefixedExecutionEventURLQuery)
	value = replaceExecutionEventURLs(executionEventPathRelativeURLRe, value, stripExecutionEventURLQuery)
	value = replaceExecutionEventURLs(executionEventSingleRelativeURLRe, value, stripExecutionEventURLQuery)
	return replaceExecutionEventURLs(executionEventRelativeURLRe, value, stripPrefixedExecutionEventURLQuery)
}

func replaceExecutionEventURLs(re *regexp.Regexp, value string, strip func(candidate, before string) string) string {
	matches := re.FindAllStringIndex(value, -1)
	if len(matches) == 0 {
		return value
	}
	var out strings.Builder
	last := 0
	for _, match := range matches {
		from := last
		if newline := strings.LastIndexByte(value[last:match[0]], '\n'); newline >= 0 {
			from = last + newline + 1
		}
		out.WriteString(value[last:match[0]])
		out.WriteString(strip(value[match[0]:match[1]], value[from:match[0]]))
		last = match[1]
	}
	out.WriteString(value[last:])
	return out.String()
}

func stripPrefixedExecutionEventURLQuery(candidate, before string) string {
	if candidate == "" || strings.HasPrefix(candidate, "/") || strings.HasPrefix(candidate, "?") {
		return stripExecutionEventURLQuery(candidate, before)
	}
	return candidate[:1] + stripExecutionEventURLQueryAfter(candidate[1:], before, candidate[0])
}

func trimExecutionEventEmphasisClose(candidate, before string, follow byte) string {
	trimmed := strings.TrimRight(candidate, "_*")
	run := candidate[len(trimmed):]
	if run == "" {
		return candidate
	}
	opener := []byte(run)
	slices.Reverse(opener)
	at := strings.LastIndex(before, string(opener))
	if at < 0 {
		return candidate
	}
	next := follow
	if at+len(opener) < len(before) {
		next = before[at+len(opener)]
	}
	if strings.IndexByte(" \t\n\r\v\f", next) >= 0 {
		return candidate
	}
	return strings.TrimRight(trimmed, ".,;:!?)]}")
}

func stripExecutionEventURLQuery(candidate, before string) string {
	return stripExecutionEventURLQueryAfter(candidate, before, 0)
}

func stripExecutionEventURLQueryAfter(candidate, before string, follow byte) string {
	trimmed := trimExecutionEventEmphasisClose(strings.TrimRight(candidate, ".,;:!?)]}"), before, follow)
	if idx := strings.LastIndex(candidate, ExecutionEventRedactedValue); idx >= 0 && len(trimmed) < idx+len(ExecutionEventRedactedValue) {
		trimmed = candidate[:idx+len(ExecutionEventRedactedValue)]
	}
	suffix := candidate[len(trimmed):]
	head, query, fragment := splitExecutionEventURL(trimmed)
	userinfoStart, userinfoEnd := executionEventURLUserinfoSpan(head)
	if userinfoStart < 0 && strings.Contains(query+fragment, ExecutionEventRedactedValue) &&
		executionEventURLPartRedacted(query) && executionEventURLPartRedacted(fragment) {
		return candidate
	}
	parseable := head
	if userinfoStart >= 0 {
		parseable = head[:userinfoStart] + "u" + head[userinfoEnd:]
	}
	if _, err := url.Parse(parseable); err != nil {
		return ExecutionEventRedactedValue + suffix
	}
	var out strings.Builder
	if userinfoStart >= 0 {
		out.WriteString(head[:userinfoStart])
		out.WriteString(ExecutionEventRedactedValue)
		out.WriteString(head[userinfoEnd:])
	} else {
		out.WriteString(head)
	}
	out.WriteString(redactExecutionEventURLPart(query))
	out.WriteString(redactExecutionEventURLPart(fragment))
	return out.String() + suffix
}

func splitExecutionEventURL(value string) (string, string, string) {
	fragment := ""
	if fragmentStart := strings.IndexByte(value, '#'); fragmentStart >= 0 {
		value, fragment = value[:fragmentStart], value[fragmentStart:]
	}
	queryStart := strings.IndexByte(value, '?')
	if queryStart < 0 {
		return value, "", fragment
	}
	return value[:queryStart], value[queryStart:], fragment
}

func redactExecutionEventURLPart(part string) string {
	if executionEventURLPartRedacted(part) {
		return part
	}
	return part[:1] + ExecutionEventRedactedValue
}

func executionEventURLPartRedacted(part string) bool {
	if len(part) <= 1 {
		return true
	}
	return part[1:] == ExecutionEventRedactedValue
}

func executionEventURLUserinfoSpan(head string) (int, int) {
	authorityStart := strings.Index(head, "//")
	if authorityStart < 0 || (authorityStart > 0 && !executionEventURLSchemeRe.MatchString(head[:authorityStart])) {
		return -1, -1
	}
	authorityStart += len("//")
	authority := head[authorityStart:]
	if slash := strings.IndexByte(authority, '/'); slash >= 0 {
		authority = authority[:slash]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return -1, -1
	}
	return authorityStart, authorityStart + at
}

func RedactAndTruncateExecutionEventText(value string, maxChars int) (string, bool, int) {
	redacted := RedactExecutionEventText(value)
	return truncateRunes(redacted, maxChars)
}

func SanitizeExecutionEventPayload(summary string, content json.RawMessage, contentText string) (SanitizedExecutionEventPayload, error) {
	var metadata ExecutionEventTruncation

	summary, truncated, originalChars := RedactAndTruncateExecutionEventText(summary, MaxExecutionEventSummaryChars)
	if truncated {
		metadata.SummaryTruncated = true
		metadata.SummaryOriginalChars = originalChars
	}

	contentText, truncated, originalChars = RedactAndTruncateExecutionEventText(contentText, MaxExecutionEventContentTextChars)
	if truncated {
		metadata.ContentTextTruncated = true
		metadata.ContentTextOriginalChars = originalChars
	}

	sanitizedContent, contentMetadata, err := SanitizeExecutionEventJSON(content)
	if err != nil {
		return SanitizedExecutionEventPayload{}, err
	}
	if contentMetadata != nil {
		metadata.ContentJSONTruncated = contentMetadata.ContentJSONTruncated
		metadata.ContentJSONOriginalBytes = contentMetadata.ContentJSONOriginalBytes
	}

	var truncation *ExecutionEventTruncation
	if !metadata.Empty() {
		truncation = &metadata
	}

	return SanitizedExecutionEventPayload{
		Summary:     summary,
		Content:     sanitizedContent,
		ContentText: contentText,
		Truncation:  truncation,
	}, nil
}

func SanitizeExecutionEventJSON(content json.RawMessage) (json.RawMessage, *ExecutionEventTruncation, error) {
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) == 0 {
		return nil, nil, nil
	}

	if len(trimmed) > MaxExecutionEventContentJSONBytes {
		return truncateExecutionEventJSON(trimmed, false)
	}

	var value any
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&value); err != nil {
		return nil, nil, fmt.Errorf("invalid execution event content JSON: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, nil, fmt.Errorf("invalid execution event content JSON: trailing data")
	}

	sanitized := sanitizeExecutionEventJSONValue(value)
	encoded, err := json.Marshal(sanitized)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal sanitized execution event content JSON: %w", err)
	}
	if len(encoded) <= MaxExecutionEventContentJSONBytes {
		return json.RawMessage(encoded), nil, nil
	}

	return truncateExecutionEventJSON(encoded, true)
}

func truncateExecutionEventJSON(content []byte, includeSanitizedLength bool) (json.RawMessage, *ExecutionEventTruncation, error) {
	body := map[string]any{
		"truncated": true,
		"preview":   "[truncated oversized JSON content]",
	}
	metadata := &ExecutionEventTruncation{ContentJSONTruncated: true}
	if includeSanitizedLength {
		body["originalBytes"] = len(content)
		metadata.ContentJSONOriginalBytes = len(content)
	}
	truncated, err := json.Marshal(body)
	if err != nil {
		return nil, nil, fmt.Errorf("marshal truncated execution event content JSON: %w", err)
	}
	return json.RawMessage(truncated), metadata, nil
}

func IsSensitiveExecutionEventKey(key string) bool {
	normalized := normalizeExecutionEventKey(key)
	if isExecutionEventTokenUsageKey(normalized) {
		return false
	}

	for _, marker := range []string{
		"apikey",
		"token",
		"secret",
		"password",
		"passwd",
		"pwd",
		"credential",
		"privatekey",
		"clientsecret",
		"accesstoken",
		"refreshtoken",
		"authorization",
		"cookie",
		"txntoken",
		"transactiontoken",
	} {
		if strings.Contains(normalized, marker) {
			return true
		}
	}
	return false
}

func normalizeExecutionEventKey(key string) string {
	return executionEventKeyReplacer.Replace(strings.ToLower(key))
}

func isExecutionEventTokenUsageKey(normalized string) bool {
	switch normalized {
	case "prompttokens",
		"completiontokens",
		"inputtokens",
		"outputtokens",
		"cachedinputtokens",
		"cachewriteinputtokens",
		"totaltokens",
		"totaltokencount",
		"tokencount",
		"cachedtokens",
		"reasoningtokens":
		return true
	default:
		return false
	}
}

func sanitizeExecutionEventJSONValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		out := make(map[string]any, len(typed))
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			child := typed[key]
			outKey := sanitizeExecutionEventJSONKey(key, out)
			if isExecutionEventTokenUsageKey(normalizeExecutionEventKey(key)) && child != nil && !isExecutionEventNumericValue(child) {
				out[outKey] = ExecutionEventRedactedValue
				continue
			}
			if IsSensitiveExecutionEventKey(key) {
				out[outKey] = ExecutionEventRedactedValue
				continue
			}
			out[outKey] = sanitizeExecutionEventJSONValue(child)
		}
		return out
	case []any:
		out := make([]any, len(typed))
		for i, child := range typed {
			out[i] = sanitizeExecutionEventJSONValue(child)
		}
		return out
	case string:
		return RedactExecutionEventText(typed)
	default:
		return typed
	}
}

func sanitizeExecutionEventJSONKey(key string, kept map[string]any) string {
	redacted := RedactExecutionEventText(key)
	candidate := redacted
	for n := 2; ; n++ {
		if _, taken := kept[candidate]; !taken {
			return candidate
		}
		candidate = fmt.Sprintf("%s (%d)", redacted, n)
	}
}

func isExecutionEventNumericValue(value any) bool {
	switch value.(type) {
	case json.Number, float32, float64,
		int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64:
		return true
	default:
		return false
	}
}

func truncateRunes(value string, maxChars int) (string, bool, int) {
	if maxChars <= 0 {
		return "", value != "", len([]rune(value))
	}
	runes := []rune(value)
	if len(runes) <= maxChars {
		return value, false, len(runes)
	}
	if maxChars == 1 {
		return "…", true, len(runes)
	}
	return string(runes[:maxChars-1]) + "…", true, len(runes)
}
