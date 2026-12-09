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
	sensitiveAssignmentHead = `((?:\\?["'])?)(` + sensitiveName + `)((?:\\?["'])?)(\s*(?::=|=>|[:=])\s*)`
	escapedQuotedValue      = `\\"(?:[^"\\]|\\\\\\"|\\[^"])*\\"|\\'(?:[^'\\]|\\\\\\'|\\[^'])*\\'`
)

var (
	authorizationQuotedHeaderRe     = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `\\?["'])` + authorizationScheme + `(?:` + authParam + `(?:[ \t]*,[ \t]*` + authParam + `)*|` + token68 + `)`)
	authorizationHeaderRe           = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `)` + authorizationScheme + `(?:` + authParamOpen + `(?:[ \t]*,[ \t]*` + authParamOpen + `)*|` + token68 + `)`)
	txnTokenHeaderRe                = regexp.MustCompile(`(?i)\b(txn-token\s*:\s*)[A-Za-z0-9._~+/=-]+`)
	cookieHeaderRe                  = regexp.MustCompile(`(?i)\b((?:set-cookie|cookie)\s*:\s*)[^\r\n]+`)
	sensitiveAssignmentHeadRe       = regexp.MustCompile(`(?i)` + sensitiveAssignmentHead)
	sensitiveAssignmentHeadPrefixRe = regexp.MustCompile(`(?i)^` + sensitiveAssignmentHead)
	escapedQuotedValueRe            = regexp.MustCompile(`^(?:` + escapedQuotedValue + `)`)
	naturalLanguageSecretRe         = regexp.MustCompile(`(?i)\b((?:api\s+key|token|secret|password|credential)\s+is\s+)([^\s]+)`)
	wellKnownTokenBody              = `(?:sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{30,}|xox[abposr]-[A-Za-z0-9-]{10,}|xapp-[A-Za-z0-9-]{10,}|` +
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
		valLen := scanSensitiveAssignmentValue(s[valStart:])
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
	pos := 0
	for pos < len(s) {
		loc := sensitiveAssignmentHeadRe.FindStringIndex(s[pos:])
		if loc == nil {
			return false
		}
		valStart := pos + loc[1]
		rest := s[valStart:]
		if hasOpenTemplateOrQuote(rest) {
			return true
		}
		valLen := scanSensitiveAssignmentValue(rest)
		if valLen == 0 {
			pos = valStart
			continue
		}
		pos = valStart + valLen
	}
	return false
}

func hasOpenTemplateOrQuote(rest string) bool {
	if len(rest) == 0 {
		return false
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		return escapedQuotedValueRe.FindStringIndex(rest) == nil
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

func scanSensitiveAssignmentValue(rest string) int {
	if len(rest) == 0 {
		return 0
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		if loc := escapedQuotedValueRe.FindStringIndex(rest); loc != nil {
			return loc[1]
		}
		return scanUnterminatedEscapedQuotedValue(rest)
	}
	switch rest[0] {
	case '`':
		end, _ := scanBacktickTemplate(rest)
		if end == 0 && strings.Contains(rest, "${") && !strings.Contains(rest, "${`") {
			end = scanRawBacktickValue(rest)
		}
		if end > 0 {
			if end < len(rest) && (hasAdjacentShellWordSuffix(rest[end:]) || startsAdjacentShellQuotedSegment(rest[end:])) {
				return end + scanUnquotedAssignmentValue(rest[end:])
			}
			return end
		}
		return scanUnterminatedBacktickValue(rest)
	case '"', '\'':
		end := scanQuotedAssignmentValue(rest)
		if end > 0 && end < len(rest) && (hasAdjacentShellWordSuffix(rest[end:]) || startsAdjacentShellQuotedSegment(rest[end:])) {
			return end + scanUnquotedAssignmentValue(rest[end:])
		}
		return end
	default:
		return scanUnquotedAssignmentValue(rest)
	}
}

func scanUnterminatedEscapedQuotedValue(rest string) int {
	quote := rest[1]
	for i := 2; i < len(rest); i++ {
		if rest[i] == '\\' {
			if i+1 < len(rest) && rest[i+1] == quote {
				return i
			}
			i++
			continue
		}
		if rest[i] == quote {
			return i
		}
	}
	return len(rest)
}

func scanUnterminatedBacktickValue(rest string) int {
	if strings.ContainsAny(rest, "\r\n") || strings.Contains(rest, "${") || strings.Contains(rest, "\\`") {
		return len(rest)
	}
	return scanUnquotedAssignmentValue(rest)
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
	if idx == len(rest)-1 {
		return true
	}
	if countPrecedingBackslashes(rest, idx)%2 == 0 {
		return true
	}
	after := rest[idx+1:]
	switch after[0] {
	case ';', ',', '\r', '\n':
		return nextQuoteIsImmediatelyFollowingAssignment(after[1:], '"')
	case '&', '|':
		return nextQuoteIsImmediatelyFollowingAssignment(strings.TrimLeft(after, "&|"), '"')
	case ' ', '\t':
		trimmed := strings.TrimLeft(after, " \t")
		if strings.HasPrefix(trimmed, "&&") || strings.HasPrefix(trimmed, "||") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ";") {
			return nextQuoteIsImmediatelyFollowingAssignment(strings.TrimLeft(trimmed, "&|;"), '"')
		}
		return startsWithClosedQuotedAssignment(trimmed, '"')
	default:
		return false
	}
}

func nextQuoteIsImmediatelyFollowingAssignment(after string, quote byte) bool {
	trimmed := strings.TrimLeft(after, " \t\r\n")
	if trimmed == "" {
		return true
	}
	return startsWithClosedQuotedAssignment(trimmed, quote)
}

func startsWithClosedQuotedAssignment(trimmed string, quote byte) bool {
	stripped := strings.TrimLeft(trimmed, "-$")
	loc := sensitiveAssignmentHeadPrefixRe.FindStringIndex(stripped)
	if loc == nil {
		return false
	}
	afterHead := stripped[loc[1]:]
	return len(afterHead) > 0 && afterHead[0] == quote && strings.IndexByte(afterHead[1:], quote) >= 0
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
		return nextQuoteBelongsToLaterAssignment(after[1:], quote, true)
	}
	if after[0] == '&' || after[0] == '|' {
		return nextQuoteBelongsToLaterAssignment(strings.TrimLeft(after, "&|"), quote, true)
	}
	if after[0] != ' ' && after[0] != '\t' {
		return false
	}
	trimmed := strings.TrimLeft(after, " \t")
	if strings.HasPrefix(trimmed, "&&") || strings.HasPrefix(trimmed, "||") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ";") {
		return nextQuoteBelongsToLaterAssignment(strings.TrimLeft(trimmed, "&|;"), quote, true)
	}
	return nextQuoteBelongsToLaterAssignment(trimmed, quote, false)
}

func nextQuoteBelongsToLaterAssignment(after string, quote byte, allowNoQuote bool) bool {
	trimmed := strings.TrimLeft(after, " \t\r\n")
	if trimmed == "" {
		return true
	}
	beforeNextQuote, restAfterQuote, ok := strings.Cut(trimmed, string(quote))
	if !ok {
		return allowNoQuote
	}
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(beforeNextQuote, -1)
	if len(locs) == 0 || locs[len(locs)-1][1] != len(beforeNextQuote) {
		return false
	}
	return strings.IndexByte(restAfterQuote, quote) >= 0
}

func scanUnquotedAssignmentValue(rest string) int {
	i := 0
	var lineParity lineQuoteParity
	for i < len(rest) {
		c := rest[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
			break
		}
		if c == '"' || c == '\'' {
			if !lineParity.canStartAdjacentQuote(rest, i, c) {
				break
			}
			segLen := scanQuotedAssignmentValue(rest[i:])
			if segLen == 0 {
				break
			}
			lineParity.consume(rest[i : i+segLen])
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
	lineEnd   int
	remDouble int
	remSingle int
}

func (p *lineQuoteParity) init(rest string, pos int) {
	if p.ready && pos < p.lineEnd {
		return
	}
	end := pos
	remDouble, remSingle := 0, 0
	for end < len(rest) {
		c := rest[end]
		if c == '\r' || c == '\n' {
			break
		}
		if c == '\\' && end+1 < len(rest) && rest[end+1] == '"' {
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
	p.lineEnd = end
	p.remDouble = remDouble
	p.remSingle = remSingle
}

func (p *lineQuoteParity) canStartAdjacentQuote(rest string, pos int, quote byte) bool {
	if pos+1 >= len(rest) || looksLikeOuterClosingQuote(rest[pos+1:]) {
		return false
	}
	p.init(rest, pos)
	if quote == '"' {
		return p.remDouble >= 2 && p.remDouble%2 == 0
	}
	return p.remSingle >= 2 && p.remSingle%2 == 0
}

func (p *lineQuoteParity) consume(segment string) {
	if !p.ready {
		return
	}
	for j := 0; j < len(segment); j++ {
		c := segment[j]
		if c == '\r' || c == '\n' {
			p.ready = false
			return
		}
		if c == '\\' && j+1 < len(segment) && segment[j+1] == '"' {
			j++
			continue
		}
		switch c {
		case '"':
			p.remDouble--
		case '\'':
			p.remSingle--
		}
	}
}

func startsAdjacentShellQuotedSegment(rest string) bool {
	if len(rest) < 2 || (rest[0] != '"' && rest[0] != '\'') {
		return false
	}
	var parity lineQuoteParity
	return parity.canStartAdjacentQuote(rest, 0, rest[0])
}

func looksLikeOuterClosingQuote(after string) bool {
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
