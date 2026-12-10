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
		valStart, skip := normalizeArrowAssignment(s, matchStart, pos+loc[1])
		if skip {
			out.WriteString(s[pos:valStart])
			pos = valStart
			continue
		}
		head := s[matchStart:valStart]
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
		valStart, skip := normalizeArrowAssignment(s, matchStart, pos+loc[1])
		if skip {
			pos = valStart
			continue
		}
		head := s[matchStart:valStart]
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
	_, skip := normalizeArrowAssignment(s, matchStart, valStart)
	return skip
}

func normalizeArrowAssignment(s string, matchStart, valStart int) (int, bool) {
	head := s[matchStart:valStart]
	beforeArrow, afterArrow, ok := strings.Cut(head, "=>")
	if !ok {
		return valStart, false
	}
	keyPart := strings.TrimSpace(beforeArrow)
	if keyPart == "" {
		return valStart, true
	}
	for _, quote := range []string{`\"`, `\'`, `"`, `'`} {
		if len(keyPart) >= 2*len(quote) && strings.HasPrefix(keyPart, quote) && strings.HasSuffix(keyPart, quote) {
			return valStart, false
		}
	}
	if keyPart[0] == ':' && isStandaloneSymbolColon(s, matchStart) {
		return valStart, false
	}
	hasSpaceBefore := len(beforeArrow) > 0 && (beforeArrow[len(beforeArrow)-1] == ' ' || beforeArrow[len(beforeArrow)-1] == '\t')
	hasSpaceAfter := len(afterArrow) > 0
	if hasSpaceBefore && hasSpaceAfter {
		return valStart, true
	}
	if !hasSpaceAfter && valStart < len(s) && !isOpenWordWhitespace(s[valStart]) {
		return matchStart + len(beforeArrow) + 1, false
	}
	return valStart, false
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
	canRegex   bool
	parenStack []bool
	prevIdent  string
	forAwait   bool
	dotCount   int
	inIdent    bool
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
				stack = append(stack, templateScanFrame{expr: true, braceDepth: 1, canRegex: true})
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
				if len(stack) > 0 && stack[len(stack)-1].expr {
					stack[len(stack)-1].canRegex = false
					stack[len(stack)-1].prevIdent = ""
					stack[len(stack)-1].forAwait = false
				}
			}
			continue
		}
		backslashes = 0
		nextIdx, pushTemplate, popExpr, unclosed := stepTemplateExprChar(rest, i, top)
		if unclosed {
			unclosedQuote = true
		}
		if pushTemplate {
			stack = append(stack, templateScanFrame{expr: false})
		} else if popExpr {
			stack = stack[:len(stack)-1]
		}
		i = nextIdx
	}
	return 0, false
}

func stepTemplateExprChar(rest string, i int, top *templateScanFrame) (int, bool, bool, bool) {
	c := rest[i]
	if isJSWhitespace(c) {
		return i, false, false, false
	}
	switch c {
	case '{':
		top.braceDepth++
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		return i, false, false, false
	case '}':
		top.braceDepth--
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		return i, false, top.braceDepth == 0, false
	case '(':
		top.parenStack = append(top.parenStack, isJSControlHeaderKeyword(top.prevIdent) || top.forAwait)
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		return i, false, false, false
	case ')':
		isCtrl := false
		if n := len(top.parenStack); n > 0 {
			isCtrl = top.parenStack[n-1]
			top.parenStack = top.parenStack[:n-1]
		}
		top.canRegex = isCtrl
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		return i, false, false, false
	case '`':
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		return i, true, false, false
	case '"', '\'':
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount = 0
		end := skipQuotedInTemplateExpr(rest, i)
		if end < 0 {
			return i, false, false, true
		}
		return end, false, false, false
	case '/':
		top.dotCount = 0
		return stepTemplateExprSlash(rest, i, top)
	case '.':
		top.prevIdent = ""
		top.forAwait = false
		if i+2 < len(rest) && rest[i+1] == '.' && rest[i+2] == '.' {
			top.canRegex = true
			top.dotCount = 0
			return i + 2, false, false, false
		}
		top.canRegex = false
		top.dotCount = 0
		return i, false, false, false
	}
	if isJSIdentChar(c) {
		end := i + 1
		for end < len(rest) && isJSIdentChar(rest[end]) {
			end++
		}
		ident := rest[i:end]
		top.forAwait = top.prevIdent == jsKeywordFor && ident == jsKeywordAwait
		top.prevIdent = ident
		top.dotCount = 0
		top.canRegex = isJSRegexPrefixKeyword(ident)
		return end - 1, false, false, false
	}
	top.prevIdent = ""
	top.forAwait = false
	top.dotCount = 0
	top.canRegex = isJSRegexPrefixPunct(c)
	return i, false, false, false
}

func stepTemplateExprSlash(rest string, start int, top *templateScanFrame) (int, bool, bool, bool) {
	if start+1 < len(rest) && rest[start+1] == '/' {
		if nl := strings.IndexAny(rest[start+2:], "\r\n"); nl >= 0 {
			return start + 2 + nl, false, false, false
		}
		return len(rest) - 1, false, false, false
	}
	if start+1 < len(rest) && rest[start+1] == '*' {
		if end := strings.Index(rest[start+2:], "*/"); end >= 0 {
			return start + 2 + end + 1, false, false, false
		}
		return start, false, false, true
	}
	if !top.canRegex {
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		return start, false, false, false
	}
	end, matched := scanJSRegexLiteral(rest, start)
	if !matched {
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		return start, false, false, false
	}
	top.canRegex = false
	top.prevIdent = ""
	top.forAwait = false
	if end < 0 {
		return start, false, false, true
	}
	return end, false, false, false
}

func scanJSRegexLiteral(rest string, start int) (int, bool) {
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

type backtickTemplateScanner struct {
	literalBackslash bool
	started          bool
	stack            []templateScanFrame
	backslashes      int
	pendingDollar    bool
	quote            byte
	quoteEscape      bool
	inLineComment    bool
	inBlockComment   bool
	pendingSlash     bool
	pendingBlockEnd  bool
	inRegex          bool
	regexClass       bool
	regexEscape      bool
}

func (s *backtickTemplateScanner) init(literalBackslash bool) {
	s.literalBackslash = literalBackslash
	s.stack = []templateScanFrame{{expr: false}}
}

func (s *backtickTemplateScanner) feed(chunk string) (int, bool) {
	i := 0
	if !s.started {
		if chunk == "" {
			return 0, false
		}
		if chunk[0] != '`' {
			return 0, false
		}
		s.started = true
		i = 1
	}
	if s.literalBackslash {
		if idx := strings.IndexByte(chunk[i:], '`'); idx >= 0 {
			return i + idx + 1, true
		}
		return len(chunk), false
	}
	for ; i < len(chunk); i++ {
		c := chunk[i]
		top := &s.stack[len(s.stack)-1]
		if !top.expr {
			if s.pendingDollar {
				s.pendingDollar = false
				if c == '{' {
					s.stack = append(s.stack, templateScanFrame{expr: true, braceDepth: 1, canRegex: true})
					continue
				}
			}
			if c == '\\' {
				s.backslashes++
				continue
			}
			evenBS := s.backslashes%2 == 0
			s.backslashes = 0
			if c == '$' && evenBS {
				s.pendingDollar = true
				continue
			}
			if c != '`' {
				continue
			}
			if len(s.stack) == 1 {
				if evenBS {
					return i + 1, true
				}
			} else if evenBS {
				s.stack = s.stack[:len(s.stack)-1]
				if len(s.stack) > 0 && s.stack[len(s.stack)-1].expr {
					s.stack[len(s.stack)-1].canRegex = false
					s.stack[len(s.stack)-1].prevIdent = ""
					s.stack[len(s.stack)-1].forAwait = false
				}
			}
			continue
		}
		s.stepExprByte(c, top)
	}
	return len(chunk), false
}

func (s *backtickTemplateScanner) stepExprByte(c byte, top *templateScanFrame) {
	if s.stepExprCommentOrLiteral(c, top) {
		return
	}
	if s.pendingSlash {
		s.pendingSlash = false
		if s.stepPendingSlash(c, top) {
			return
		}
	}
	if isJSIdentChar(c) {
		if !top.inIdent {
			top.forAwait = top.prevIdent == jsKeywordFor
			top.prevIdent = string(c)
			top.dotCount = 0
			top.inIdent = true
		} else if len(top.prevIdent) < 16 {
			top.prevIdent += string(c)
		}
		top.canRegex = isJSRegexPrefixKeyword(top.prevIdent)
		return
	}
	if top.inIdent {
		top.forAwait = top.forAwait && top.prevIdent == jsKeywordAwait
		top.inIdent = false
	}
	if isJSWhitespace(c) {
		top.dotCount = 0
		return
	}
	s.stepExprToken(c, top)
}

func isJSWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v'
}

func (s *backtickTemplateScanner) stepExprCommentOrLiteral(c byte, top *templateScanFrame) bool {
	if s.inLineComment {
		if c == '\r' || c == '\n' {
			s.inLineComment = false
		}
		return true
	}
	if s.inBlockComment {
		if s.pendingBlockEnd {
			s.pendingBlockEnd = false
			if c == '/' {
				s.inBlockComment = false
				return true
			}
		}
		if c == '*' {
			s.pendingBlockEnd = true
		}
		return true
	}
	if s.inRegex {
		s.stepExprRegexByte(c, top)
		return true
	}
	if s.quote != 0 {
		if s.quoteEscape {
			s.quoteEscape = false
			return true
		}
		if c == '\\' {
			s.quoteEscape = true
			return true
		}
		if c == s.quote {
			s.quote = 0
		}
		return true
	}
	return false
}

func (s *backtickTemplateScanner) stepExprRegexByte(c byte, top *templateScanFrame) {
	if c == '\r' || c == '\n' {
		s.inRegex = false
		s.regexClass = false
		s.regexEscape = false
		return
	}
	if s.regexEscape {
		s.regexEscape = false
		return
	}
	if c == '\\' {
		s.regexEscape = true
		return
	}
	if c == '[' {
		s.regexClass = true
		return
	}
	if c == ']' && s.regexClass {
		s.regexClass = false
		return
	}
	if c == '/' && !s.regexClass {
		s.inRegex = false
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		top.inIdent = false
	}
}

func (s *backtickTemplateScanner) stepPendingSlash(c byte, top *templateScanFrame) bool {
	if c == '/' {
		s.inLineComment = true
		return true
	}
	if c == '*' {
		s.inBlockComment = true
		return true
	}
	if top.canRegex && c != '\r' && c != '\n' {
		s.inRegex = true
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		top.inIdent = false
		s.stepExprRegexByte(c, top)
		return true
	}
	top.canRegex = true
	top.prevIdent = ""
	top.forAwait = false
	top.inIdent = false
	return false
}

func (s *backtickTemplateScanner) stepExprToken(c byte, top *templateScanFrame) {
	if c == '.' {
		top.prevIdent = ""
		top.forAwait = false
		top.dotCount++
		if top.dotCount == 3 {
			top.canRegex = true
			top.dotCount = 0
		} else {
			top.canRegex = false
		}
		return
	}
	top.dotCount = 0
	switch c {
	case '{':
		top.braceDepth++
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
	case '}':
		top.braceDepth--
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
		if top.braceDepth == 0 {
			s.stack = s.stack[:len(s.stack)-1]
		}
	case '(':
		top.parenStack = append(top.parenStack, isJSControlHeaderKeyword(top.prevIdent) || top.forAwait)
		top.canRegex = true
		top.prevIdent = ""
		top.forAwait = false
	case ')':
		isCtrl := false
		if n := len(top.parenStack); n > 0 {
			isCtrl = top.parenStack[n-1]
			top.parenStack = top.parenStack[:n-1]
		}
		top.canRegex = isCtrl
		top.prevIdent = ""
		top.forAwait = false
	case '`':
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		s.stack = append(s.stack, templateScanFrame{expr: false})
	case '"', '\'':
		top.canRegex = false
		top.prevIdent = ""
		top.forAwait = false
		s.quote = c
	case '/':
		s.pendingSlash = true
	default:
		top.prevIdent = ""
		top.forAwait = false
		top.canRegex = isJSRegexPrefixPunct(c)
	}
}

func isJSRegexPrefixPunct(c byte) bool {
	switch c {
	case '[', ',', ';', ':', '=', '!', '&', '|', '?', '+', '-', '*', '%', '^', '~', '<', '>':
		return true
	default:
		return false
	}
}

const (
	jsKeywordAwait = "await"
	jsKeywordFor   = "for"
)

func isJSRegexPrefixKeyword(ident string) bool {
	switch ident {
	case "return", "case", "throw", "in", "of", "instanceof", "typeof", "void", "delete", "new", "yield", jsKeywordAwait, "else", "do", "debugger":
		return true
	default:
		return false
	}
}

func isJSControlHeaderKeyword(ident string) bool {
	switch ident {
	case "if", "while", jsKeywordFor, "with":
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
		if looksLikeEmptyFollowingQuote(restAfterQuote) {
			return false
		}
		return countUnescapedQuotesOnFirstLine(restAfterQuote, '`') >= 1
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

const maxCloseQuoteLineBytes = 1 << 24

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
	if !cache.ready || pos < cache.lineStart || pos >= cache.lineEnd {
		return countUnescapedQuotesOnFirstLine(s[pos:], quote)%2 == 1
	}
	return (cache.parity[pos-cache.lineStart] & 1) == 1
}

func initCloseQuotesOnLine(cache *lineCloseQuoteCache, s string, pos int, quote byte) {
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	rem := s[pos:]
	lineEnd := len(s)
	if idx := strings.IndexAny(rem, "\r\n"); idx >= 0 {
		lineEnd = len(s) - (len(rem) - idx)
	}
	if lineEnd < lineStart || lineEnd-lineStart > maxCloseQuoteLineBytes {
		return
	}
	lineLen := lineEnd - lineStart
	dp := make([]uint8, lineLen)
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

func closeParityAt(dp []uint8, rel int) uint8 {
	if rel >= len(dp) {
		return 2
	}
	return dp[rel]
}

func stepCloseParityEven(s string, i, lineStart, lineEnd int, quote byte, lastDouble int, dp []uint8) uint8 {
	rel := i - lineStart
	if i > lineStart && s[i] == '/' && i+1 < lineEnd && s[i+1] == '/' && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == ';') {
		return 0
	}
	if isSkippedDoubleQuoteEscape(s, i, lineEnd, quote, lastDouble) {
		return closeParityAt(dp, rel+2) & 1
	}
	if s[i] == quote {
		return (closeParityAt(dp, rel+1) >> 1) & 1
	}
	return closeParityAt(dp, rel+1) & 1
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
			return (closeParityAt(dp, endIdx+1-lineStart) >> 1) & 1
		}
		return 1
	}
	if isSkippedDoubleQuoteEscape(s, i, lineEnd, quote, lastDouble) {
		return (closeParityAt(dp, rel+2) >> 1) & 1
	}
	if c == quote {
		return closeParityAt(dp, rel+1) & 1
	}
	return (closeParityAt(dp, rel+1) >> 1) & 1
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
