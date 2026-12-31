package redact

import (
	"regexp"
	"slices"
	"strings"
)

type Rule struct {
	pattern *regexp.Regexp
	replace string
	needles []string
	left    int
	exact   bool
	span    func(text string, start, end int, memo *spanMemo) (int, bool)
}

type spanMemo struct {
	runEnd, spanEnd, lineEnd int
}

type Document struct {
	text   string
	lower  string
	folded bool
}

func NewDocument(text string) *Document { return &Document{text: text} }

func (d *Document) String() string { return d.text }

func (d *Document) set(text string) { d.text, d.folded = text, false }

func (d *Document) lowered() string {
	if !d.folded {
		d.lower, d.folded = lowerASCII(d.text), true
	}
	return d.lower
}

func NeedsFullScan(text string) bool {
	return strings.Contains(text, "\u017f") || strings.Contains(text, "\u212a")
}

func HeaderRule(pattern *regexp.Regexp, replace string, left int, needles ...string) *Rule {
	return &Rule{pattern: pattern, replace: replace, needles: needles, left: left, span: headerSpan(":", false, 3, true)}
}

func (d *Document) Apply(rule *Rule) {
	source := d.text
	if !rule.exact {
		source = d.lowered()
	}
	hits := findNeedles(source, rule.needles)
	if len(hits) == 0 {
		return
	}
	var out strings.Builder
	last, start, end := 0, -1, -1
	flush := func() {
		if start < 0 {
			return
		}
		window := d.text[start:end]
		if replaced := rule.pattern.ReplaceAllString(window, rule.replace); replaced != window {
			out.WriteString(d.text[last:start])
			out.WriteString(replaced)
			last = end
		}
	}
	memo := spanMemo{runEnd: -1}
	for _, hit := range hits {
		spanEnd, ok := rule.span(d.text, hit.start, hit.end, &memo)
		if !ok {
			continue
		}
		spanStart := max(hit.start-rule.left, 0)
		if start >= 0 && spanStart <= end {
			end = max(end, spanEnd)
			continue
		}
		flush()
		start, end = spanStart, spanEnd
	}
	flush()
	if last > 0 {
		out.WriteString(d.text[last:])
		d.set(out.String())
	}
}

type needleHit struct{ start, end int }

func findNeedles(text string, needles []string) []needleHit {
	var hits []needleHit
	found := 0
	for _, needle := range needles {
		before := len(hits)
		for from := 0; ; {
			i := strings.Index(text[from:], needle)
			if i < 0 {
				break
			}
			hits = append(hits, needleHit{from + i, from + i + len(needle)})
			from += i + 1
		}
		if len(hits) > before {
			found++
		}
	}
	if found > 1 {
		slices.SortFunc(hits, func(a, b needleHit) int {
			if a.start != b.start {
				return a.start - b.start
			}
			return a.end - b.end
		})
	}
	return hits
}

func lowerASCII(text string) string {
	i := 0
	for i < len(text) && (text[i] < 'A' || text[i] > 'Z') {
		i++
	}
	if i == len(text) {
		return text
	}
	lower := []byte(text)
	for ; i < len(lower); i++ {
		if c := lower[i]; c >= 'A' && c <= 'Z' {
			lower[i] = c + ('a' - 'A')
		}
	}
	return string(lower)
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\f' || c == '\r'
}

func isWord(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_'
}

func isKeyChar(c byte) bool { return isWord(c) || c == '.' || c == '-' }

func isWebhookChar(c byte) bool { return isKeyChar(c) || c == '/' || c == '@' }

func isSignedValueChar(c byte) bool {
	return !isSpace(c) && strings.IndexByte("&#\"'<>,;()[]", c) < 0
}

func skipSpace(text string, at int) int {
	for at < len(text) && isSpace(text[at]) {
		at++
	}
	return at
}

func skipRun(text string, at int) int {
	for at < len(text) && !isSpace(text[at]) {
		at++
	}
	return at
}

func skipRuns(text string, at, runs int, wholeLine bool, memo *spanMemo) int {
	if at < memo.runEnd {
		return memo.spanEnd
	}
	end := skipRun(text, at)
	memo.runEnd = end
	for range runs - 1 {
		end = skipRun(text, skipSpace(text, end))
	}
	if wholeLine {
		if end >= memo.lineEnd {
			memo.lineEnd = len(text)
			if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
				memo.lineEnd = end + i + 1
			}
		}
		end = memo.lineEnd
	}
	memo.spanEnd = end
	return end
}

func headerSpan(separators string, quoted bool, runs int, wholeLine bool) func(string, int, int, *spanMemo) (int, bool) {
	return func(text string, _, end int, memo *spanMemo) (int, bool) {
		at := end
		if quoted {
			if at < len(text) && text[at] == '\\' {
				at++
			}
			if at < len(text) && (text[at] == '"' || text[at] == '\'') {
				at++
			}
		}
		at = skipSpace(text, at)
		if at >= len(text) || strings.IndexByte(separators, text[at]) < 0 {
			return 0, false
		}
		return skipRuns(text, end, runs, wholeLine, memo), true
	}
}

func classSpan(boundary bool, class func(byte) bool) func(string, int, int, *spanMemo) (int, bool) {
	return func(text string, start, end int, memo *spanMemo) (int, bool) {
		if boundary && start > 0 && isWord(text[start-1]) {
			return 0, false
		}
		if end < memo.runEnd {
			return memo.runEnd, true
		}
		for end < len(text) && class(text[end]) {
			end++
		}
		memo.runEnd = end
		return end, true
	}
}

func naturalLanguageSpan(text string, start, end int, _ *spanMemo) (int, bool) {
	if start > 0 && isWord(text[start-1]) {
		return 0, false
	}
	if strings.EqualFold(text[start:end], "api") {
		next := skipSpace(text, end)
		if next == end || next+3 > len(text) || !strings.EqualFold(text[next:next+3], "key") {
			return 0, false
		}
		end = next + 3
	}
	next := skipSpace(text, end)
	if next == end || next+2 >= len(text) || !strings.EqualFold(text[next:next+2], "is") || !isSpace(text[next+2]) {
		return 0, false
	}
	return skipRun(text, skipSpace(text, next+2)), true
}

const replaceAfterPrefix = `${1}` + redactedValue

var (
	authorizationQuotedRule = &Rule{pattern: authorizationQuotedHeaderRe, replace: replaceAfterPrefix, needles: []string{"authorization"}, left: 7, span: headerSpan(":=", true, 6, true)}
	authorizationRule       = &Rule{pattern: authorizationHeaderRe, replace: replaceAfterPrefix, needles: []string{"authorization"}, left: 7, span: headerSpan(":=", true, 6, true)}
	txnTokenRule            = HeaderRule(txnTokenHeaderRe, replaceAfterPrefix, 1, "txn-token")
	cookieRule              = HeaderRule(cookieHeaderRe, replaceAfterPrefix, 5, "cookie")
	naturalLanguageRule     = &Rule{pattern: naturalLanguageSecretRe, replace: replaceAfterPrefix, needles: []string{"api", "token", "secret", "password", "credential"}, left: 1, span: naturalLanguageSpan}
	signedURLRule           = &Rule{pattern: signedURLQueryRe, replace: replaceAfterPrefix, needles: []string{
		"sig=", "signature=", "sas=", "x-amz-security-token=", "x-amz-credential=", "x-goog-credential=",
	}, left: 8, span: classSpan(false, isSignedValueChar)}
	webhookRule = &Rule{pattern: webhookURLPathRe, replace: `${1}${2}${3}` + redactedValue, needles: []string{
		"/services/T", "/workflows/T", "/triggers/T", "/api/webhooks/", "/webhookb2/",
	}, exact: true, span: classSpan(false, isWebhookChar)}
	azureKeyRule = &Rule{pattern: azureConnectionKeyRe, replace: replaceAfterPrefix, needles: []string{
		"accountkey", "sharedaccesskey", "sharedaccesssignature",
	}, left: 1, span: headerSpan("=", false, 3, false)}
	wellKnownRule = &Rule{pattern: wellKnownTokenRe, replace: redactedValue, needles: []string{
		"sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
		"xoxa-", "xoxb-", "xoxp-", "xoxo-", "xoxs-", "xoxr-", "xapp-", "ya29.", "AIza",
		"sk_live_", "sk_test_", "rk_live_", "rk_test_", "glpat-", "glptt-", "gldt-", "glrt-",
		"npm_", "hvs.", "hvb.", "hvr.", "dckr_pat_",
	}, left: 1, exact: true, span: classSpan(true, isKeyChar)}
	jwtRule = &Rule{pattern: jwtRe, replace: redactedValue, needles: []string{"eyJ"}, left: 1, exact: true, span: classSpan(true, isKeyChar)}

	assignmentNeedles = []string{
		"apikey", "api-key", "api_key", "token", "secret", "password", "passwd", "pwd", "credential",
		"privatekey", "private-key", "private_key",
	}
)

func (d *Document) redactAssignments() {
	hits := findNeedles(d.lowered(), assignmentNeedles)
	var out strings.Builder
	last, keyEnd, valueEnd := 0, 0, 0
	for _, hit := range hits {
		if hit.start < last || hit.start < keyEnd {
			continue
		}
		at := hit.end
		for at < len(d.text) && isKeyChar(d.text[at]) {
			at++
		}
		keyEnd = at
		if at < len(d.text) && (d.text[at] == '"' || d.text[at] == '\'') {
			at++
		}
		at = skipSpace(d.text, at)
		if at >= len(d.text) || (d.text[at] != ':' && d.text[at] != '=') {
			continue
		}
		value := skipSpace(d.text, at+1)
		if value >= len(d.text) {
			continue
		}
		replacement := redactedValue
		if quote := d.text[value : value+1]; quote == `"` || quote == `'` {
			i := strings.IndexAny(d.text[value+1:], quote+"\r\n")
			if i < 0 || d.text[value+1+i:value+2+i] != quote {
				continue
			}
			valueEnd = value + i + 2
			replacement = quote + redactedValue + quote
		} else {
			for valueEnd = value; valueEnd < len(d.text) && !isSpace(d.text[valueEnd]) && d.text[valueEnd] != '"' && d.text[valueEnd] != '\''; {
				valueEnd++
			}
		}
		out.WriteString(d.text[last:value])
		out.WriteString(replacement)
		last = valueEnd
	}
	if last > 0 {
		out.WriteString(d.text[last:])
		d.set(out.String())
	}
}

func (d *Document) redactURLCredentials() {
	var out strings.Builder
	last := 0
	for from := 0; ; {
		i := strings.Index(d.text[from:], "://")
		if i < 0 {
			break
		}
		scheme := from + i
		from = scheme + len("://")
		end := from
		for end < len(d.text) && !isSpace(d.text[end]) && d.text[end] != '/' && d.text[end] != '@' {
			end++
		}
		if end == from || end >= len(d.text) || d.text[end] != '@' || !endsWithURLScheme(d.text[last:scheme]) {
			continue
		}
		out.WriteString(d.text[last:from])
		out.WriteString(redactedValue + "@")
		last = end + 1
		from = last
	}
	if last > 0 {
		out.WriteString(d.text[last:])
		d.set(out.String())
	}
}

func endsWithURLScheme(text string) bool {
	for i := len(text) - 1; i >= 0; i-- {
		c := text[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			return true
		}
		if (c < '0' || c > '9') && c != '+' && c != '.' && c != '-' {
			return false
		}
	}
	return false
}

func scanSensitiveText(text string) string {
	if strings.Contains(text, "-----BEGIN ") && strings.Contains(text, "PRIVATE KEY") {
		text = pemPrivateKeyRe.ReplaceAllString(text, redactedValue)
		text = pemPrivateHeadRe.ReplaceAllString(text, redactedValue)
	}
	d := NewDocument(text)
	if strings.ContainsAny(d.text, ":=") {
		d.Apply(authorizationQuotedRule)
		d.Apply(authorizationRule)
		d.Apply(txnTokenRule)
		d.Apply(cookieRule)
		d.redactAssignments()
	}
	d.Apply(naturalLanguageRule)
	if strings.Contains(d.text, "@") {
		d.redactURLCredentials()
	}
	if strings.Contains(d.text, "=") {
		d.Apply(signedURLRule)
	}
	if strings.Contains(d.text, "/") {
		d.Apply(webhookRule)
	}
	if strings.Contains(d.text, "=") {
		d.Apply(azureKeyRule)
	}
	d.Apply(wellKnownRule)
	d.Apply(jwtRule)
	return d.text
}
