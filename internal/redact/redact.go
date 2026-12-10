package redact

import (
	"regexp"
	"strings"
)

const (
	redactedValue           = "[REDACTED]"
	authorizationPrefix     = `(?:proxy-)?authorization(?:\\?["'])?\s*[:=]\s*(?:\[\s*)?`
	authorizationScheme     = `(?:bearer|basic|token|digest|negotiate|ntlm|apikey|api-key|key|bot|sso-key)\s+`
	authParam               = `[A-Za-z0-9._~+/-]+[ \t]*=[ \t]*(?:` + authParamEscapedValue + `|"(?:[^"\\\r\n]|\\[^\r\n])*"|'[^'\r\n]*'|[A-Za-z0-9._~+/=-]*)`
	authParamOpen           = `[A-Za-z0-9._~+/-]+[ \t]*=[ \t]*(?:` + authParamEscapedValue + `|"(?:[^"\\\r\n]|\\[^\r\n])*"|'[^'\r\n]*'|["'][^\r\n]*|[A-Za-z0-9._~+/=-]*)`
	authParamEscapedValue   = `\\["'](?:[^\\\r\n]|\\[^"'\r\n])*(?:\\["']|$)`
	token68                 = `[A-Za-z0-9._~+/=-]+`
	sensitiveName           = `[A-Z0-9_.-]*(?:api[-_]?key|token|secret|password|passwd|pwd|credential|private[-_]?key|client[-_]?secret|access[-_]?token|refresh[-_]?token)[A-Z0-9_.-]*`
	sensitiveAssignmentHead = `((?:\\?["']|:)?)(` + sensitiveName + `)((?:\\?["'])?)(\s*(?::=|=>|[:=])\s*)`
)

var (
	authorizationQuotedHeaderRe = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `\\?["'])` + authorizationScheme + `(?:` + authParam + `(?:[ \t]*,[ \t]*` + authParam + `)*|` + token68 + `)`)
	authorizationHeaderRe       = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `)` + authorizationScheme + `(?:` + authParamOpen + `(?:[ \t]*,[ \t]*` + authParamOpen + `)*|` + token68 + `)`)
	txnTokenHeaderRe            = regexp.MustCompile(`(?i)\b(txn-token\s*:\s*)[A-Za-z0-9._~+/=-]+`)
	cookieHeaderRe              = regexp.MustCompile(`(?i)\b((?:set-cookie|cookie)\s*:\s*)[^\r\n]+`)
	openHeaderLineRe            = regexp.MustCompile(`(?i)\b(?:(?:proxy-)?authorization|txn-token|transaction-token|set-cookie|cookie)\s*:`)
	sensitiveAssignmentHeadRe   = regexp.MustCompile(`(?i)` + sensitiveAssignmentHead)
	naturalLanguageSecretRe     = regexp.MustCompile(`(?i)\b((?:api\s+key|token|secret|password|credential)\s+is\s+)([^\s]+)`)
	wellKnownTokenBody          = `(?:sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{30,}|xox[abposr]-[A-Za-z0-9-]{10,}|xapp-[A-Za-z0-9-]{10,}|` +
		`ya29\.[A-Za-z0-9_-]{20,}|AIza[A-Za-z0-9_-]{30,}|(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}|gl(?:pat|ptt|dt|rt)-[A-Za-z0-9_-]{20,}|npm_[A-Za-z0-9]{30,}|hv[sbr]\.[A-Za-z0-9_-]{20,}|dckr_pat_[A-Za-z0-9_-]{20,})`
	wellKnownTokenRe     = regexp.MustCompile(`\b` + wellKnownTokenBody + `\b`)
	splitTokenRe         = regexp.MustCompile(wellKnownTokenBody + `|eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}`)
	webhookURLPathRe     = regexp.MustCompile(`(/(?:services|workflows|triggers)/)T[A-Z0-9]{6,}/[A-Za-z0-9_/-]+|(/api/webhooks/)[0-9]{6,}/[A-Za-z0-9_-]+|(/webhookb2/)[A-Za-z0-9_./@-]+`)
	azureConnectionKeyRe = regexp.MustCompile(`(?i)\b((?:AccountKey|SharedAccessKey|SharedAccessSignature)\s*=\s*)[^;\s"']+`)
	jwtRe                = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`)
	urlCredentialRe      = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s/@]+@`)
	signedURLQueryRe     = regexp.MustCompile(`(?i)([?&](?:sig|signature|sas|x-amz-signature|x-amz-security-token|x-amz-credential|x-goog-signature|x-goog-credential)=)[^&#\s"'<>,;()\[\]]+`)
	pemPrivateKeyRe      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`)
	pemPrivateHeadRe     = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----[\s\S]*`)
)

func SensitiveText(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	s = pemPrivateKeyRe.ReplaceAllString(s, redactedValue)
	s = pemPrivateHeadRe.ReplaceAllString(s, redactedValue)
	s = authorizationQuotedHeaderRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = authorizationHeaderRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = txnTokenHeaderRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = cookieHeaderRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = redactSensitiveAssignments(s)
	s = naturalLanguageSecretRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = urlCredentialRe.ReplaceAllString(s, `${1}`+redactedValue+`@`)
	s = signedURLQueryRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = webhookURLPathRe.ReplaceAllString(s, `${1}${2}${3}`+redactedValue)
	s = azureConnectionKeyRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = wellKnownTokenRe.ReplaceAllString(s, redactedValue)
	s = jwtRe.ReplaceAllString(s, redactedValue)
	return s
}

func redactSensitiveAssignments(s string) string {
	var out strings.Builder
	var parity lineQuoteParity
	pos := 0
	for pos < len(s) {
		loc := sensitiveAssignmentHeadRe.FindStringIndex(s[pos:])
		if loc == nil {
			out.WriteString(s[pos:])
			break
		}
		matchStart := pos + loc[0]
		valStart := pos + loc[1]
		head := s[matchStart:valStart]
		if isArrowFunctionHead(s, matchStart, valStart) {
			out.WriteString(s[pos:valStart])
			pos = valStart
			continue
		}
		valLen := scanSensitiveAssignmentValue(s, matchStart, valStart, head, &parity)
		if valLen == 0 {
			out.WriteString(s[pos:valStart])
			pos = valStart
			continue
		}
		val := s[valStart : valStart+valLen]
		out.WriteString(s[pos:matchStart])
		out.WriteString(head + redactedAssignmentValue(val))
		pos = valStart + valLen
	}
	return out.String()
}

func HasOpenSensitiveAssignment(s string) bool {
	var parity lineQuoteParity
	pos := 0
	for pos < len(s) {
		loc := sensitiveAssignmentHeadRe.FindStringIndex(s[pos:])
		if loc == nil {
			return false
		}
		matchStart := pos + loc[0]
		valStart := pos + loc[1]
		head := s[matchStart:valStart]
		if isArrowFunctionHead(s, matchStart, valStart) {
			pos = valStart
			continue
		}
		if hasOpenTemplateOrQuote(s, valStart, head, &parity) {
			return true
		}
		valLen := scanSensitiveAssignmentValue(s, matchStart, valStart, head, &parity)
		if valLen == 0 {
			pos = valStart
			continue
		}
		pos = valStart + valLen
	}
	return false
}

func isArrowFunctionHead(s string, matchStart, valStart int) bool {
	head := s[matchStart:valStart]
	beforeArrow, _, ok := strings.Cut(head, "=>")
	if !ok {
		return false
	}
	keyPart := strings.TrimSpace(beforeArrow)
	if keyPart == "" {
		return true
	}
	for _, quote := range []string{`\"`, `\'`, `"`, `'`} {
		if len(keyPart) >= 2*len(quote) && strings.HasPrefix(keyPart, quote) && strings.HasSuffix(keyPart, quote) {
			return false
		}
	}
	if keyPart[0] == ':' && isStandaloneSymbolColon(s, matchStart) {
		return false
	}
	return true
}

func isStandaloneSymbolColon(s string, colonIdx int) bool {
	i := colonIdx - 1
	for i >= 0 && (s[i] == ' ' || s[i] == '\t') {
		i--
	}
	if i < 0 {
		return true
	}
	switch s[i] {
	case '{', '[', '(', ',', ';', '\n', '\r', '=', '&', '|':
		return true
	default:
		return false
	}
}

func hasOpenTemplateOrQuote(s string, valStart int, head string, parity *lineQuoteParity) bool {
	rest := s[valStart:]
	if len(rest) == 0 {
		return false
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		_, closed := scanEscapedQuotedValue(rest)
		return !closed
	}
	switch rest[0] {
	case '`':
		_, closed := scanBacktickTemplate(rest, isGoRawBacktickHead(head))
		return !closed
	case '"', '\'':
		return !hasClosingQuote(s, valStart, rest[0], isShellAssignmentHead(head), parity)
	default:
		return false
	}
}

func hasClosingQuote(s string, valStart int, quote byte, shellCtx bool, parity *lineQuoteParity) bool {
	rest := s[valStart:]
	for i := 1; i < len(rest); i++ {
		if rest[i] != quote {
			continue
		}
		if countPrecedingBackslashes(rest, i)%2 == 0 {
			return true
		}
		if i < len(rest)-1 {
			if quote == '"' && isLiteralDoubleQuoteClose(s, valStart, i, parity) {
				return true
			}
			if quote == '\'' && isLiteralQuoteClose(s, valStart, i, quote, shellCtx, parity) {
				return true
			}
		}
	}
	return false
}

func scanSensitiveAssignmentValue(s string, matchStart, valStart int, head string, parity *lineQuoteParity) int {
	rest := s[valStart:]
	if len(rest) == 0 {
		return 0
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		end, _ := scanEscapedQuotedValue(rest)
		return end
	}
	shellCtx := isShellAssignmentHead(head)
	switch rest[0] {
	case '`':
		end, closed := scanBacktickTemplate(rest, isGoRawBacktickHead(head))
		if end == 0 && strings.Contains(rest, "${") && !strings.Contains(rest, "${`") {
			end = scanRawBacktickValue(rest)
			closed = end > 0
		}
		if end > 0 && closed {
			if end < len(rest) && (shellCtx && (hasAdjacentShellWordSuffix(s, matchStart, valStart+end, parity) || startsAdjacentShellQuotedSegment(s, valStart+end, parity)) || (!shellCtx && isUnquotedBacktickSuffixStart(rest[end]))) {
				return end + scanUnquotedAssignmentValue(s, valStart+end, parity)
			}
			return end
		}
		return scanUnterminatedBacktickValue(s, valStart, parity)
	case '"', '\'':
		end := scanQuotedAssignmentValue(s, valStart, shellCtx, parity)
		if shellCtx && end > 0 && end < len(rest) && (hasAdjacentShellWordSuffix(s, matchStart, valStart+end, parity) || startsAdjacentShellQuotedSegment(s, valStart+end, parity)) {
			return end + scanUnquotedAssignmentValue(s, valStart+end, parity)
		}
		return end
	default:
		return scanUnquotedAssignmentValue(s, valStart, parity)
	}
}

func isGoRawBacktickHead(head string) bool {
	return strings.Contains(head, ":=")
}

func isShellAssignmentHead(head string) bool {
	if len(head) < 2 || head[len(head)-1] != '=' {
		return false
	}
	prev := head[len(head)-2]
	if prev == ':' || prev == ' ' || prev == '\t' || prev == '\r' || prev == '\n' {
		return false
	}
	return head[0] != '"' && head[0] != '\'' && head[0] != '\\'
}

func scanEscapedQuotedValue(rest string) (int, bool) {
	quote := rest[1]
	for i := 2; i < len(rest); i++ {
		if rest[i] != quote {
			continue
		}
		bs := 0
		for j := i - 1; j >= 2 && rest[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			return i, false
		}
		if (bs/2)%2 == 0 {
			return i + 1, true
		}
	}
	return len(rest), false
}

func scanUnterminatedBacktickValue(s string, valStart int, parity *lineQuoteParity) int {
	rest := s[valStart:]
	if strings.ContainsAny(rest, "\r\n") || strings.Contains(rest, "${") || strings.Contains(rest, "\\`") {
		return len(rest)
	}
	return scanUnquotedAssignmentValue(s, valStart, parity)
}

func scanRawBacktickValue(rest string) int {
	idx := strings.IndexByte(rest[1:], '`')
	if idx < 0 {
		return 0
	}
	end := idx + 2
	if strings.IndexByte(rest[end:], '`') >= 0 {
		return 0
	}
	if end < len(rest) {
		switch rest[end] {
		case '"', '\'', ',', ';', ')', ']', '}', '\r', '\n':
		default:
			return 0
		}
	}
	return end
}

func isUnquotedBacktickSuffixStart(c byte) bool {
	if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
		return false
	}
	switch c {
	case ';', ',', ')', ']', '}', '&', '|', '"', '\'', '<', '>', '+', '.', '?', ':':
		return false
	default:
		return true
	}
}

func hasAdjacentShellWordSuffix(s string, matchStart, afterPos int, parity *lineQuoteParity) bool {
	after := s[afterPos:]
	if len(after) == 0 {
		return false
	}
	for i := range len(after) {
		c := after[i]
		if c == ',' || c == ']' || c == '}' {
			continue
		}
		if c == '`' {
			if isEnclosedInInlineCode(s, matchStart, afterPos+i, parity) {
				return false
			}
			return parity.hasBacktickAfter(s, afterPos+i)
		}
		return isAdjacentShellWordChar(c)
	}
	return false
}

func isEnclosedInInlineCode(s string, matchStart, backtickPos int, parity *lineQuoteParity) bool {
	beforeCount, lineStart := parity.backtickCountBefore(s, matchStart)
	if beforeCount%2 == 1 {
		return true
	}
	return backtickPos+1 < len(s) && (s[backtickPos+1] == ' ' || s[backtickPos+1] == '\t' || s[backtickPos+1] == '.' || s[backtickPos+1] == ',' || s[backtickPos+1] == ';') && matchStart > lineStart && s[matchStart-1] == '`'
}

func isAdjacentShellWordChar(c byte) bool {
	if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
		return false
	}
	switch c {
	case ';', ',', ')', ']', '}', '&', '|', '"', '\'', '<', '>':
		return false
	default:
		return true
	}
}

type templateScanFrame struct {
	expr       bool
	braceDepth int
}

func scanBacktickTemplate(rest string, literalBackslash bool) (int, bool) {
	if literalBackslash {
		if idx := strings.IndexByte(rest[1:], '`'); idx >= 0 {
			return idx + 2, true
		}
		return 0, false
	}
	stack := []templateScanFrame{{expr: false}}
	backslashes := 0
	unclosedQuote := false
	for i := 1; i < len(rest); i++ {
		c := rest[i]
		top := &stack[len(stack)-1]
		if !top.expr {
			if c == '\\' {
				backslashes++
				continue
			}
			evenBS := backslashes%2 == 0
			backslashes = 0
			if c == '$' && i+1 < len(rest) && rest[i+1] == '{' && evenBS {
				stack = append(stack, templateScanFrame{expr: true, braceDepth: 1})
				i++
				continue
			}
			if c != '`' {
				continue
			}
			if len(stack) == 1 {
				if evenBS || isLiteralQuoteClose(rest, 0, i, '`', false, nil) {
					return i + 1, !unclosedQuote
				}
			} else if evenBS {
				stack = stack[:len(stack)-1]
			}
			continue
		}
		backslashes = 0
		switch c {
		case '{':
			top.braceDepth++
		case '}':
			top.braceDepth--
			if top.braceDepth == 0 {
				stack = stack[:len(stack)-1]
			}
		case '`':
			stack = append(stack, templateScanFrame{expr: false})
		case '"', '\'':
			end := skipQuotedInTemplateExpr(rest, i)
			if end < 0 {
				unclosedQuote = true
				continue
			}
			i = end
		case '/':
			if end, handled := skipSlashConstructInTemplateExpr(rest, i); handled {
				if end < 0 {
					unclosedQuote = true
					continue
				}
				i = end
			}
		}
	}
	return 0, false
}

func skipSlashConstructInTemplateExpr(rest string, start int) (int, bool) {
	if start+1 >= len(rest) {
		return 0, false
	}
	if rest[start+1] == '/' {
		if nl := strings.IndexByte(rest[start+2:], '\n'); nl >= 0 {
			return start + 2 + nl, true
		}
		return len(rest) - 1, true
	}
	if rest[start+1] == '*' {
		if end := strings.Index(rest[start+2:], "*/"); end >= 0 {
			return start + 2 + end + 1, true
		}
		return -1, true
	}
	if !canStartJSRegex(rest[:start]) {
		return 0, false
	}
	inClass := false
	for j := start + 1; j < len(rest); j++ {
		c := rest[j]
		if c == '\r' || c == '\n' {
			return 0, false
		}
		if c == '\\' {
			j++
			continue
		}
		if c == '[' {
			inClass = true
			continue
		}
		if c == ']' && inClass {
			inClass = false
			continue
		}
		if c == '/' && !inClass {
			return j, true
		}
	}
	return -1, true
}

func canStartJSRegex(before string) bool {
	trimmed := trimRightJSWhitespaceAndComments(before)
	if trimmed == "" {
		return true
	}
	last := trimmed[len(trimmed)-1]
	switch last {
	case '(', '[', '{', '}', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>':
		return true
	case ')':
		return isControlStatementHeaderParen(trimmed)
	}
	if !isJSIdentChar(last) {
		return false
	}
	start := len(trimmed) - 1
	for start > 0 && isJSIdentChar(trimmed[start-1]) {
		start--
	}
	switch trimmed[start:] {
	case "return", "case", "throw", "in", "of", "instanceof", "typeof", "void", "delete", "new", "yield", "await", "else", "do":
		return true
	default:
		return false
	}
}

func isControlStatementHeaderParen(trimmed string) bool {
	openIdx := findMatchingOpenParenJS(trimmed)
	if openIdx <= 0 {
		return false
	}
	prefix := trimRightJSWhitespaceAndComments(trimmed[:openIdx])
	if prefix == "" || !isJSIdentChar(prefix[len(prefix)-1]) {
		return false
	}
	start := len(prefix) - 1
	for start > 0 && isJSIdentChar(prefix[start-1]) {
		start--
	}
	switch prefix[start:] {
	case "if", "while", "for", "with":
		return true
	default:
		return false
	}
}

func findMatchingOpenParenJS(s string) int {
	var stack []int
	start := 0
	if idx := strings.Index(s, "${"); idx >= 0 {
		start = idx + 2
	}
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '"', '\'', '`':
			end := skipQuotedInTemplateExpr(s, i)
			if end < 0 {
				return -1
			}
			i = end
		case '/':
			if i+1 < len(s) && s[i+1] == '/' {
				if nl := strings.IndexAny(s[i+2:], "\r\n"); nl >= 0 {
					i = i + 2 + nl
					continue
				}
				return -1
			}
			if i+1 < len(s) && s[i+1] == '*' {
				end := strings.Index(s[i+2:], "*/")
				if end < 0 {
					return -1
				}
				i = i + 2 + end + 1
			}
		case '(':
			stack = append(stack, i)
		case ')':
			if len(stack) == 0 {
				return -1
			}
			open := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if i == len(s)-1 {
				return open
			}
		}
	}
	return -1
}

func trimRightJSWhitespaceAndComments(s string) string {
	for {
		s = strings.TrimRight(s, " \t\r\n")
		if strings.HasSuffix(s, "*/") {
			open := strings.LastIndex(s[:len(s)-2], "/*")
			if open < 0 {
				return s
			}
			s = s[:open]
			continue
		}
		if cut, ok := stripTrailingJSLineComment(s); ok {
			s = cut
			continue
		}
		return s
	}
}

func stripTrailingJSLineComment(s string) (string, bool) {
	lineStart := strings.LastIndexAny(s, "\r\n") + 1
	line := s[lineStart:]
	if lineStart == 0 {
		if idx := strings.Index(line, "${"); idx >= 0 {
			lineStart = idx + 2
			line = s[lineStart:]
		}
	}
	var quote byte
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			if c == '\\' {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '"', '\'', '`':
			quote = c
		case '/':
			if i+1 < len(line) && line[i+1] == '/' {
				return s[:lineStart+i], true
			}
			if i+1 < len(line) && line[i+1] == '*' {
				end := strings.Index(line[i+2:], "*/")
				if end < 0 {
					return "", false
				}
				i = i + 2 + end + 1
			}
		}
	}
	return "", false
}

func isJSIdentChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '$'
}

func skipQuotedInTemplateExpr(rest string, start int) int {
	quote := rest[start]
	for j := start + 1; j < len(rest); j++ {
		if rest[j] == '\\' {
			j++
			continue
		}
		if rest[j] == quote {
			return j
		}
	}
	return -1
}

func countPrecedingBackslashes(s string, idx int) int {
	bs := 0
	for j := idx - 1; j >= 1 && s[j] == '\\'; j-- {
		bs++
	}
	return bs
}

func scanQuotedAssignmentValue(s string, valStart int, shellCtx bool, parity *lineQuoteParity) int {
	rest := s[valStart:]
	quote := rest[0]
	if quote == '\'' {
		return scanLiteralQuotedValue(s, valStart, '\'', shellCtx, parity)
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralDoubleQuoteClose(s, valStart, i, parity) {
			return i + 1
		}
	}
	return len(rest)
}

func scanLiteralQuotedValue(s string, valStart int, quote byte, shellCtx bool, parity *lineQuoteParity) int {
	rest := s[valStart:]
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralQuoteClose(s, valStart, i, quote, shellCtx, parity) {
			return i + 1
		}
	}
	return len(rest)
}

func isLiteralDoubleQuoteClose(s string, valStart, idx int, parity *lineQuoteParity) bool {
	return isLiteralQuoteClose(s, valStart, idx, '"', false, parity)
}

func isLiteralQuoteClose(s string, valStart, idx int, quote byte, shellCtx bool, parity *lineQuoteParity) bool {
	rest := s[valStart:]
	if idx == len(rest)-1 {
		return true
	}
	if countPrecedingBackslashes(rest, idx)%2 == 0 {
		return true
	}
	afterOffset := valStart + idx + 1
	after := s[afterOffset:]
	if after[0] == ';' || after[0] == ',' || after[0] == '\r' || after[0] == '\n' {
		return nextQuoteBelongsToLaterAssignment(s, afterOffset+1, quote, shellCtx, parity)
	}
	if after[0] == '&' || after[0] == '|' {
		trimmed := strings.TrimLeft(after, "&|")
		return nextQuoteBelongsToLaterAssignment(s, afterOffset+len(after)-len(trimmed), quote, shellCtx, parity)
	}
	if after[0] != ' ' && after[0] != '\t' {
		return false
	}
	trimmed := strings.TrimLeft(after, " \t")
	trimmedOffset := afterOffset + len(after) - len(trimmed)
	if strings.HasPrefix(trimmed, "&&") || strings.HasPrefix(trimmed, "||") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ";") {
		stripped := strings.TrimLeft(trimmed, "&|;")
		return nextQuoteBelongsToLaterAssignment(s, trimmedOffset+len(trimmed)-len(stripped), quote, shellCtx, parity)
	}
	return nextQuoteBelongsToLaterAssignment(s, trimmedOffset, quote, shellCtx, parity)
}

func nextQuoteBelongsToLaterAssignment(s string, afterStart int, quote byte, shellCtx bool, parity *lineQuoteParity) bool {
	after := s[afterStart:]
	trimmed := strings.TrimLeft(after, " \t\r\n")
	if trimmed == "" {
		return true
	}
	trimmedOffset := afterStart + len(after) - len(trimmed)
	beforeNextQuote, restAfterQuote, ok := strings.Cut(trimmed, string(quote))
	if !ok {
		return shellCtx && quote == '\'' && !strings.ContainsAny(trimmed, `"'`)
	}
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(beforeNextQuote, -1)
	if len(locs) == 0 {
		return false
	}
	last := locs[len(locs)-1]
	if last[1] != len(beforeNextQuote) || isArrowFunctionHead(beforeNextQuote, last[0], last[1]) {
		return false
	}
	if quote == '`' {
		return strings.IndexByte(restAfterQuote, '`') >= 0
	}
	if looksLikeEmptyFollowingQuote(restAfterQuote) {
		return false
	}
	restStart := trimmedOffset + len(beforeNextQuote) + 1
	if parity != nil {
		return parity.hasOddCloseQuotesOnLine(s, restStart, quote)
	}
	return countUnescapedQuotesOnFirstLine(restAfterQuote, quote)%2 == 1
}

func looksLikeEmptyFollowingQuote(restAfterQuote string) bool {
	trimmed := strings.TrimLeft(restAfterQuote, " \t")
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "//") || strings.HasPrefix(trimmed, "/*") {
		return true
	}
	switch trimmed[0] {
	case ';', ',', ')', ']', '}', '+', '|', '&', '?', ':', '=', '!', '#', '.', '\r', '\n':
		return true
	default:
		return false
	}
}

func countUnescapedQuotesOnFirstLine(s string, quote byte) int {
	lineEnd := len(s)
	if idx := strings.IndexAny(s, "\r\n"); idx >= 0 {
		lineEnd = idx
	}
	count := 0
	for i := 0; i < lineEnd; i++ {
		if count%2 == 1 {
			if s[i] == '#' || (s[i] == '/' && i+1 < lineEnd && s[i+1] == '/') {
				break
			}
			if s[i] != quote && (s[i] == '"' || s[i] == '\'' || s[i] == '`') {
				i = skipOtherQuotedOnLine(s, i, lineEnd)
				continue
			}
		} else if i > 0 && s[i] == '/' && i+1 < lineEnd && s[i+1] == '/' && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == ';') {
			break
		}
		if quote == '"' && s[i] == '\\' && i+1 < lineEnd {
			if s[i+1] == '\\' {
				i++
				continue
			}
			if s[i+1] == '"' && i+1 < lineEnd-1 && (!isStatementSepAfterQuote(s[i+2]) || strings.IndexByte(s[i+2:lineEnd], '"') >= 0) {
				i++
				continue
			}
		}
		if s[i] == quote {
			count++
		}
	}
	return count
}

func skipOtherQuotedOnLine(s string, start, lineEnd int) int {
	other := s[start]
	i := start + 1
	for i < lineEnd && s[i] != other {
		if s[i] == '\\' && i+1 < lineEnd && (other != '\'' || s[i+1] == '\\' || s[i+1] == '\'') {
			i += 2
			continue
		}
		i++
	}
	return i
}

func isStatementSepAfterQuote(c byte) bool {
	return c == ';' || c == ',' || c == ' ' || c == '\t' || c == '&' || c == '|'
}

func scanUnquotedAssignmentValue(s string, start int, parity *lineQuoteParity) int {
	rest := s[start:]
	i := 0
	for i < len(rest) {
		c := rest[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
			break
		}
		if c == '"' || c == '\'' {
			if !parity.canStartAdjacentQuote(s, start+i, c) {
				break
			}
			segLen := scanQuotedAssignmentValue(s, start+i, true, parity)
			if segLen == 0 {
				break
			}
			i += segLen
			continue
		}
		if c == '`' {
			if end, _ := scanBacktickTemplate(rest[i:], false); end > 0 {
				i += end
				continue
			}
		}
		if c == '\\' {
			if i+1 >= len(rest) {
				break
			}
			next := rest[i+1]
			if next == '\n' {
				i += 2
				continue
			}
			if next == '\r' && i+2 < len(rest) && rest[i+2] == '\n' {
				i += 3
				continue
			}
			if next == '\r' || next == '\f' {
				break
			}
			if (next == '"' || next == '\'') && !continuesUnquotedAfterEscapedQuote(rest[i+2:]) {
				break
			}
			i += 2
			continue
		}
		i++
	}
	return i
}

type lineCloseQuoteCache struct {
	ready     bool
	lineStart int
	lineEnd   int
	parity    []uint8
}

type lineQuoteParity struct {
	ready           bool
	cursor          int
	lineEnd         int
	remDouble       int
	remSingle       int
	seenDouble      int
	btReady         bool
	btLineStart     int
	btLineEnd       int
	btCursor        int
	btSeen          int
	lastBacktickSet bool
	lastBacktick    int
	closeDouble     lineCloseQuoteCache
	closeSingle     lineCloseQuoteCache
}

func (p *lineQuoteParity) backtickCountBefore(s string, pos int) (int, int) {
	if p != nil && p.btReady && pos >= p.btCursor && pos <= p.btLineEnd {
		for p.btCursor < pos {
			if s[p.btCursor] == '`' {
				p.btSeen++
			}
			p.btCursor++
		}
		return p.btSeen, p.btLineStart
	}
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	lineEnd := len(s)
	if idx := strings.IndexAny(s[pos:], "\r\n"); idx >= 0 {
		lineEnd = pos + idx
	}
	seen := 0
	for i := lineStart; i < pos; i++ {
		if s[i] == '`' {
			seen++
		}
	}
	if p != nil {
		p.btReady = true
		p.btLineStart = lineStart
		p.btLineEnd = lineEnd
		p.btCursor = pos
		p.btSeen = seen
	}
	return seen, lineStart
}

func (p *lineQuoteParity) hasBacktickAfter(s string, pos int) bool {
	if p == nil {
		return strings.IndexByte(s[pos+1:], '`') >= 0
	}
	if !p.lastBacktickSet {
		p.lastBacktick = strings.LastIndexByte(s, '`')
		p.lastBacktickSet = true
	}
	return p.lastBacktick > pos
}

func (p *lineQuoteParity) hasOddCloseQuotesOnLine(s string, pos int, quote byte) bool {
	if pos >= len(s) {
		return false
	}
	cache := &p.closeSingle
	if quote == '"' {
		cache = &p.closeDouble
	}
	if !cache.ready || pos < cache.lineStart || pos >= cache.lineEnd {
		initCloseQuotesOnLine(cache, s, pos, quote)
	}
	return (cache.parity[pos-cache.lineStart] & 1) == 1
}

func initCloseQuotesOnLine(cache *lineCloseQuoteCache, s string, pos int, quote byte) {
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	lineEnd := len(s)
	if idx := strings.IndexAny(s[pos:], "\r\n"); idx >= 0 {
		lineEnd = pos + idx
	}
	lineLen := lineEnd - lineStart
	dp := make([]uint8, lineLen+1)
	dp[lineLen] = 2
	lastDouble := -1
	if quote == '"' {
		if idx := strings.LastIndexByte(s[lineStart:lineEnd], '"'); idx >= 0 {
			lastDouble = lineStart + idx
		}
	}
	nextDouble, nextSingle, nextBacktick := lineEnd, lineEnd, lineEnd
	for i := lineEnd - 1; i >= lineStart; i-- {
		rel := i - lineStart
		r0 := stepCloseParityEven(s, i, lineStart, lineEnd, quote, lastDouble, dp)
		r1 := stepCloseParityOdd(s, i, lineStart, lineEnd, quote, lastDouble, nextDouble, nextSingle, nextBacktick, dp)
		dp[rel] = r0 | (r1 << 1)
		c := s[i]
		if (c == '"' || c == '\'' || c == '`') && countLineBackslashesBefore(s, lineStart, i)%2 == 0 {
			switch c {
			case '"':
				nextDouble = i
			case '\'':
				nextSingle = i
			case '`':
				nextBacktick = i
			}
		}
	}
	cache.ready = true
	cache.lineStart = lineStart
	cache.lineEnd = lineEnd
	cache.parity = dp
}

func stepCloseParityEven(s string, i, lineStart, lineEnd int, quote byte, lastDouble int, dp []uint8) uint8 {
	rel := i - lineStart
	if i > lineStart && s[i] == '/' && i+1 < lineEnd && s[i+1] == '/' && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == ';') {
		return 0
	}
	if isSkippedDoubleQuoteEscape(s, i, lineEnd, quote, lastDouble) {
		return dp[rel+2] & 1
	}
	if s[i] == quote {
		return (dp[rel+1] >> 1) & 1
	}
	return dp[rel+1] & 1
}

func stepCloseParityOdd(s string, i, lineStart, lineEnd int, quote byte, lastDouble, nextDouble, nextSingle, nextBacktick int, dp []uint8) uint8 {
	rel := i - lineStart
	c := s[i]
	if c == '#' || (c == '/' && i+1 < lineEnd && s[i+1] == '/') {
		return 1
	}
	if c != quote && (c == '"' || c == '\'' || c == '`') {
		var endIdx int
		switch c {
		case '"':
			endIdx = nextDouble
		case '\'':
			endIdx = nextSingle
		default:
			endIdx = nextBacktick
		}
		if endIdx < lineEnd {
			return (dp[endIdx+1-lineStart] >> 1) & 1
		}
		return 1
	}
	if isSkippedDoubleQuoteEscape(s, i, lineEnd, quote, lastDouble) {
		return (dp[rel+2] >> 1) & 1
	}
	if c == quote {
		return dp[rel+1] & 1
	}
	return (dp[rel+1] >> 1) & 1
}

func isSkippedDoubleQuoteEscape(s string, i, lineEnd int, quote byte, lastDouble int) bool {
	if quote != '"' || s[i] != '\\' || i+1 >= lineEnd {
		return false
	}
	if s[i+1] == '\\' {
		return true
	}
	return s[i+1] == '"' && i+1 < lineEnd-1 && (!isStatementSepAfterQuote(s[i+2]) || lastDouble > i+1)
}

func countLineBackslashesBefore(s string, lineStart, idx int) int {
	bs := 0
	for j := idx - 1; j >= lineStart && s[j] == '\\'; j-- {
		bs++
	}
	return bs
}

func (p *lineQuoteParity) advanceTo(s string, pos int) {
	if p.ready && pos >= p.cursor && pos < p.lineEnd {
		for p.cursor < pos {
			if s[p.cursor] == '\\' && p.cursor+1 < p.lineEnd && (s[p.cursor+1] == '\\' || s[p.cursor+1] == '"') {
				p.cursor += 2
				continue
			}
			switch s[p.cursor] {
			case '"':
				p.remDouble--
				p.seenDouble++
			case '\'':
				p.remSingle--
			}
			p.cursor++
		}
		return
	}
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	seenDouble := 0
	for i := lineStart; i < pos; i++ {
		if s[i] == '\\' && i+1 < pos && (s[i+1] == '\\' || s[i+1] == '"') {
			i++
			continue
		}
		if s[i] == '"' {
			seenDouble++
		}
	}
	end := pos
	remDouble, remSingle := 0, 0
	for end < len(s) {
		c := s[end]
		if c == '\r' || c == '\n' {
			break
		}
		if c == '\\' && end+1 < len(s) && (s[end+1] == '\\' || s[end+1] == '"') {
			end += 2
			continue
		}
		switch c {
		case '"':
			remDouble++
		case '\'':
			remSingle++
		}
		end++
	}
	p.ready = true
	p.cursor = pos
	p.lineEnd = end
	p.remDouble = remDouble
	p.remSingle = remSingle
	p.seenDouble = seenDouble
}

func (p *lineQuoteParity) canStartAdjacentQuote(s string, pos int, quote byte) bool {
	if pos+1 >= len(s) {
		return false
	}
	p.advanceTo(s, pos)
	if quote == '"' {
		if p.remDouble < 2 || p.remDouble%2 != 0 {
			return false
		}
		if p.seenDouble%2 == 1 && looksLikeOuterClosingDelimiter(s[pos+1:]) {
			return false
		}
		return true
	}
	return p.remSingle >= 2 && p.remSingle%2 == 0
}

func startsAdjacentShellQuotedSegment(s string, pos int, parity *lineQuoteParity) bool {
	if pos+1 >= len(s) || (s[pos] != '"' && s[pos] != '\'') {
		return false
	}
	return parity.canStartAdjacentQuote(s, pos, s[pos])
}

func looksLikeOuterClosingDelimiter(after string) bool {
	trimmed := strings.TrimLeft(after, " \t")
	if trimmed == "" {
		return true
	}
	switch trimmed[0] {
	case ',', ';', ')', ']', '}', ':', '\r', '\n':
		return true
	default:
		return false
	}
}

func continuesUnquotedAfterEscapedQuote(after string) bool {
	if len(after) == 0 {
		return false
	}
	c := after[0]
	return c != ' ' && c != '\t' && c != '\r' && c != '\n' && c != '\f' && c != '"' && c != '\'' && c != ',' && c != '}' && c != ']' && c != ';'
}

func redactedAssignmentValue(value string) string {
	for _, quote := range []string{`\"`, `\'`, `"`, `'`, "`"} {
		if len(value) >= 2*len(quote) && strings.HasPrefix(value, quote) && strings.HasSuffix(value, quote) {
			return quote + redactedValue + quote
		}
	}
	return redactedValue
}
