package events

import (
	"regexp"
	"strings"

	"github.com/orka-agents/orka/internal/redact"
)

const redactAfterHeaderName = `${1}` + ExecutionEventRedactedValue

var executionEventHeaderRules = []*redact.Rule{
	redact.HeaderRule(executionEventAuthorizationHeaderRe, redactAfterHeaderName, "authorization", 1),
	redact.HeaderRule(executionEventTransactionHeaderRe, redactAfterHeaderName, "txn-token", 1),
	redact.HeaderRule(executionEventTransactionHeaderRe, redactAfterHeaderName, "transaction-token", 1),
	redact.HeaderRule(executionEventCookieHeaderRe, redactAfterHeaderName, "cookie", 5),
}

func redactExecutionEventHeaders(value string) string {
	if !strings.Contains(value, ":") {
		return value
	}
	if redact.NeedsFullScan(value) {
		return matchExecutionEventHeaders(value)
	}
	document := redact.NewDocument(value)
	for _, rule := range executionEventHeaderRules {
		document.Apply(rule)
	}
	return document.String()
}

func matchExecutionEventHeaders(value string) string {
	value = executionEventAuthorizationHeaderRe.ReplaceAllString(value, redactAfterHeaderName)
	value = executionEventTransactionHeaderRe.ReplaceAllString(value, redactAfterHeaderName)
	return executionEventCookieHeaderRe.ReplaceAllString(value, redactAfterHeaderName)
}

func findExecutionEventURLs(re *regexp.Regexp, value string) [][]int {
	windows, ok := executionEventURLWindows(value)
	if !ok {
		return re.FindAllStringIndex(value, -1)
	}
	var matches [][]int
	for _, window := range windows {
		for _, match := range re.FindAllStringIndex(value[window[0]:window[1]], -1) {
			match[0] += window[0]
			match[1] += window[0]
			trimmed := strings.TrimRight(value[match[0]:match[1]], executionEventURLTrailer)
			if strings.HasSuffix(trimmed, "_") || strings.HasSuffix(trimmed, "*") {
				return re.FindAllStringIndex(value, -1)
			}
			matches = append(matches, match)
		}
	}
	return matches
}

type urlByteKind uint8

const (
	urlByteOther urlByteKind = iota
	urlByteDelimiter
	urlByteMark
	urlBytePercent
	urlByteSlash
	urlByteControl
)

var urlByteKinds = func() (kinds [256]urlByteKind) {
	for c := range 0x20 {
		kinds[c] = urlByteControl
	}
	kinds[0x7f] = urlByteControl
	for _, c := range []byte(" \t\n\f\r<>\"'`") {
		kinds[c] = urlByteDelimiter
	}
	kinds['?'], kinds['#'], kinds['%'], kinds['/'] = urlByteMark, urlByteMark, urlBytePercent, urlByteSlash
	return kinds
}()

func executionEventURLWindows(value string) (windows [][2]int, ok bool) {
	start, rewritable := 0, false
	flush := func(end int) {
		if rewritable {
			windows = append(windows, [2]int{max(start-1, 0), end})
		}
	}
	inURL := func(at int) bool { return at < len(value) && urlByteKinds[value[at]] != urlByteDelimiter }
	for i := 0; i < len(value); i++ {
		switch urlByteKinds[value[i]] {
		case urlByteDelimiter:
			flush(i)
			start, rewritable = i+1, false
		case urlByteMark:
			rewritable = rewritable || inURL(i+1)
		case urlBytePercent:
			rewritable = true
		case urlByteSlash:
			rewritable = rewritable || i+1 < len(value) && value[i+1] == '/' && inURL(i+2)
		case urlByteControl:
			return nil, false
		case urlByteOther:
		}
	}
	flush(len(value))
	return windows, !redact.NeedsFullScan(value)
}
