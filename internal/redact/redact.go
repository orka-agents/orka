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
		valLen := scanSensitiveAssignmentValue(s, valStart, head, &parity)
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
		rest := s[valStart:]
		if hasOpenTemplateOrQuote(rest) {
			return true
		}
		valLen := scanSensitiveAssignmentValue(s, valStart, head, &parity)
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
	if keyPart[0] == ':' && (matchStart == 0 || !isJSIdentChar(s[matchStart-1])) {
		return false
	}
	return true
}

func hasOpenTemplateOrQuote(rest string) bool {
	if len(rest) == 0 {
		return false
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		_, closed := scanEscapedQuotedValue(rest)
		return !closed
	}
	switch rest[0] {
	case '`':
		_, closed := scanBacktickTemplate(rest)
		return !closed
	case '"', '\'':
		return !hasClosingQuote(rest, rest[0])
	default:
		return false
	}
}

func hasClosingQuote(rest string, quote byte) bool {
	for i := 1; i < len(rest); i++ {
		if rest[i] != quote {
			continue
		}
		if countPrecedingBackslashes(rest, i)%2 == 0 {
			return true
		}
		if i < len(rest)-1 {
			if quote == '"' && isLiteralDoubleQuoteClose(rest, i) {
				return true
			}
			if quote == '\'' && isLiteralQuoteClose(rest, i, quote) {
				return true
			}
		}
	}
	return false
}

func scanSensitiveAssignmentValue(s string, valStart int, head string, parity *lineQuoteParity) int {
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
		end, _ := scanBacktickTemplate(rest)
		if end == 0 && strings.Contains(rest, "${") && !strings.Contains(rest, "${`") {
			end = scanRawBacktickValue(rest)
		}
		if end > 0 {
			if shellCtx && end < len(rest) && (hasAdjacentShellWordSuffix(rest[end:]) || startsAdjacentShellQuotedSegment(s, valStart+end, parity)) {
				return end + scanUnquotedAssignmentValue(s, valStart+end, parity)
			}
			return end
		}
		return scanUnterminatedBacktickValue(s, valStart, parity)
	case '"', '\'':
		end := scanQuotedAssignmentValue(rest)
		if shellCtx && end > 0 && end < len(rest) && (hasAdjacentShellWordSuffix(rest[end:]) || startsAdjacentShellQuotedSegment(s, valStart+end, parity)) {
			return end + scanUnquotedAssignmentValue(s, valStart+end, parity)
		}
		return end
	default:
		return scanUnquotedAssignmentValue(s, valStart, parity)
	}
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
	return end
}

func hasAdjacentShellWordSuffix(after string) bool {
	if len(after) == 0 {
		return false
	}
	for i := range len(after) {
		c := after[i]
		if c == ',' || c == ']' || c == '}' {
			continue
		}
		if c == '`' {
			return strings.IndexByte(after[i+1:], '`') >= 0
		}
		return isAdjacentShellWordChar(c)
	}
	return false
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

func scanBacktickTemplate(rest string) (int, bool) {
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
				if evenBS || isLiteralQuoteClose(rest, i, '`') {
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
	trimmed := strings.TrimRight(before, " \t\r\n")
	if trimmed == "" {
		return true
	}
	last := trimmed[len(trimmed)-1]
	switch last {
	case '(', '[', '{', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>':
		return true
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

func scanQuotedAssignmentValue(rest string) int {
	quote := rest[0]
	if quote == '\'' {
		return scanLiteralQuotedValue(rest, '\'')
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralDoubleQuoteClose(rest, i) {
			return i + 1
		}
	}
	return len(rest)
}

func scanLiteralQuotedValue(rest string, quote byte) int {
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralQuoteClose(rest, i, quote) {
			return i + 1
		}
	}
	return len(rest)
}

func isLiteralDoubleQuoteClose(rest string, idx int) bool {
	return isLiteralQuoteClose(rest, idx, '"')
}

func isLiteralQuoteClose(rest string, idx int, quote byte) bool {
	if idx == len(rest)-1 {
		return true
	}
	if countPrecedingBackslashes(rest, idx)%2 == 0 {
		return true
	}
	after := rest[idx+1:]
	if after[0] == ';' || after[0] == ',' || after[0] == '\r' || after[0] == '\n' {
		return nextQuoteBelongsToLaterAssignment(after[1:], quote)
	}
	if after[0] == '&' || after[0] == '|' {
		return nextQuoteBelongsToLaterAssignment(strings.TrimLeft(after, "&|"), quote)
	}
	if after[0] != ' ' && after[0] != '\t' {
		return false
	}
	trimmed := strings.TrimLeft(after, " \t")
	if strings.HasPrefix(trimmed, "&&") || strings.HasPrefix(trimmed, "||") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ";") {
		return nextQuoteBelongsToLaterAssignment(strings.TrimLeft(trimmed, "&|;"), quote)
	}
	return nextQuoteBelongsToLaterAssignment(trimmed, quote)
}

func nextQuoteBelongsToLaterAssignment(after string, quote byte) bool {
	trimmed := strings.TrimLeft(after, " \t\r\n")
	if trimmed == "" {
		return true
	}
	beforeNextQuote, restAfterQuote, ok := strings.Cut(trimmed, string(quote))
	if !ok {
		return false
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
	case ';', ',', ')', ']', '}', '+', '|', '&', '?', ':', '=', '!', '#', '\r', '\n':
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
			segLen := scanQuotedAssignmentValue(rest[i:])
			if segLen == 0 {
				break
			}
			i += segLen
			continue
		}
		if c == '`' {
			if end, _ := scanBacktickTemplate(rest[i:]); end > 0 {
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

type lineQuoteParity struct {
	ready     bool
	cursor    int
	lineEnd   int
	remDouble int
	remSingle int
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
			case '\'':
				p.remSingle--
			}
			p.cursor++
		}
		return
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
	} else {
		if p.remSingle < 2 || p.remSingle%2 != 0 {
			return false
		}
	}
	if looksLikeOuterClosingQuote(s, pos, quote) {
		return false
	}
	return true
}

func startsAdjacentShellQuotedSegment(s string, pos int, parity *lineQuoteParity) bool {
	if pos+1 >= len(s) || (s[pos] != '"' && s[pos] != '\'') {
		return false
	}
	return parity.canStartAdjacentQuote(s, pos, s[pos])
}

func looksLikeOuterClosingQuote(s string, pos int, quote byte) bool {
	if quote == '"' && hasUnescapedOuterQuoteBefore(s, pos, quote) {
		trimmed := strings.TrimLeft(s[pos+1:], " \t")
		if trimmed == "" {
			return true
		}
		switch trimmed[0] {
		case ',', ';', ')', ']', '}', ':', '\r', '\n':
			return true
		}
	}
	return false
}

func hasUnescapedOuterQuoteBefore(s string, pos int, quote byte) bool {
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	count := 0
	for i := lineStart; i < pos; i++ {
		if quote == '"' && s[i] == '\\' && i+1 < pos && (s[i+1] == '\\' || s[i+1] == '"') {
			i++
			continue
		}
		if s[i] == quote {
			count++
		}
	}
	return count%2 == 1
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
