package redact

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	redactedValue           = "[REDACTED]"
	authorizationPrefix     = `(?:proxy-)?authorization(?:\\?["'])?\s*[:=]\s*(?:\[\s*)?`
	authorizationScheme     = `(?:bearer|basic|token|digest|negotiate|ntlm|apikey|api-key|key|bot|sso-key)\s+`
	authParam               = `[A-Za-z0-9._~+/-]+[ \t]*=[ \t]*(?:` + authParamEscapedValue + `|"(?:[^"\\\r\n]|\\[^\r\n])*"|'[^'\r\n]*'|[A-Za-z0-9._~+/=-]*)`
	authParamOpen           = `[A-Za-z0-9._~+/-]+[ \t]*=[ \t]*(?:` + authParamEscapedValue + `|"(?:[^"\\\r\n]|\\[^\r\n])*"|'[^'\r\n]*'|["'][^\r\n]*|[A-Za-z0-9._~+/=-]*)`
	authParamEscapedValue   = `\\["'](?:[^\\\r\n]|\\[^"'\r\n])*(?:\\["']|$)`
	token68                 = `[A-Za-z0-9._~+/=-]+`
	sensitiveName           = `[A-Z0-9_.-]*(?:api[-_]?key|token|secret|password|passphrase|passwd|pwd|credential|private[-_]?key|client[-_]?secret|access[-_]?token|refresh[-_]?token)[A-Z0-9_.-]*`
	sensitiveAssignmentHead = `((?:\\?["']|:)?)(` + sensitiveName + `)((?:\\?["'])?)(\s*(?::=|=>|[:=])\s*)`
)

var (
	authorizationQuotedHeaderRe = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `\\?["'])` + authorizationScheme + `(?:` + authParam + `(?:[ \t]*,[ \t]*` + authParam + `)*|` + token68 + `)`)
	authorizationHeaderRe       = regexp.MustCompile(`(?i)\b(` + authorizationPrefix + `)` + authorizationScheme + `(?:` + authParamOpen + `(?:[ \t]*,[ \t]*` + authParamOpen + `)*|` + token68 + `)`)
	txnTokenHeaderRe            = regexp.MustCompile(`(?i)\b(txn-token\s*:\s*)[A-Za-z0-9._~+/=-]+`)
	cookieHeaderRe              = regexp.MustCompile(`(?i)\b((?:set-cookie|cookie)\s*:\s*)[^\r\n]+`)
	openHeaderLineRe            = regexp.MustCompile(`(?i)\b(?:(?:proxy-)?authorization|txn-token|transaction-token|set-cookie|cookie)\s*:`)
	sensitiveAssignmentHeadRe   = regexp.MustCompile(`(?i)` + sensitiveAssignmentHead)
	naturalLanguageSecretRe     = regexp.MustCompile(`(?i)\b((?:api\s+key|token|secret|password|passphrase|credential)\s+is\s+)([^\s]+)`)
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
	return sensitiveTextWithBudget(s, maxJSONEmbedDepth)
}

func sensitiveTextWithBudget(s string, maxEmbedDepth int) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	trimmed := strings.TrimSpace(s)
	if maxEmbedDepth > 0 && len(trimmed) >= 2 {
		switch trimmed[0] {
		case '{', '[':
			if doc, ok := jsonDocumentWithBudget(s, sensitiveTextPlain, nil, maxEmbedDepth, nil); ok {
				return doc
			}
		case '"':
			if scalar, ok := jsonStringScalarWithBudget(s, sensitiveTextPlain, nil, maxEmbedDepth, nil); ok {
				return scalar
			}
		}
	}
	return sensitiveTextPlain(s)
}

func SensitiveTextPlain(s string) string {
	return sensitiveTextPlain(s)
}

func sensitiveTextPlain(s string) string {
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
	s = redactNaturalLanguageSecrets(s)
	s = urlCredentialRe.ReplaceAllString(s, `${1}`+redactedValue+`@`)
	s = signedURLQueryRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = webhookURLPathRe.ReplaceAllString(s, `${1}${2}${3}`+redactedValue)
	s = azureConnectionKeyRe.ReplaceAllString(s, `${1}`+redactedValue)
	s = wellKnownTokenRe.ReplaceAllString(s, redactedValue)
	s = jwtRe.ReplaceAllString(s, redactedValue)
	return s
}

func redactNaturalLanguageSecrets(s string) string {
	var out strings.Builder
	var parity lineQuoteParity
	pos := 0
	for pos < len(s) {
		loc := naturalLanguageSecretRe.FindStringSubmatchIndex(s[pos:])
		if loc == nil {
			out.WriteString(s[pos:])
			break
		}
		matchStart := pos + loc[0]
		label := strings.ToLower(strings.TrimSpace(s[matchStart : pos+loc[3]]))
		valStart := pos + loc[4]
		firstTokenEnd := pos + loc[5]
		valEnd := scanNaturalLanguageSecretValue(s, matchStart, valStart, firstTokenEnd, label, &parity)
		if valEnd <= valStart {
			out.WriteString(s[pos:valStart])
			pos = valStart
			continue
		}
		out.WriteString(s[pos:valStart])
		out.WriteString(redactedAssignmentValue(s[valStart:valEnd]))
		pos = valEnd
	}
	return out.String()
}

func scanNaturalLanguageSecretValue(s string, matchStart, valStart, firstTokenEnd int, label string, parity *lineQuoteParity) int {
	rest := s[valStart:]
	if len(rest) == 0 {
		return valStart
	}
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		end, closed := scanEscapedQuotedValue(rest)
		if end > 0 {
			if closed && end < len(rest) && isAdjacentNaturalLanguageContinuation(s, matchStart, valStart, valStart+end, parity) {
				return valStart + end + scanUnquotedAssignmentValue(s, matchStart, valStart, valStart+end, parity)
			}
			return valStart + end
		}
	}
	switch rest[0] {
	case '`':
		end, closed := scanBacktickTemplateWithParity(s, valStart, false, parity)
		if end > 0 && closed {
			if end < len(rest) && isAdjacentNaturalLanguageContinuation(s, matchStart, valStart, valStart+end, parity) {
				return valStart + end + scanUnquotedAssignmentValue(s, matchStart, valStart, valStart+end, parity)
			}
			return valStart + end
		}
		return valStart + scanUnterminatedBacktickValue(s, valStart)
	case '"', '\'':
		end := scanQuotedAssignmentValue(s, valStart, false, false, parity)
		if end > 0 && end < len(rest) && isAdjacentNaturalLanguageContinuation(s, matchStart, valStart, valStart+end, parity) {
			return valStart + end + scanUnquotedAssignmentValue(s, matchStart, valStart, valStart+end, parity)
		}
		return valStart + end
	}
	openQuote, openIdx := parity.proseOuterQuoteBefore(s, matchStart)
	openOuterDouble := openQuote == '"'
	openOuterSingle := openQuote == '\''
	allowProseClose := openOuterDouble || openOuterSingle
	trimmedFirstEnd := trimOuterQuoteEnd(s, matchStart, openIdx, valStart, firstTokenEnd, openOuterDouble, openOuterSingle, allowProseClose, parity)
	if !shouldConsumeNaturalLanguageRemainder(s, valStart, trimmedFirstEnd, label) {
		return trimmedFirstEnd
	}
	lineEnd := len(s)
	if idx := strings.IndexAny(rest, "\r\n"); idx >= 0 {
		lineEnd = valStart + idx
	}
	end := trimOuterQuoteEnd(s, matchStart, openIdx, valStart, lineEnd, openOuterDouble, openOuterSingle, allowProseClose, parity)
	for end > valStart && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	if end < trimmedFirstEnd {
		return trimmedFirstEnd
	}
	return end
}

func isAdjacentNaturalLanguageContinuation(s string, matchStart, valStart, afterPos int, parity *lineQuoteParity) bool {
	return hasAdjacentShellWordSuffix(s, matchStart, afterPos, parity) || startsAdjacentShellQuotedSegment(s, valStart, afterPos, parity)
}

func trimOuterQuoteEnd(s string, matchStart, openIdx, valStart, limit int, openOuterDouble, openOuterSingle, allowProseClose bool, parity *lineQuoteParity) int {
	hasOuterQuote := openOuterDouble || openOuterSingle
	outerScopeOddBackticks := false
	outerScopeChecked := false
	for i := valStart; i < limit; i++ {
		c := s[i]
		if c == '\\' && i+1 < limit {
			i++
			continue
		}
		if c == '`' {
			if hasOuterQuote {
				if !outerScopeChecked {
					start := min(openIdx+1, matchStart)
					outerScopeOddBackticks = strings.Count(s[start:matchStart], "`")%2 == 1
					outerScopeChecked = true
				}
				if outerScopeOddBackticks {
					return i
				}
			} else if isEnclosedInInlineCode(s, matchStart, i, parity) {
				return i
			}
		}
		if c == '"' && openOuterDouble && (looksLikeOuterClosingDelimiter(s[i+1:]) || (allowProseClose && looksLikeProseClosingQuote(s[i+1:]))) {
			return i
		}
		if c == '\'' && openOuterSingle && (looksLikeOuterClosingDelimiter(s[i+1:]) || (allowProseClose && looksLikeProseClosingQuote(s[i+1:]))) {
			return i
		}
	}
	return limit
}

func shouldConsumeNaturalLanguageRemainder(s string, valStart, firstTokenEnd int, label string) bool {
	if strings.HasPrefix(label, "token") {
		return false
	}
	if firstTokenEnd >= len(s) || (s[firstTokenEnd] != ' ' && s[firstTokenEnd] != '\t') {
		return false
	}
	first := s[valStart:firstTokenEnd]
	if first == redactedValue || strings.HasPrefix(first, redactedValue) || hasSentenceTerminator(first) {
		return false
	}
	wsEnd := firstTokenEnd
	for wsEnd < len(s) && (s[wsEnd] == ' ' || s[wsEnd] == '\t') {
		wsEnd++
	}
	return wsEnd < len(s) && s[wsEnd] != '\r' && s[wsEnd] != '\n'
}

func hasSentenceTerminator(token string) bool {
	last := token[len(token)-1]
	return last == '.' || last == ',' || last == ';' || last == '!' || last == '?' || last == ')' || last == ']' || last == '}'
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
		if hasOpenTemplateOrQuote(s, matchStart, valStart, head, &parity) {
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
	if !hasSpaceBefore && hasSpaceAfter && isCompactArrowFunctionParam(s, matchStart, keyPart) {
		return valStart, true
	}
	if !hasSpaceAfter && valStart < len(s) && !isOpenWordWhitespace(s[valStart]) {
		return matchStart + len(beforeArrow) + 1, false
	}
	return valStart, false
}

func isCompactArrowFunctionParam(s string, matchStart int, keyPart string) bool {
	if strings.ContainsAny(keyPart, ".-") || keyPart == strings.ToUpper(keyPart) {
		return false
	}
	i := matchStart - 1
	for i >= 0 && (s[i] == ' ' || s[i] == '\t') {
		i--
	}
	if i < 0 {
		return false
	}
	switch s[i] {
	case '=', '(', ',', '[', ':', '?', '&', '|', ';', '{':
		return true
	default:
		return false
	}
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

func hasOpenTemplateOrQuote(s string, matchStart, valStart int, head string, parity *lineQuoteParity) bool {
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
		_, closed := scanBacktickTemplateWithParity(s, valStart, isGoRawBacktickHead(head), parity)
		return !closed
	case '"', '\'':
		return !hasClosingQuote(s, valStart, rest[0], isShellAssignmentContext(s, matchStart, head), allowWindowsPathLiteralClose(s, matchStart, head), parity)
	default:
		return false
	}
}

func hasClosingQuote(s string, valStart int, quote byte, shellCtx, allowWinPath bool, parity *lineQuoteParity) bool {
	rest := s[valStart:]
	if quote == '\'' && shellCtx {
		return strings.IndexByte(rest[1:], '\'') >= 0
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] != quote {
			continue
		}
		if countPrecedingBackslashes(rest, i)%2 == 0 {
			return true
		}
		if i < len(rest)-1 {
			if quote == '"' && isLiteralDoubleQuoteClose(s, valStart, i, shellCtx, allowWinPath, parity) {
				return true
			}
			if quote == '\'' && isLiteralQuoteClose(s, valStart, i, quote, shellCtx, allowWinPath, parity) {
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
	shellCtx := isShellAssignmentContext(s, matchStart, head)
	if strings.HasPrefix(rest, `\"`) || strings.HasPrefix(rest, `\'`) {
		end, closed := scanEscapedQuotedValue(rest)
		if closed {
			return extendNonShellConcat(s, valStart, end, head, shellCtx, parity)
		}
		return end
	}
	switch rest[0] {
	case '`':
		end, closed := scanBacktickTemplateWithParity(s, valStart, isGoRawBacktickHead(head), parity)
		if end > 0 && closed {
			if end < len(rest) && (shellCtx && (hasAdjacentShellWordSuffix(s, matchStart, valStart+end, parity) || startsAdjacentShellQuotedSegment(s, valStart, valStart+end, parity)) || (!shellCtx && isUnquotedBacktickSuffixStart(rest[end]))) {
				return end + scanUnquotedAssignmentValue(s, matchStart, valStart, valStart+end, parity)
			}
			return extendNonShellConcat(s, valStart, end, head, shellCtx, parity)
		}
		return scanUnterminatedBacktickValue(s, valStart)
	case '"', '\'':
		end := scanQuotedAssignmentValue(s, valStart, shellCtx, allowWindowsPathLiteralClose(s, matchStart, head), parity)
		if shellCtx && end > 0 && end < len(rest) && (hasAdjacentShellWordSuffix(s, matchStart, valStart+end, parity) || startsAdjacentShellQuotedSegment(s, valStart, valStart+end, parity)) {
			return end + scanUnquotedAssignmentValue(s, matchStart, valStart, valStart+end, parity)
		}
		return extendNonShellConcat(s, valStart, end, head, shellCtx, parity)
	default:
		return scanUnquotedAssignmentValue(s, matchStart, valStart, valStart, parity)
	}
}

func extendNonShellConcat(s string, valStart, end int, head string, shellCtx bool, parity *lineQuoteParity) int {
	if shellCtx || end <= 0 || valStart+end >= len(s) {
		return end
	}
	if concatEnd := extendConcatenatedQuotedLiterals(s, valStart, end, head, parity); concatEnd > end {
		return concatEnd
	}
	return end
}

func isGoRawBacktickHead(head string) bool {
	return strings.Contains(head, ":=")
}

func extendConcatenatedQuotedLiterals(s string, valStart, end int, head string, parity *lineQuoteParity) int {
	rest := s[valStart:]
	goRaw := isGoRawBacktickHead(head)
	cur := end
	for cur < len(rest) {
		i, ok := skipConcatTrivia(rest, cur)
		if !ok || i >= len(rest) || rest[i] != '+' || (i+1 < len(rest) && (rest[i+1] == '+' || rest[i+1] == '=')) {
			break
		}
		i, ok = skipConcatTrivia(rest, i+1)
		if !ok || i >= len(rest) {
			break
		}
		if strings.HasPrefix(rest[i:], `\"`) || strings.HasPrefix(rest[i:], `\'`) {
			nextLen, closed := scanEscapedQuotedValue(rest[i:])
			if nextLen == 0 {
				return cur
			}
			cur = i + nextLen
			if !closed {
				return cur
			}
			continue
		}
		switch rest[i] {
		case '"', '\'':
			nextLen := scanQuotedAssignmentValue(s, valStart+i, false, false, parity)
			if nextLen == 0 {
				return cur
			}
			cur = i + nextLen
		case '`':
			nextLen, closed := scanBacktickTemplateWithParity(s, valStart+i, goRaw, parity)
			if nextLen > 0 && closed {
				cur = i + nextLen
			} else {
				return len(rest)
			}
		default:
			return cur
		}
	}
	return cur
}

func skipConcatTrivia(s string, i int) (int, bool) {
	for i < len(s) {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				i += 2
				for i < len(s) && s[i] != '\n' && s[i] != '\r' {
					i++
				}
				continue
			}
			if s[i+1] == '*' {
				endIdx := strings.Index(s[i+2:], "*/")
				if endIdx < 0 {
					return i, false
				}
				i += 2 + endIdx + 2
				continue
			}
		}
		break
	}
	return i, true
}

func isShellAssignmentContext(s string, matchStart int, head string) bool {
	if !isShellAssignmentHead(head) {
		return false
	}
	if matchStart == 0 {
		return true
	}
	prev := s[matchStart-1]
	if prev != ' ' && prev != '\t' && prev != '\r' && prev != '\n' && prev != '\f' && prev != ';' && prev != '&' && prev != '|' {
		return false
	}
	return !precededByNonShellDeclKeyword(s, matchStart)
}

func allowWindowsPathLiteralClose(s string, matchStart int, head string) bool {
	if strings.HasPrefix(head, "--") {
		if matchStart == 0 {
			return true
		}
		prev := s[matchStart-1]
		return prev == ' ' || prev == '\t' || prev == '\r' || prev == '\n' || prev == '\f' || prev == ';' || prev == '&' || prev == '|'
	}
	if matchStart > 0 && s[matchStart-1] == '$' {
		if matchStart == 1 {
			return true
		}
		prev := s[matchStart-2]
		if prev == '.' || isJSIdentChar(prev) {
			return false
		}
		return !precededByNonShellDeclKeyword(s, matchStart-1)
	}
	return false
}

func precededByNonShellDeclKeyword(s string, matchStart int) bool {
	i := matchStart
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	if i == 0 {
		return false
	}
	end := i
	for i > 0 && isJSIdentChar(s[i-1]) {
		i--
	}
	if i == end {
		return false
	}
	if i > 0 && s[i-1] == '.' {
		return false
	}
	switch s[i:end] {
	case "const", "let", "var", "val", "final", "static", "public", "private", "protected", "mut":
		return true
	default:
		return false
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

func scanUnterminatedBacktickValue(s string, valStart int) int {
	return len(s) - valStart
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
	c := after[0]
	if c == '`' {
		if isEnclosedInInlineCode(s, matchStart, afterPos, parity) {
			return false
		}
		return parity.hasBacktickAfter(s, afterPos)
	}
	if isAdjacentShellWordChar(c) {
		return true
	}
	if c != ',' && c != ']' && c != '}' {
		return false
	}
	if hasAssignmentAheadInWord(after[1:]) {
		return false
	}
	for i := 1; i < len(after); i++ {
		ch := after[i]
		if ch == ',' || ch == ']' || ch == '}' {
			continue
		}
		if ch == '`' {
			if isEnclosedInInlineCode(s, matchStart, afterPos+i, parity) {
				return false
			}
			return parity.hasBacktickAfter(s, afterPos+i)
		}
		return isAdjacentShellWordChar(ch)
	}
	return false
}

func hasAssignmentAheadInWord(after string) bool {
	if len(after) == 0 || after[0] == ' ' || after[0] == '\t' || after[0] == '\r' || after[0] == '\n' || after[0] == ';' {
		return false
	}
	wordEnd := 0
	for wordEnd < len(after) {
		c := after[wordEnd]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' {
			break
		}
		wordEnd++
	}
	limit := wordEnd
	for limit < len(after) && (after[limit] == ' ' || after[limit] == '\t') {
		limit++
	}
	if limit < len(after) {
		switch after[limit] {
		case '=', ':':
			limit++
			if limit < len(after) && (after[limit] == '=' || after[limit] == '>') {
				limit++
			}
		}
	}
	loc := sensitiveAssignmentHeadRe.FindStringIndex(after[:limit])
	return loc != nil && loc[0] < wordEnd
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

const (
	jsParenNormal uint8 = iota
	jsParenControl
	jsParenFor
	jsParenFuncExpr
)

const (
	jsBraceBlock uint8 = iota
	jsBraceObject
	jsBraceExprBody
)

const (
	jsForHeaderStart uint8 = iota
	jsForHeaderAfterDecl
	jsForHeaderAfterAwait
	jsForHeaderAfterAwaitUsing
	jsForHeaderAfterUsing
	jsForHeaderAfterLHS
	jsForHeaderRHS
)

type forHeaderFrame struct {
	state        uint8
	bracketDepth int
	braceDepth   int
	sawLineTerm  bool
}

type caseExprFrame struct {
	braceDepth   int
	parenDepth   int
	ternaryDepth int
}

type pendingClassExprFrame struct {
	parenDepth int
	braceDepth int
}

type templateScanFrame struct {
	expr                  bool
	braceDepth            int
	canRegex              bool
	parenStack            []uint8
	braceStack            []uint8
	prevIdent             string
	prevToken             byte
	prevArrow             bool
	forAwait              bool
	dotCount              int
	afterPropDot          bool
	isPropIdent           bool
	pendingIncDec         byte
	incDecWasPostfix      bool
	sawLineTerm           bool
	lineStart             bool
	forHeader             forHeaderFrame
	forHeaderStack        []forHeaderFrame
	caseExprStack         []caseExprFrame
	atStmtStart           bool
	identAtStmtStart      bool
	asyncAtStmtStart      bool
	prevLabelColon        bool
	pendingFuncExpr       bool
	nextBraceExprBody     bool
	pendingClassExprStack []pendingClassExprFrame
	inIdent               bool
	afterBreak            bool
	afterReturn           bool
	labelBreak            bool
}

func scanBacktickTemplate(rest string, literalBackslash bool) (int, bool) {
	return scanBacktickTemplateWithParity(rest, 0, literalBackslash, nil)
}

func scanBacktickTemplateWithParity(s string, valStart int, literalBackslash bool, parity *lineQuoteParity) (int, bool) {
	rest := s[valStart:]
	if literalBackslash {
		if idx := strings.IndexByte(rest[1:], '`'); idx >= 0 {
			return idx + 2, true
		}
		return 0, false
	}
	var scanner backtickTemplateScanner
	scanner.init(false)
	scanner.allowLiteralQuoteClose = true
	scanner.fullInput = s
	scanner.fullOffset = valStart
	scanner.parity = parity
	end, closed := scanner.feed(rest)
	if !closed {
		return 0, false
	}
	return end, !scanner.hasUnclosedExprToken()
}

type backtickTemplateScanner struct {
	literalBackslash       bool
	allowLiteralQuoteClose bool
	fullInput              string
	fullOffset             int
	parity                 *lineQuoteParity
	started                bool
	seenExpr               bool
	unsupportedExpr        bool
	stack                  []templateScanFrame
	backslashes            int
	pendingDollar          bool
	quote                  byte
	quoteEscape            bool
	inLineComment          bool
	inBlockComment         bool
	pendingSlash           bool
	pendingBlockEnd        bool
	htmlOpenStage          uint8
	htmlCloseStage         uint8
	inRegex                bool
	regexClass             bool
	regexEscape            bool
	utf8Buf                [utf8.UTFMax]byte
	utf8Len                int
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
	lastInterp := -1
	lastInterpChecked := false
	for ; i < len(chunk); i++ {
		if s.unsupportedExpr {
			return len(chunk), false
		}
		c := chunk[i]
		top := &s.stack[len(s.stack)-1]
		if !top.expr {
			if s.pendingDollar {
				s.pendingDollar = false
				if c == '{' {
					s.seenExpr = true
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
				if s.allowLiteralQuoteClose && !s.seenExpr && looksLikeWindowsPathBeforeQuote(chunk[:i]) {
					hasInterpAfter := false
					if s.parity != nil {
						hasInterpAfter = s.parity.hasTemplateInterpAfter(s.fullInput, s.fullOffset+i)
					} else {
						if !lastInterpChecked {
							lastInterp = strings.LastIndex(chunk, "${")
							lastInterpChecked = true
						}
						hasInterpAfter = lastInterp > i
					}
					if !hasInterpAfter && isLiteralQuoteClose(chunk, 0, i, '`', false, true, nil) {
						return i + 1, true
					}
				}
			} else if evenBS {
				s.stack = s.stack[:len(s.stack)-1]
				if len(s.stack) > 0 && s.stack[len(s.stack)-1].expr {
					parent := &s.stack[len(s.stack)-1]
					parent.resetExprTail(false)
					parent.atStmtStart = false
				}
			}
			continue
		}
		s.stepExprByte(c, top)
	}
	return len(chunk), false
}

func (s *backtickTemplateScanner) stepExprByte(c byte, top *templateScanFrame) {
	if s.utf8Len > 0 || c >= utf8.RuneSelf {
		s.stepExprUTF8Byte(c, top)
		return
	}
	if s.stepExprCommentOrLiteral(c, top) {
		return
	}
	if s.stepPendingHTMLComment(c, top) {
		return
	}
	if s.pendingSlash {
		s.pendingSlash = false
		if s.stepPendingSlash(c, top) {
			return
		}
	}
	if c == '\\' {
		s.unsupportedExpr = true
		return
	}
	if isJSIdentChar(c) {
		top.lineStart = false
		if !top.inIdent {
			top.isPropIdent = top.afterPropDot
			top.afterPropDot = false
			top.pendingIncDec = 0
			top.sawLineTerm = false
			top.nextBraceExprBody = false
			top.identAtStmtStart = !top.isPropIdent && top.atStmtStart
			top.atStmtStart = false
			top.prevLabelColon = false
			top.prevToken = 0
			top.prevArrow = false
			top.dotCount = 0
			top.inIdent = true
			if top.isPropIdent {
				top.forAwait = false
				top.asyncAtStmtStart = false
				top.pendingFuncExpr = false
				top.labelBreak = false
				top.afterBreak = false
				top.afterReturn = false
				top.prevIdent = ""
				top.canRegex = false
				return
			}
			top.forAwait = top.prevIdent == jsKeywordFor
			top.labelBreak = top.afterBreak
			top.afterBreak = false
			top.afterReturn = false
			top.prevIdent = string(c)
		} else if !top.isPropIdent && len(top.prevIdent) < 16 {
			top.prevIdent += string(c)
		}
		if !top.isPropIdent {
			top.canRegex = isJSRegexPrefixKeyword(top.prevIdent, top.inForHeaderTop() && (top.forHeader.state == jsForHeaderAfterLHS || top.forHeader.state == jsForHeaderAfterUsing))
		}
		return
	}
	s.finishExprIdent(top)
	if isJSWhitespace(c) {
		top.dotCount = 0
		top.pendingIncDec = 0
		if c == '\r' || c == '\n' {
			top.noteLineTerm()
		}
		return
	}
	s.stepExprToken(c, top)
}

func (s *backtickTemplateScanner) finishExprIdent(top *templateScanFrame) {
	if !top.inIdent {
		return
	}
	top.inIdent = false
	if top.isPropIdent {
		top.isPropIdent = false
		top.prevIdent = ""
		top.forAwait = false
		top.asyncAtStmtStart = false
		top.pendingFuncExpr = false
		top.afterBreak = false
		top.afterReturn = false
		top.identAtStmtStart = false
		return
	}
	if top.inForHeaderTop() {
		s.stepForHeaderIdent(top)
	}
	top.forAwait = top.forAwait && top.prevIdent == jsKeywordAwait
	top.afterBreak = top.prevIdent == jsKeywordBreak || top.prevIdent == jsKeywordContinue
	top.afterReturn = top.prevIdent == jsKeywordReturn || top.prevIdent == jsKeywordYield
	isDecl := top.identAtStmtStart || top.asyncAtStmtStart
	top.asyncAtStmtStart = top.prevIdent == jsKeywordAsync && top.identAtStmtStart
	switch top.prevIdent {
	case jsKeywordFunction:
		top.pendingFuncExpr = !isDecl
	case jsKeywordClass:
		top.pendingFuncExpr = false
		if !isDecl {
			top.pendingClassExprStack = append(top.pendingClassExprStack, pendingClassExprFrame{
				parenDepth: len(top.parenStack),
				braceDepth: top.braceDepth,
			})
		}
	case jsKeywordElse, jsKeywordDo:
		top.pendingFuncExpr = false
		if top.inBlock() {
			top.atStmtStart = true
		}
	case jsKeywordCase:
		top.pendingFuncExpr = false
		if top.inBlock() {
			top.caseExprStack = append(top.caseExprStack, caseExprFrame{
				braceDepth: top.braceDepth,
				parenDepth: len(top.parenStack),
			})
		}
	}
}

func (s *backtickTemplateScanner) stepForHeaderIdent(top *templateScanFrame) {
	switch top.forHeader.state {
	case jsForHeaderStart:
		switch top.prevIdent {
		case jsKeywordAwait:
			top.forHeader.state = jsForHeaderAfterAwait
		case jsKeywordUsing:
			top.forHeader.state = jsForHeaderAfterUsing
		case "var", "let", "const":
			top.forHeader.state = jsForHeaderAfterDecl
		default:
			top.forHeader.state = jsForHeaderAfterLHS
		}
	case jsForHeaderAfterDecl:
		if top.prevIdent == jsKeywordIn || top.prevIdent == jsKeywordInstanceof {
			top.forHeader.state = jsForHeaderRHS
		} else {
			top.forHeader.state = jsForHeaderAfterLHS
		}
	case jsForHeaderAfterAwait:
		switch top.prevIdent {
		case jsKeywordUsing:
			if top.forHeader.sawLineTerm {
				top.forHeader.state = jsForHeaderRHS
			} else {
				top.forHeader.state = jsForHeaderAfterAwaitUsing
			}
		case jsKeywordOf:
			s.unsupportedExpr = true
		default:
			top.forHeader.state = jsForHeaderRHS
		}
	case jsForHeaderAfterAwaitUsing:
		if top.prevIdent == jsKeywordInstanceof || top.prevIdent == jsKeywordIn || top.forHeader.sawLineTerm {
			top.forHeader.state = jsForHeaderRHS
		} else {
			top.forHeader.state = jsForHeaderAfterLHS
		}
	case jsForHeaderAfterUsing:
		if top.prevIdent == jsKeywordOf || top.prevIdent == jsKeywordIn || top.prevIdent == jsKeywordInstanceof || top.forHeader.sawLineTerm {
			top.forHeader.state = jsForHeaderRHS
		} else {
			top.forHeader.state = jsForHeaderAfterLHS
		}
	case jsForHeaderAfterLHS:
		top.forHeader.state = jsForHeaderRHS
	}
	top.forHeader.sawLineTerm = false
}

func (s *backtickTemplateScanner) stepExprUTF8Byte(c byte, top *templateScanFrame) {
	if s.utf8Len == 0 {
		s.utf8Buf[0] = c
		s.utf8Len = 1
		if utf8.FullRune(s.utf8Buf[:s.utf8Len]) {
			r, _ := utf8.DecodeRune(s.utf8Buf[:s.utf8Len])
			s.utf8Len = 0
			s.stepExprRune(r, top)
		}
		return
	}
	if c&0xc0 != 0x80 {
		s.utf8Len = 0
		s.stepExprRune(utf8.RuneError, top)
		s.stepExprByte(c, top)
		return
	}
	s.utf8Buf[s.utf8Len] = c
	s.utf8Len++
	if utf8.FullRune(s.utf8Buf[:s.utf8Len]) || s.utf8Len == utf8.UTFMax {
		r, _ := utf8.DecodeRune(s.utf8Buf[:s.utf8Len])
		s.utf8Len = 0
		s.stepExprRune(r, top)
	}
}

func (f *templateScanFrame) noteLineTerm() {
	f.sawLineTerm = true
	f.lineStart = true
	if f.inForHeaderTop() {
		f.forHeader.sawLineTerm = true
	}
	if f.afterBreak || f.labelBreak || f.afterReturn {
		f.canRegex = true
		f.afterBreak = false
		f.afterReturn = false
		f.labelBreak = false
		f.atStmtStart = f.inBlock()
	} else if !f.canRegex && f.inBlock() && !f.inForHeader() && !f.inCaseExprTop() {
		f.atStmtStart = true
	}
}

func (s *backtickTemplateScanner) stepPendingHTMLComment(c byte, top *templateScanFrame) bool {
	if s.htmlOpenStage > 0 {
		stage := s.htmlOpenStage
		s.htmlOpenStage = 0
		if stage == 1 && c == '!' {
			s.htmlOpenStage = 2
			return true
		}
		if stage == 2 && c == '-' {
			s.htmlOpenStage = 3
			return true
		}
		if stage == 3 && c == '-' {
			s.inLineComment = true
			return true
		}
		s.replayHTMLOpenPrefix(stage, top)
		if c == '<' {
			s.htmlOpenStage = 1
			return true
		}
	}
	if s.htmlCloseStage > 0 {
		stage := s.htmlCloseStage
		s.htmlCloseStage = 0
		if stage == 1 && c == '-' {
			s.htmlCloseStage = 2
			return true
		}
		if stage == 2 && c == '>' {
			s.inLineComment = true
			return true
		}
		s.replayHTMLClosePrefix(stage, top)
		if c == '<' {
			s.htmlOpenStage = 1
			return true
		}
	}
	return false
}

func (s *backtickTemplateScanner) flushPendingHTMLComment(top *templateScanFrame) {
	if s.htmlOpenStage > 0 {
		stage := s.htmlOpenStage
		s.htmlOpenStage = 0
		s.replayHTMLOpenPrefix(stage, top)
	}
	if s.htmlCloseStage > 0 {
		stage := s.htmlCloseStage
		s.htmlCloseStage = 0
		s.replayHTMLClosePrefix(stage, top)
	}
}

func (s *backtickTemplateScanner) replayHTMLOpenPrefix(stage uint8, top *templateScanFrame) {
	s.stepExprNonHTMLToken('<', top)
	if stage >= 2 {
		s.stepExprNonHTMLToken('!', top)
	}
	if stage >= 3 {
		s.stepExprNonHTMLToken('-', top)
	}
}

func (s *backtickTemplateScanner) replayHTMLClosePrefix(stage uint8, top *templateScanFrame) {
	s.stepExprNonHTMLToken('-', top)
	if stage >= 2 {
		s.stepExprNonHTMLToken('-', top)
	}
}

func (s *backtickTemplateScanner) stepExprRune(r rune, top *templateScanFrame) {
	isLineTerm := r == '\u2028' || r == '\u2029'
	if s.inLineComment {
		if isLineTerm {
			s.inLineComment = false
			top.noteLineTerm()
		}
		return
	}
	if s.inBlockComment {
		s.pendingBlockEnd = false
		if isLineTerm {
			top.noteLineTerm()
		}
		return
	}
	if s.inRegex {
		if isLineTerm {
			s.inRegex = false
			s.regexClass = false
			s.regexEscape = false
		} else {
			s.regexEscape = false
		}
		return
	}
	if s.quote != 0 {
		s.quoteEscape = false
		return
	}
	s.flushPendingHTMLComment(top)
	if s.pendingSlash {
		s.pendingSlash = false
		top.afterPropDot = false
		top.identAtStmtStart = false
		top.prevLabelColon = false
		if top.atStmtStart && !top.canRegex && !isLineTerm {
			s.unsupportedExpr = true
			return
		}
		if (top.prevIdent == jsKeywordAwait || top.prevIdent == jsKeywordYield) && !isLineTerm {
			s.unsupportedExpr = true
			return
		}
		top.atStmtStart = false
		if top.canRegex && !isLineTerm {
			s.inRegex = true
			top.resetExprTail(false)
			top.inIdent = false
			return
		}
		top.resetExprTail(true)
		top.prevToken = '/'
		top.inIdent = false
	}
	if isJSUnicodeWhitespace(r) {
		s.finishExprIdent(top)
		top.dotCount = 0
		top.pendingIncDec = 0
		if isLineTerm {
			top.noteLineTerm()
		}
		return
	}
	if isJSUnicodeIdentPart(r) {
		top.lineStart = false
		s.stepExprUnicodeIdent(r, top)
		return
	}
	s.finishExprIdent(top)
	top.lineStart = false
	top.resetExprTail(false)
	top.atStmtStart = false
}

func (s *backtickTemplateScanner) stepExprUnicodeIdent(r rune, top *templateScanFrame) {
	if !top.inIdent {
		top.isPropIdent = top.afterPropDot
		top.afterPropDot = false
		top.pendingIncDec = 0
		top.sawLineTerm = false
		top.identAtStmtStart = !top.isPropIdent && top.atStmtStart
		top.atStmtStart = false
		top.prevLabelColon = false
		top.forAwait = !top.isPropIdent && top.prevIdent == jsKeywordFor
		top.labelBreak = !top.isPropIdent && top.afterBreak
		top.afterBreak = false
		top.afterReturn = false
		top.prevIdent = string(r)
		top.prevToken = 0
		top.prevArrow = false
		top.dotCount = 0
		top.inIdent = true
	} else if !top.isPropIdent && len(top.prevIdent) < 16 {
		top.prevIdent += string(r)
	}
	if !top.isPropIdent {
		top.canRegex = false
	}
}

var jsUnicodeIdentTables = []*unicode.RangeTable{
	unicode.Letter,
	unicode.Nl,
	unicode.Mn,
	unicode.Mc,
	unicode.Nd,
	unicode.Pc,
	unicode.Other_ID_Start,
	unicode.Other_ID_Continue,
}

func isJSUnicodeIdentPart(r rune) bool {
	return r == '_' || r == '$' || r == '\u200c' || r == '\u200d' || unicode.IsOneOf(jsUnicodeIdentTables, r)
}

func isJSUnicodeWhitespace(r rune) bool {
	if r == '\u00a0' || r == '\ufeff' || r == '\u2028' || r == '\u2029' {
		return true
	}
	return unicode.Is(unicode.Zs, r)
}

func isJSWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' || c == '\v'
}

func (s *backtickTemplateScanner) stepExprCommentOrLiteral(c byte, top *templateScanFrame) bool {
	if s.inLineComment {
		if c == '\r' || c == '\n' {
			s.inLineComment = false
			top.noteLineTerm()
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
		if c == '\r' || c == '\n' {
			top.noteLineTerm()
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

func (s *backtickTemplateScanner) hasUnclosedExprToken() bool {
	return s.unsupportedExpr || s.quote != 0 || s.inBlockComment || s.inRegex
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
		top.afterBreak = false
		top.afterReturn = false
		top.labelBreak = false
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
	if top.atStmtStart && !top.canRegex && c != '\r' && c != '\n' {
		s.unsupportedExpr = true
		return true
	}
	if (top.prevIdent == jsKeywordAwait || top.prevIdent == jsKeywordYield) && c != '\r' && c != '\n' {
		s.unsupportedExpr = true
		return true
	}
	if top.canRegex && c != '\r' && c != '\n' {
		s.inRegex = true
		top.resetExprTail(false)
		top.atStmtStart = false
		top.inIdent = false
		s.stepExprRegexByte(c, top)
		return true
	}
	top.resetExprTail(true)
	top.prevToken = '/'
	top.atStmtStart = false
	top.inIdent = false
	return false
}

func (f *templateScanFrame) resetExprTail(canRegex bool) {
	f.canRegex = canRegex
	f.prevIdent = ""
	f.prevToken = 0
	f.prevArrow = false
	f.forAwait = false
	f.dotCount = 0
	f.afterPropDot = false
	f.isPropIdent = false
	f.pendingIncDec = 0
	f.sawLineTerm = false
	f.identAtStmtStart = false
	f.asyncAtStmtStart = false
	f.prevLabelColon = false
	f.pendingFuncExpr = false
	f.nextBraceExprBody = false
	f.afterBreak = false
	f.afterReturn = false
	f.labelBreak = false
}

func (f *templateScanFrame) inBlock() bool {
	return len(f.braceStack) > 0 && f.braceStack[len(f.braceStack)-1] != jsBraceObject
}

func (f *templateScanFrame) inForHeader() bool {
	return len(f.parenStack) > 0 && f.parenStack[len(f.parenStack)-1] == jsParenFor
}

func (f *templateScanFrame) inForHeaderTop() bool {
	return f.inForHeader() && f.forHeader.bracketDepth == 0 && f.braceDepth == f.forHeader.braceDepth
}

func (f *templateScanFrame) inCaseExprTop() bool {
	if len(f.caseExprStack) == 0 {
		return false
	}
	cur := f.caseExprStack[len(f.caseExprStack)-1]
	return f.braceDepth == cur.braceDepth && len(f.parenStack) == cur.parenDepth
}

func (f *templateScanFrame) afterBlockHead() bool {
	if f.prevArrow || f.prevLabelColon {
		return true
	}
	if f.prevToken == ')' || f.prevToken == ';' {
		return true
	}
	if f.inBlock() && f.atStmtStart {
		return true
	}
	switch f.prevIdent {
	case jsKeywordElse, jsKeywordDo, "try", "finally", "catch", "switch":
		return true
	default:
		return false
	}
}

func (s *backtickTemplateScanner) stepExprToken(c byte, top *templateScanFrame) {
	if c == '<' {
		s.htmlOpenStage = 1
		return
	}
	if c == '-' && top.lineStart {
		s.htmlCloseStage = 1
		return
	}
	s.stepExprNonHTMLToken(c, top)
}

func (s *backtickTemplateScanner) stepExprNonHTMLToken(c byte, top *templateScanFrame) {
	top.lineStart = false
	if c == '.' {
		if top.inForHeaderTop() {
			switch top.forHeader.state {
			case jsForHeaderAfterDecl, jsForHeaderAfterUsing, jsForHeaderAfterAwait:
				top.forHeader.state = jsForHeaderAfterLHS
			case jsForHeaderAfterAwaitUsing:
				top.forHeader.state = jsForHeaderRHS
			}
		}
		if top.inCaseExprTop() && top.prevToken == '?' {
			cur := &top.caseExprStack[len(top.caseExprStack)-1]
			if cur.ternaryDepth > 0 {
				cur.ternaryDepth--
			}
		}
		dotCount := top.dotCount + 1
		top.resetExprTail(dotCount == 3)
		top.prevToken = '.'
		top.atStmtStart = false
		if dotCount == 3 {
			top.dotCount = 0
		} else {
			top.dotCount = dotCount
			top.afterPropDot = true
		}
		return
	}
	top.dotCount = 0
	if c == '/' {
		top.pendingIncDec = 0
		if top.inForHeaderTop() && top.forHeader.state != jsForHeaderStart {
			top.forHeader.state = jsForHeaderRHS
		}
		s.pendingSlash = true
		return
	}
	if c == '#' {
		top.resetExprTail(false)
		top.prevToken = '#'
		top.atStmtStart = false
		top.afterPropDot = true
		return
	}
	top.afterPropDot = false
	if (c == '+' || c == '-') && top.pendingIncDec == c {
		wasPostfix := top.incDecWasPostfix
		top.resetExprTail(!wasPostfix)
		top.atStmtStart = false
		return
	}
	prevCanRegex := top.canRegex
	sawLineTerm := top.sawLineTerm
	top.pendingIncDec = 0
	switch c {
	case '{':
		s.stepExprOpenBrace(top)
	case '}':
		s.stepExprCloseBrace(top)
	case '(':
		s.stepExprOpenParen(top)
	case ')':
		s.stepExprCloseParen(top)
	case '`':
		if top.inForHeaderTop() {
			switch top.forHeader.state {
			case jsForHeaderAfterDecl, jsForHeaderAfterUsing, jsForHeaderAfterAwait:
				top.forHeader.state = jsForHeaderAfterLHS
			case jsForHeaderAfterAwaitUsing:
				top.forHeader.state = jsForHeaderRHS
			}
		}
		top.resetExprTail(false)
		top.prevToken = '`'
		top.atStmtStart = false
		s.stack = append(s.stack, templateScanFrame{expr: false})
	case '"', '\'':
		top.resetExprTail(false)
		top.prevToken = c
		top.atStmtStart = false
		s.quote = c
	case ':':
		s.stepExprColon(top)
	default:
		s.stepExprDefaultToken(c, prevCanRegex, sawLineTerm, top)
	}
}

func (s *backtickTemplateScanner) stepExprColon(top *templateScanFrame) {
	isCaseColon := false
	if top.inCaseExprTop() {
		cur := &top.caseExprStack[len(top.caseExprStack)-1]
		if cur.ternaryDepth == 0 {
			isCaseColon = true
			top.caseExprStack = top.caseExprStack[:len(top.caseExprStack)-1]
		} else {
			cur.ternaryDepth--
		}
	}
	isLabel := isCaseColon || (top.inBlock() && top.identAtStmtStart)
	top.resetExprTail(true)
	top.prevLabelColon = isLabel
	top.atStmtStart = isLabel
	top.prevToken = ':'
}

func (s *backtickTemplateScanner) stepExprOpenBrace(top *templateScanFrame) {
	kind := jsBraceBlock
	hasPendingClass := len(top.pendingClassExprStack) > 0 &&
		top.pendingClassExprStack[len(top.pendingClassExprStack)-1] == (pendingClassExprFrame{
			parenDepth: len(top.parenStack),
			braceDepth: top.braceDepth,
		})
	if top.nextBraceExprBody {
		kind = jsBraceExprBody
	} else if hasPendingClass && !top.prevArrow && (!top.canRegex || top.braceDepth <= 0 || top.afterBlockHead() || top.prevIdent == jsKeywordClass) {
		kind = jsBraceExprBody
		top.pendingClassExprStack = top.pendingClassExprStack[:len(top.pendingClassExprStack)-1]
	} else if top.inForHeaderTop() && (top.forHeader.state == jsForHeaderStart || top.forHeader.state == jsForHeaderAfterDecl) {
		kind = jsBraceObject
	} else if top.canRegex && top.braceDepth > 0 && !top.afterBlockHead() {
		kind = jsBraceObject
	}
	top.braceStack = append(top.braceStack, kind)
	top.braceDepth++
	top.resetExprTail(true)
	top.prevToken = '{'
	top.atStmtStart = kind != jsBraceObject
}

func (s *backtickTemplateScanner) stepExprCloseBrace(top *templateScanFrame) {
	kind := jsBraceBlock
	if n := len(top.braceStack); n > 0 {
		kind = top.braceStack[n-1]
		top.braceStack = top.braceStack[:n-1]
	}
	top.braceDepth--
	for n := len(top.pendingClassExprStack); n > 0 && (top.pendingClassExprStack[n-1].parenDepth > len(top.parenStack) || top.pendingClassExprStack[n-1].braceDepth > top.braceDepth); n = len(top.pendingClassExprStack) {
		top.pendingClassExprStack = top.pendingClassExprStack[:n-1]
	}
	for n := len(top.caseExprStack); n > 0 && top.braceDepth < top.caseExprStack[n-1].braceDepth; n = len(top.caseExprStack) {
		top.caseExprStack = top.caseExprStack[:n-1]
	}
	canRegex := kind == jsBraceBlock
	if top.inForHeaderTop() && !canRegex && (top.forHeader.state == jsForHeaderStart || top.forHeader.state == jsForHeaderAfterDecl) {
		top.forHeader.state = jsForHeaderAfterLHS
	}
	top.resetExprTail(canRegex)
	top.prevToken = '}'
	top.atStmtStart = canRegex && top.inBlock()
	if top.braceDepth == 0 {
		s.stack = s.stack[:len(s.stack)-1]
	}
}

func (s *backtickTemplateScanner) stepExprOpenParen(top *templateScanFrame) {
	kind := jsParenNormal
	switch {
	case top.pendingFuncExpr:
		kind = jsParenFuncExpr
	case top.prevIdent == jsKeywordFor || top.forAwait:
		kind = jsParenFor
		top.forHeaderStack = append(top.forHeaderStack, top.forHeader)
		top.forHeader = forHeaderFrame{state: jsForHeaderStart, braceDepth: top.braceDepth}
	case isJSControlHeaderKeyword(top.prevIdent):
		kind = jsParenControl
	}
	top.parenStack = append(top.parenStack, kind)
	top.resetExprTail(true)
	top.prevToken = '('
	top.atStmtStart = false
}

func (s *backtickTemplateScanner) stepExprCloseParen(top *templateScanFrame) {
	kind := jsParenNormal
	if n := len(top.parenStack); n > 0 {
		kind = top.parenStack[n-1]
		top.parenStack = top.parenStack[:n-1]
	}
	if kind == jsParenFor {
		if n := len(top.forHeaderStack); n > 0 {
			top.forHeader = top.forHeaderStack[n-1]
			top.forHeaderStack = top.forHeaderStack[:n-1]
		} else {
			top.forHeader = forHeaderFrame{}
		}
	}
	for n := len(top.pendingClassExprStack); n > 0 && (top.pendingClassExprStack[n-1].parenDepth > len(top.parenStack) || top.pendingClassExprStack[n-1].braceDepth > top.braceDepth); n = len(top.pendingClassExprStack) {
		top.pendingClassExprStack = top.pendingClassExprStack[:n-1]
	}
	isCtrl := kind == jsParenControl || kind == jsParenFor
	if top.inForHeaderTop() && !isCtrl {
		switch top.forHeader.state {
		case jsForHeaderStart, jsForHeaderAfterDecl, jsForHeaderAfterUsing, jsForHeaderAfterAwait:
			top.forHeader.state = jsForHeaderAfterLHS
		case jsForHeaderAfterAwaitUsing:
			top.forHeader.state = jsForHeaderRHS
		}
	}
	top.resetExprTail(isCtrl)
	top.prevToken = ')'
	top.nextBraceExprBody = kind == jsParenFuncExpr
	top.atStmtStart = isCtrl && top.inBlock()
}

func (s *backtickTemplateScanner) stepExprDefaultToken(c byte, prevCanRegex, sawLineTerm bool, top *templateScanFrame) {
	keepFuncExpr := c == '*' && top.pendingFuncExpr
	prevArrow := c == '>' && top.prevToken == '='
	if c == ';' {
		if top.inForHeaderTop() {
			top.forHeader.state = jsForHeaderRHS
		}
		for n := len(top.pendingClassExprStack); n > 0 && top.pendingClassExprStack[n-1] == (pendingClassExprFrame{
			parenDepth: len(top.parenStack),
			braceDepth: top.braceDepth,
		}); n = len(top.pendingClassExprStack) {
			top.pendingClassExprStack = top.pendingClassExprStack[:n-1]
		}
	}
	if top.inForHeader() && top.braceDepth == top.forHeader.braceDepth {
		top.stepForHeaderDefaultToken(c)
	}
	if top.inCaseExprTop() && c == '?' {
		cur := &top.caseExprStack[len(top.caseExprStack)-1]
		if top.prevToken == '?' {
			if cur.ternaryDepth > 0 {
				cur.ternaryDepth--
			}
		} else {
			cur.ternaryDepth++
		}
	}
	top.resetExprTail(isJSRegexPrefixPunct(c))
	if c == '+' || c == '-' {
		top.pendingIncDec = c
		top.incDecWasPostfix = !prevCanRegex && !sawLineTerm
	}
	top.pendingFuncExpr = keepFuncExpr
	top.prevArrow = prevArrow
	top.prevToken = c
	top.atStmtStart = c == ';' && top.inBlock()
}

func (f *templateScanFrame) stepForHeaderDefaultToken(c byte) {
	switch c {
	case '[':
		if f.forHeader.bracketDepth == 0 {
			switch f.forHeader.state {
			case jsForHeaderAfterUsing, jsForHeaderAfterAwait:
				f.forHeader.state = jsForHeaderAfterLHS
			case jsForHeaderAfterAwaitUsing:
				f.forHeader.state = jsForHeaderRHS
			}
		}
		f.forHeader.bracketDepth++
	case ']':
		if f.forHeader.bracketDepth > 0 {
			f.forHeader.bracketDepth--
		}
		if f.forHeader.bracketDepth == 0 && (f.forHeader.state == jsForHeaderStart || f.forHeader.state == jsForHeaderAfterDecl) {
			f.forHeader.state = jsForHeaderAfterLHS
		}
	default:
		if f.forHeader.bracketDepth == 0 && c != '.' && f.forHeader.state != jsForHeaderStart {
			f.forHeader.state = jsForHeaderRHS
		}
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
	jsKeywordAwait      = "await"
	jsKeywordAsync      = "async"
	jsKeywordFor        = "for"
	jsKeywordBreak      = "break"
	jsKeywordContinue   = "continue"
	jsKeywordReturn     = "return"
	jsKeywordYield      = "yield"
	jsKeywordUsing      = "using"
	jsKeywordOf         = "of"
	jsKeywordIn         = "in"
	jsKeywordInstanceof = "instanceof"
	jsKeywordElse       = "else"
	jsKeywordDo         = "do"
	jsKeywordFunction   = "function"
	jsKeywordClass      = "class"
	jsKeywordCase       = "case"
)

func isJSRegexPrefixKeyword(ident string, inForHeader bool) bool {
	switch ident {
	case jsKeywordReturn, jsKeywordCase, "throw", jsKeywordIn, jsKeywordInstanceof, "typeof", "void", "delete", "new", jsKeywordYield, "extends", jsKeywordAwait, jsKeywordElse, jsKeywordDo, "debugger":
		return true
	case jsKeywordOf:
		return inForHeader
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

func countPrecedingBackslashes(s string, idx int) int {
	bs := 0
	for j := idx - 1; j >= 1 && s[j] == '\\'; j-- {
		bs++
	}
	return bs
}

func scanQuotedAssignmentValue(s string, valStart int, shellCtx, allowWinPath bool, parity *lineQuoteParity) int {
	rest := s[valStart:]
	quote := rest[0]
	if quote == '\'' {
		if shellCtx {
			if idx := strings.IndexByte(rest[1:], '\''); idx >= 0 {
				return idx + 2
			}
			return len(rest)
		}
		return scanLiteralQuotedValue(s, valStart, '\'', false, allowWinPath, parity)
	}
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralDoubleQuoteClose(s, valStart, i, shellCtx, allowWinPath, parity) {
			return i + 1
		}
	}
	return len(rest)
}

func scanLiteralQuotedValue(s string, valStart int, quote byte, shellCtx, allowWinPath bool, parity *lineQuoteParity) int {
	rest := s[valStart:]
	for i := 1; i < len(rest); i++ {
		if rest[i] == quote && isLiteralQuoteClose(s, valStart, i, quote, shellCtx, allowWinPath, parity) {
			return i + 1
		}
	}
	return len(rest)
}

func isLiteralDoubleQuoteClose(s string, valStart, idx int, shellCtx, allowWinPath bool, parity *lineQuoteParity) bool {
	return isLiteralQuoteClose(s, valStart, idx, '"', shellCtx, allowWinPath, parity)
}

func isLiteralQuoteClose(s string, valStart, idx int, quote byte, shellCtx, allowWinPath bool, parity *lineQuoteParity) bool {
	rest := s[valStart:]
	if idx == len(rest)-1 {
		return true
	}
	if countPrecedingBackslashes(rest, idx)%2 == 0 {
		return true
	}
	if !allowWinPath {
		return false
	}
	windowsPath := looksLikeWindowsPathBeforeQuote(rest[:idx])
	if !windowsPath {
		return false
	}
	if shellCtx && quote == '"' && !looksLikeWindowsPathClose(s, valStart, idx) {
		return false
	}
	afterOffset := valStart + idx + 1
	after := s[afterOffset:]
	if after[0] == ';' || after[0] == ',' || after[0] == '\r' || after[0] == '\n' {
		return nextQuoteBelongsToLaterAssignment(s, afterOffset+1, quote, shellCtx, windowsPath, parity)
	}
	if after[0] == '&' || after[0] == '|' {
		trimmed := strings.TrimLeft(after, "&|")
		return nextQuoteBelongsToLaterAssignment(s, afterOffset+len(after)-len(trimmed), quote, shellCtx, windowsPath, parity)
	}
	if after[0] != ' ' && after[0] != '\t' {
		return false
	}
	trimmed := strings.TrimLeft(after, " \t")
	trimmedOffset := afterOffset + len(after) - len(trimmed)
	if strings.HasPrefix(trimmed, "&&") || strings.HasPrefix(trimmed, "||") || strings.HasPrefix(trimmed, "|") || strings.HasPrefix(trimmed, "&") || strings.HasPrefix(trimmed, ";") {
		stripped := strings.TrimLeft(trimmed, "&|;")
		return nextQuoteBelongsToLaterAssignment(s, trimmedOffset+len(trimmed)-len(stripped), quote, shellCtx, windowsPath, parity)
	}
	return nextQuoteBelongsToLaterAssignment(s, trimmedOffset, quote, shellCtx, windowsPath, parity)
}

func looksLikeWindowsPathClose(s string, valStart, idx int) bool {
	rest := s[valStart:]
	if !looksLikeWindowsPathBeforeQuote(rest[:idx]) {
		return false
	}
	afterOffset := valStart + idx + 1
	if afterOffset >= len(s) {
		return true
	}
	after := s[afterOffset:]
	if after[0] != ' ' && after[0] != '\t' {
		return false
	}
	trimmed := strings.TrimLeft(after, " \t")
	if !strings.HasPrefix(trimmed, "--") {
		return false
	}
	beforeNextQuote, _, ok := strings.Cut(trimmed, `"`)
	if !ok {
		return false
	}
	locs := sensitiveAssignmentHeadRe.FindAllStringIndex(beforeNextQuote, -1)
	if len(locs) == 0 {
		return false
	}
	last := locs[len(locs)-1]
	return last[1] == len(beforeNextQuote) && !isArrowFunctionHead(beforeNextQuote, last[0], last[1])
}

func looksLikeWindowsPathBeforeQuote(quotedPrefix string) bool {
	if len(quotedPrefix) < 4 {
		return false
	}
	content := quotedPrefix[1:]
	if len(content) >= 3 && ((content[0] >= 'A' && content[0] <= 'Z') || (content[0] >= 'a' && content[0] <= 'z')) && content[1] == ':' && content[2] == '\\' {
		return true
	}
	return strings.HasPrefix(content, `\\`)
}

func nextQuoteBelongsToLaterAssignment(s string, afterStart int, quote byte, shellCtx, windowsPath bool, parity *lineQuoteParity) bool {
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
		if strings.Contains(beforeNextQuote, "${") || strings.ContainsAny(beforeNextQuote, ";\r\n") || looksLikeEmptyFollowingQuote(restAfterQuote) {
			return false
		}
		return hasBacktickOnFirstLine(restAfterQuote)
	}
	if windowsPath && quote == '"' {
		if looksLikeEmptyFollowingQuoteAfterWindowsPath(restAfterQuote) {
			return false
		}
	} else if looksLikeEmptyFollowingQuote(restAfterQuote) {
		return false
	}
	restStart := trimmedOffset + len(beforeNextQuote) + 1
	if parity != nil {
		return parity.hasOddCloseQuotesOnLine(s, restStart, quote)
	}
	return countUnescapedQuotesOnFirstLine(restAfterQuote, quote)%2 == 1
}

func looksLikeEmptyFollowingQuoteAfterWindowsPath(restAfterQuote string) bool {
	if restAfterQuote == "" {
		return true
	}
	if restAfterQuote[0] == ' ' || restAfterQuote[0] == '\t' || restAfterQuote[0] == '\r' || restAfterQuote[0] == '\n' {
		return looksLikeEmptyFollowingQuote(restAfterQuote)
	}
	switch restAfterQuote[0] {
	case ';', ',', ')', ']', '}':
		return len(restAfterQuote) == 1 || restAfterQuote[1] == ' ' || restAfterQuote[1] == '\t' || restAfterQuote[1] == '\r' || restAfterQuote[1] == '\n'
	default:
		return false
	}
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
	case ';', ',', ')', '[', ']', '}', '+', '|', '&', '?', ':', '=', '!', '#', '.', '\r', '\n':
		return true
	default:
		return false
	}
}

func hasBacktickOnFirstLine(s string) bool {
	for i := range len(s) {
		switch s[i] {
		case '\r', '\n':
			return false
		case '`':
			return true
		case '/':
			if i > 0 && i+1 < len(s) && s[i+1] == '/' && (s[i-1] == ' ' || s[i-1] == '\t' || s[i-1] == ';') {
				return false
			}
		}
	}
	return false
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

func scanUnquotedAssignmentValue(s string, matchStart, valStart, start int, parity *lineQuoteParity) int {
	rest := s[start:]
	i := 0
	for i < len(rest) {
		c := rest[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f' {
			break
		}
		if c == '"' || c == '\'' {
			if !parity.canStartAdjacentQuote(s, valStart, start+i, c) {
				break
			}
			segLen := scanQuotedAssignmentValue(s, start+i, true, true, parity)
			if segLen == 0 {
				break
			}
			i += segLen
			continue
		}
		if c == '`' {
			if isEnclosedInInlineCode(s, matchStart, start+i, parity) {
				break
			}
			if end, _ := scanBacktickTemplateWithParity(s, start+i, false, parity); end > 0 {
				i += end
				continue
			}
			if strings.Contains(rest[i:], "${") || strings.Contains(rest[i:], "\\`") {
				return len(rest)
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

type proseQuoteLineCache struct {
	ready           bool
	lineStart       int
	lineEnd         int
	cursor          int
	inQuote         byte
	openIdx         int
	inBlockComment  bool
	inBacktick      bool
	hasShellExpand  bool
	slashSemiSeen   bool
	slashSemiBefore bool
	shellMetaInOpen bool
}

type lineQuoteParity struct {
	ready                 bool
	cursor                int
	lineEnd               int
	seenDouble            int
	seenSingle            int
	doublePos             []int
	singlePos             []int
	btReady               bool
	btLineStart           int
	btLineEnd             int
	btCursor              int
	btSeen                int
	lastBacktickSet       bool
	lastBacktick          int
	lastTemplateInterpSet bool
	lastTemplateInterp    int
	closeDouble           lineCloseQuoteCache
	closeSingle           lineCloseQuoteCache
	prose                 proseQuoteLineCache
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

func (p *lineQuoteParity) hasTemplateInterpAfter(s string, pos int) bool {
	if p == nil {
		return strings.LastIndex(s, "${") > pos
	}
	if !p.lastTemplateInterpSet {
		p.lastTemplateInterp = strings.LastIndex(s, "${")
		p.lastTemplateInterpSet = true
	}
	return p.lastTemplateInterp > pos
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
				p.seenDouble++
			case '\'':
				p.seenSingle++
			}
			p.cursor++
		}
		return
	}
	lineStart := strings.LastIndexAny(s[:pos], "\r\n") + 1
	end := len(s)
	if idx := strings.IndexAny(s[pos:], "\r\n"); idx >= 0 {
		end = pos + idx
	}
	seenDouble, seenSingle := 0, 0
	for i := lineStart; i < pos; i++ {
		if s[i] == '\\' && i+1 < pos && (s[i+1] == '\\' || s[i+1] == '"') {
			i++
			continue
		}
		switch s[i] {
		case '"':
			seenDouble++
		case '\'':
			seenSingle++
		}
	}
	p.doublePos = p.doublePos[:0]
	p.singlePos = p.singlePos[:0]
	for i := lineStart; i < end; i++ {
		if s[i] == '\\' && i+1 < end && (s[i+1] == '\\' || s[i+1] == '"') {
			i++
			continue
		}
		switch s[i] {
		case '"':
			p.doublePos = append(p.doublePos, i)
		case '\'':
			p.singlePos = append(p.singlePos, i)
		}
	}
	p.ready = true
	p.cursor = pos
	p.lineEnd = end
	p.seenDouble = seenDouble
	p.seenSingle = seenSingle
}

func isOuterQuoteLeadChar(c byte) bool {
	switch c {
	case ' ', '\t', '(', '[', '{', ',', ':', '=', '-':
		return true
	default:
		return false
	}
}

func isProseQuoteLeadChar(c byte) bool {
	switch c {
	case ' ', '\t', '(', '[', '{', ',', ':', '-':
		return true
	default:
		return false
	}
}

func (p *lineQuoteParity) canStartAdjacentQuote(s string, matchStart, pos int, quote byte) bool {
	if pos+1 >= len(s) {
		return false
	}
	p.advanceTo(s, pos)
	if quote == '"' {
		if p.seenDouble%2 == 1 {
			if looksLikeOuterClosingDelimiter(s[pos+1:]) || (p.isProseOuterQuoteBefore(s, matchStart, '"') && looksLikeProseClosingQuote(s[pos+1:])) {
				return false
			}
			return hasMatchingQuoteOnLine(p.doublePos, pos)
		}
		return true
	}
	if p.seenSingle%2 == 1 {
		if looksLikeOuterClosingDelimiter(s[pos+1:]) || (p.isProseOuterQuoteBefore(s, matchStart, '\'') && looksLikeProseClosingQuote(s[pos+1:])) {
			return false
		}
		return hasMatchingQuoteOnLine(p.singlePos, pos)
	}
	return true
}

func (p *lineQuoteParity) isProseOuterQuoteBefore(s string, matchStart int, quote byte) bool {
	openQuote, _ := p.proseOuterQuoteBefore(s, matchStart)
	return openQuote == quote
}

func (p *lineQuoteParity) proseOuterQuoteBefore(s string, matchStart int) (byte, int) {
	if p == nil {
		var local lineQuoteParity
		return local.proseOuterQuoteBefore(s, matchStart)
	}
	c := &p.prose
	if !c.ready || matchStart < c.cursor || matchStart > c.lineEnd {
		lineStart := strings.LastIndexAny(s[:matchStart], "\r\n") + 1
		lineEnd := len(s)
		if idx := strings.IndexAny(s[matchStart:], "\r\n"); idx >= 0 {
			lineEnd = matchStart + idx
		}
		*c = proseQuoteLineCache{
			ready:     true,
			lineStart: lineStart,
			lineEnd:   lineEnd,
			cursor:    lineStart,
			openIdx:   -1,
		}
	}
	c.advanceTo(s, matchStart)
	if c.hasShellExpand || c.inBlockComment || c.inBacktick {
		return 0, -1
	}
	if (c.inQuote != '"' && c.inQuote != '\'') || c.openIdx < 0 {
		return 0, -1
	}
	if c.openIdx > c.lineStart && !isProseQuoteLeadChar(s[c.openIdx-1]) {
		return 0, -1
	}
	if c.slashSemiBefore || c.shellMetaInOpen {
		return 0, -1
	}
	return c.inQuote, c.openIdx
}

func (c *proseQuoteLineCache) advanceTo(s string, limit int) {
	for c.cursor < limit {
		i := c.cursor
		ch := s[i]
		if ch == '`' || (ch == '$' && i+1 < c.lineEnd && (s[i+1] == '(' || s[i+1] == '{')) {
			c.hasShellExpand = true
		}
		if c.inBacktick {
			c.cursor++
			continue
		}
		if c.inBlockComment {
			c.stepBlockComment(s, limit)
			continue
		}
		if c.inQuote != 0 {
			c.stepInQuote(s, limit)
			continue
		}
		c.stepOutsideQuote(s, limit)
	}
}

func (c *proseQuoteLineCache) stepBlockComment(s string, limit int) {
	i := c.cursor
	if s[i] == '*' && i+1 < limit && s[i+1] == '/' {
		c.inBlockComment = false
		c.slashSemiSeen = true
		c.cursor += 2
		return
	}
	c.cursor++
}

func (c *proseQuoteLineCache) stepInQuote(s string, limit int) {
	i := c.cursor
	ch := s[i]
	if ch == '\\' && i+1 < limit && (c.inQuote == '"' || s[i+1] == '\\' || s[i+1] == '\'') {
		c.shellMetaInOpen = true
		c.cursor += 2
		return
	}
	if ch == c.inQuote {
		c.inQuote = 0
		c.openIdx = -1
		c.shellMetaInOpen = false
		c.slashSemiBefore = false
		c.cursor++
		return
	}
	if isShellMetacharByte(ch) {
		c.shellMetaInOpen = true
	}
	if ch == '/' || ch == ';' {
		c.slashSemiSeen = true
	}
	c.cursor++
}

func (c *proseQuoteLineCache) stepOutsideQuote(s string, limit int) {
	i := c.cursor
	ch := s[i]
	if ch == '\\' && i+1 < limit {
		if s[i+1] == '/' || s[i+1] == ';' {
			c.slashSemiSeen = true
		}
		c.cursor += 2
		return
	}
	if ch == '/' && i+1 < limit && s[i+1] == '*' {
		c.slashSemiSeen = true
		if end := strings.Index(s[i+2:limit], "*/"); end >= 0 {
			c.cursor = i + end + 4
			return
		}
		c.inBlockComment = true
		c.cursor = i + 2
		return
	}
	if ch == '`' {
		end, closed := scanBacktickTemplate(s[i:c.lineEnd], false)
		if end > 0 && closed && i+end <= limit {
			if strings.ContainsAny(s[i:i+end], "/;") {
				c.slashSemiSeen = true
			}
			c.cursor = i + end
			return
		}
		c.inBacktick = true
		c.cursor++
		return
	}
	if (ch == '"' || ch == '\'') && (i == c.lineStart || isOuterQuoteLeadChar(s[i-1])) {
		c.inQuote = ch
		c.openIdx = i
		c.slashSemiBefore = c.slashSemiSeen
		c.shellMetaInOpen = false
		c.cursor++
		return
	}
	if ch == '/' || ch == ';' {
		c.slashSemiSeen = true
	}
	c.cursor++
}

func isShellMetacharByte(c byte) bool {
	switch c {
	case '$', '`', ';', '|', '&', '(', ')', '"', '\'', '\\':
		return true
	default:
		return false
	}
}

func looksLikeProseClosingQuote(after string) bool {
	if after == "" {
		return true
	}
	switch after[0] {
	case ' ', '\t', '\r', '\n', ')', ';':
		return true
	case '.', ',', '!', '?', ':':
		if len(after) == 1 {
			return true
		}
		switch after[1] {
		case ' ', '\t', '\r', '\n', ')', ';':
			return true
		default:
			return false
		}
	default:
		return false
	}
}

func hasMatchingQuoteOnLine(positions []int, pos int) bool {
	lo, hi := 0, len(positions)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if positions[mid] <= pos {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo < len(positions)
}

func startsAdjacentShellQuotedSegment(s string, matchStart, pos int, parity *lineQuoteParity) bool {
	if pos+1 >= len(s) || (s[pos] != '"' && s[pos] != '\'') {
		return false
	}
	return parity.canStartAdjacentQuote(s, matchStart, pos, s[pos])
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
