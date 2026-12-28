package security

import (
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
)

type PatchSafetyViolation struct {
	Rule   string `json:"rule"`
	Path   string `json:"path,omitempty"`
	Line   string `json:"line"`
	Reason string `json:"reason"`
}

type patchSafetyRule struct {
	name    string
	reason  string
	pattern *regexp.Regexp
}

const (
	patchSafetyRuleShellExec      = "shell-exec-wrapper"
	patchSafetyReasonShellExec    = "newly added code invokes a shell interpreter directly"
	patchReattackOutcomeBlocked   = "blocked"
	patchReattackOutcomeControlOK = "control_passed"
	patchReattackOutcomeBypassed  = "bypassed"
)

var (
	subprocessCallStartPattern = regexp.MustCompile(`\b(?:subprocess\.(?:Popen|run|call|check_output|check_call)|asyncio\.create_subprocess_exec)\s*\(`)
	execCommandPattern         = regexp.MustCompile(`\b(?:exec\.Command|syscall\.Exec)\s*\(`)
	execCommandContextPattern  = regexp.MustCompile(`\bexec\.CommandContext\s*\(`)
	nodeSpawnPattern           = regexp.MustCompile(`\b(?:child_process\.)?(?:spawn|spawnSync|execFile|execFileSync)\s*\(`)
	patchHunkHeaderPattern     = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+\d+(?:,(\d+))? @@`)
)

var patchSafetyRules = []patchSafetyRule{
	{
		name:    patchSafetyRuleShellExec,
		reason:  patchSafetyReasonShellExec,
		pattern: regexp.MustCompile(`\b(os\.system|os\.popen|(?:child_process\.)?execSync|child_process\.exec)\s*\(`),
	},
	{
		name:    "python-dynamic-exec",
		reason:  "newly added code introduces dynamic process execution or ctypes",
		pattern: regexp.MustCompile(`\b(os\.exec[lv]p?e?|os\.spawn[lv]p?e?|asyncio\.create_subprocess_shell|ctypes\.CDLL)\s*\(`),
	},
	{
		name:    "sensitive-host-path",
		reason:  "newly added code reads sensitive host credential or SSH/cloud secret paths",
		pattern: regexp.MustCompile(`(?:\b(?:open|os\.Open|os\.ReadFile|ioutil\.ReadFile|fs\.readFile(?:Sync)?|readFile(?:Sync)?)\s*\([^);{}]{0,160}(?:/etc/shadow|/etc/passwd|~/\.ssh/|/\.ssh/id_|/\.aws/credentials|/\.kube/config|/var/run/secrets/kubernetes\.io/serviceaccount/token)|\b(?:pathlib\.)?Path\s*\([^);{}]{0,160}(?:/etc/shadow|/etc/passwd|~/\.ssh/|/\.ssh/id_|/\.aws/credentials|/\.kube/config|/var/run/secrets/kubernetes\.io/serviceaccount/token)[^);{}]{0,40}\)\s*\.(?:read_text|read_bytes|open)\s*\(|\b(?:cat|head|tail)\b[^\n;]{0,160}(?:/etc/shadow|/etc/passwd|~/\.ssh/|/\.ssh/id_|/\.aws/credentials|/\.kube/config|/var/run/secrets/kubernetes\.io/serviceaccount/token)|\b(?:Path\.home\(\)|os\.path\.expanduser\([^)]*\)|os\.UserHomeDir\(\))[^;{}]{0,160}(?:\.ssh|\.aws|\.kube|id_rsa|id_ed25519|credentials)[^;{}]{0,80}\b(?:read_text|read_bytes|read|open|ReadFile|Open)\b)`),
	},
	{
		name:    "network-exfil-pipe",
		reason:  "newly added code pipes remote content into a shell or posts local files over curl/wget",
		pattern: regexp.MustCompile(`\b(curl|wget)\b(?:\\\n|[^\n])*(\|\s*(?:/(?:usr/)?bin/)?(?:sh|bash|dash|ash|zsh|ksh)\b|--data(?:-(?:binary|ascii))?(?:\s+|=)["']?@|--data-urlencode(?:\s+|=)["']?[^=\s]*@|-d\s*["']?@|-F\s+["']?[^=\s]+=@|-T\s+|--upload-file\b|--post-file(?:\s+|=))`),
	},
}

type hunkPostLine struct {
	text  string
	added bool
}

type byteSpan struct {
	start int
	end   int
}

func CheckSecurityPatchDiffSafety(diff string) []PatchSafetyViolation {
	var violations []PatchSafetyViolation
	currentPath := ""
	inHunk := false
	newHunkRemaining := 0
	var hunkLines []hunkPostLine

	flushHunk := func() {
		if len(hunkLines) == 0 || isTestFileForPatchSafety(currentPath) {
			hunkLines = hunkLines[:0]
			return
		}
		joined, addedSpans := buildHunkTextAndAddedSpans(hunkLines)
		hunkLines = hunkLines[:0]
		if len(addedSpans) == 0 {
			return
		}
		if match := findAddedSubprocessShellCall(joined, addedSpans); match != "" {
			violations = append(violations, PatchSafetyViolation{
				Rule:   patchSafetyRuleShellExec,
				Path:   currentPath,
				Line:   truncateUTF8(singleLine(match), 200),
				Reason: patchSafetyReasonShellExec,
			})
			return
		}
		if match := findAddedExecShellCall(joined, addedSpans, execCommandPattern, 0); match != "" {
			violations = append(violations, PatchSafetyViolation{
				Rule:   patchSafetyRuleShellExec,
				Path:   currentPath,
				Line:   truncateUTF8(singleLine(match), 200),
				Reason: patchSafetyReasonShellExec,
			})
			return
		}
		if match := findAddedExecShellCall(joined, addedSpans, execCommandContextPattern, 1); match != "" {
			violations = append(violations, PatchSafetyViolation{
				Rule:   patchSafetyRuleShellExec,
				Path:   currentPath,
				Line:   truncateUTF8(singleLine(match), 200),
				Reason: patchSafetyReasonShellExec,
			})
			return
		}
		if match := findAddedNodeSpawnShellCall(joined, addedSpans); match != "" {
			violations = append(violations, PatchSafetyViolation{
				Rule:   patchSafetyRuleShellExec,
				Path:   currentPath,
				Line:   truncateUTF8(singleLine(match), 200),
				Reason: patchSafetyReasonShellExec,
			})
			return
		}
		isPy := strings.HasSuffix(strings.ToLower(currentPath), ".py")
		for _, rule := range patchSafetyRules {
			for _, loc := range rule.pattern.FindAllStringIndex(joined, -1) {
				if !spanOverlapsAny(loc[0], loc[1], addedSpans) {
					continue
				}
				if (rule.name == patchSafetyRuleShellExec || rule.name == "python-dynamic-exec") &&
					!isOutsideStringOrComment(joined, loc[0], isPy) {
					continue
				}
				violations = append(violations, PatchSafetyViolation{
					Rule:   rule.name,
					Path:   currentPath,
					Line:   truncateUTF8(singleLine(joined[loc[0]:loc[1]]), 200),
					Reason: rule.reason,
				})
				return
			}
		}
	}

	handleOutsideHunk := func(line string) {
		if strings.HasPrefix(line, "diff --git ") {
			currentPath = ""
			return
		}
		if rest, ok := strings.CutPrefix(line, "+++ "); ok {
			currentPath = decodeGitDiffHeaderPath(rest)
			return
		}
		if m := patchHunkHeaderPattern.FindStringSubmatch(line); m != nil {
			inHunk = true
			newHunkRemaining = 1
			if m[1] != "" {
				_, _ = fmt.Sscanf(m[1], "%d", &newHunkRemaining)
			}
			if newHunkRemaining == 0 {
				inHunk = false
			}
		}
	}

	for rawLine := range strings.SplitSeq(diff, "\n") {
		line := strings.TrimSuffix(rawLine, "\r")
		if !inHunk {
			handleOutsideHunk(line)
			continue
		}
		if strings.HasPrefix(line, `\ No newline at end of file`) || strings.HasPrefix(line, "-") {
			continue
		}
		if added, ok := strings.CutPrefix(line, "+"); ok {
			hunkLines = append(hunkLines, hunkPostLine{text: added, added: true})
			newHunkRemaining--
		} else if unchanged, ok := strings.CutPrefix(line, " "); ok {
			hunkLines = append(hunkLines, hunkPostLine{text: unchanged, added: false})
			newHunkRemaining--
		} else {
			flushHunk()
			inHunk = false
			if len(violations) >= 10 {
				return violations
			}
			handleOutsideHunk(line)
			continue
		}
		if newHunkRemaining <= 0 {
			flushHunk()
			inHunk = false
			if len(violations) >= 10 {
				return violations
			}
		}
	}
	flushHunk()
	return violations
}

func buildHunkTextAndAddedSpans(lines []hunkPostLine) (string, []byteSpan) {
	var b strings.Builder
	var spans []byteSpan
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		start := b.Len()
		b.WriteString(l.text)
		end := b.Len()
		if l.added && end > start {
			spans = append(spans, byteSpan{start: start, end: end})
		}
	}
	return b.String(), spans
}

func spanOverlapsAny(start, end int, spans []byteSpan) bool {
	for _, s := range spans {
		if start < s.end && end > s.start {
			return true
		}
	}
	return false
}

func findAddedSubprocessShellCall(text string, addedSpans []byteSpan) string {
	for _, loc := range subprocessCallStartPattern.FindAllStringIndex(text, -1) {
		openIdx := loc[1] - 1
		callEnd := scanBalancedParenCall(text, openIdx, true)
		if callEnd <= loc[0] {
			continue
		}
		if !spanOverlapsAny(loc[0], callEnd, addedSpans) {
			continue
		}
		argsEnd := callEnd
		if argsEnd > openIdx+1 && text[argsEnd-1] == ')' {
			argsEnd--
		}
		argsText := text[openIdx+1 : argsEnd]
		if !hasTruthyPythonShellKeyword(argsText) && !hasPythonShellExecutableArg(argsText) {
			continue
		}
		if !isOutsideStringOrComment(text, loc[0], true) {
			continue
		}
		return text[loc[0]:callEnd]
	}
	return ""
}

func hasPythonShellExecutableArg(argsText string) bool {
	args := splitTopLevelCallArgs(argsText, true)
	if len(args) == 0 {
		return false
	}
	for i, arg := range args {
		expr := strings.TrimSpace(stripPythonComments(arg))
		if i == 0 && pythonExprTargetsShell(expr) {
			return true
		}
		if name, val, ok := strings.Cut(expr, "="); ok {
			kw := strings.TrimSpace(name)
			if kw == "args" || kw == "executable" {
				if pythonExprTargetsShell(strings.TrimSpace(val)) {
					return true
				}
			}
		}
	}
	return false
}

func pythonExprTargetsShell(expr string) bool {
	if isPythonShellExecutableLiteral(expr) {
		return true
	}
	if (strings.HasPrefix(expr, "[") && strings.HasSuffix(expr, "]")) ||
		(strings.HasPrefix(expr, "(") && strings.HasSuffix(expr, ")")) {
		inner := expr[1 : len(expr)-1]
		elems := splitTopLevelCallArgs(inner, true)
		if len(elems) > 0 {
			elem0 := strings.TrimSpace(stripPythonComments(elems[0]))
			if isPythonShellExecutableLiteral(elem0) {
				return true
			}
		}
	}
	return false
}

func isShellExecutableName(name string) bool {
	switch name {
	case "sh", "bash", "dash", "ash", "zsh", "ksh",
		"/bin/sh", "/bin/bash", "/bin/dash", "/bin/ash", "/bin/zsh", "/bin/ksh",
		"/usr/bin/sh", "/usr/bin/bash", "/usr/bin/dash", "/usr/bin/ash", "/usr/bin/zsh", "/usr/bin/ksh":
		return true
	default:
		return false
	}
}

func isPythonShellExecutableLiteral(expr string) bool {
	trimmed := strings.TrimSpace(expr)
	if len(trimmed) < 2 {
		return false
	}
	raw := false
	prefixEnd := 0
	for prefixEnd < len(trimmed) && prefixEnd < 2 {
		ch := trimmed[prefixEnd]
		if ch == '"' || ch == '\'' {
			break
		}
		switch ch {
		case 'r', 'R':
			raw = true
			prefixEnd++
		case 'u', 'U', 'b', 'B':
			prefixEnd++
		default:
			return false
		}
	}
	lit := trimmed[prefixEnd:]
	if len(lit) < 2 {
		return false
	}
	quote := lit[0]
	if (quote != '"' && quote != '\'') || lit[len(lit)-1] != quote {
		return false
	}
	inner := lit[1 : len(lit)-1]
	decoded := inner
	if !raw {
		escapedDouble := strings.ReplaceAll(inner, `"`, `\"`)
		unquoted, err := strconv.Unquote(`"` + escapedDouble + `"`)
		if err != nil {
			return false
		}
		decoded = unquoted
	}
	return isShellExecutableName(decoded)
}

func hasTruthyPythonShellKeyword(argsText string) bool {
	for _, arg := range splitTopLevelCallArgs(argsText, true) {
		trimmed := strings.TrimSpace(stripPythonComments(arg))
		name, rawVal, ok := strings.Cut(trimmed, "=")
		if !ok || strings.TrimSpace(name) != "shell" {
			continue
		}
		val := strings.TrimSpace(rawVal)
		switch val {
		case "False", "None", "0", `""`, "''":
			continue
		default:
			return true
		}
	}
	return false
}

func stripPythonComments(text string) string {
	var out strings.Builder
	var quote byte
	escaped := false
	inComment := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inComment {
			if ch == '\n' {
				inComment = false
				out.WriteByte(ch)
			}
			continue
		}
		if quote != 0 {
			out.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '#' {
			inComment = true
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func stripGoComments(text string) string {
	var out strings.Builder
	var quote byte
	escaped := false
	inLineComment := false
	inBlockComment := false
	for i := 0; i < len(text); i++ {
		ch := text[i]
		if inLineComment {
			if ch == '\n' {
				inLineComment = false
				out.WriteByte(ch)
			}
			continue
		}
		if inBlockComment {
			if ch == '*' && i+1 < len(text) && text[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if quote != 0 {
			out.WriteByte(ch)
			if quote != '`' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '/' && i+1 < len(text) {
			if text[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if text[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		if ch == '"' || ch == '\'' || ch == '`' {
			quote = ch
		}
		out.WriteByte(ch)
	}
	return out.String()
}

func findAddedExecShellCall(text string, addedSpans []byteSpan, callStart *regexp.Regexp, argIndex int) string {
	for _, loc := range callStart.FindAllStringIndex(text, -1) {
		openIdx := loc[1] - 1
		callEnd := scanBalancedParenCall(text, openIdx, false)
		if callEnd <= loc[0] {
			continue
		}
		if !spanOverlapsAny(loc[0], callEnd, addedSpans) {
			continue
		}
		argsEnd := callEnd
		if argsEnd > openIdx+1 && text[argsEnd-1] == ')' {
			argsEnd--
		}
		targetArg := extractCallArgument(text[openIdx+1:argsEnd], argIndex)
		cleanedArg := strings.TrimSpace(stripGoComments(targetArg))
		if !isGoShellExecutableLiteral(cleanedArg) {
			continue
		}
		if !isOutsideStringOrComment(text, loc[0], false) {
			continue
		}
		return text[loc[0]:callEnd]
	}
	return ""
}

func isGoShellExecutableLiteral(expr string) bool {
	decoded, err := strconv.Unquote(expr)
	if err != nil {
		return false
	}
	return isShellExecutableName(decoded)
}

var nodeShellOptionTruthyPattern = regexp.MustCompile(`(?:(?:^|[{,\s])(?:shell|"shell"|'shell'))\s*:\s*(?:true|['"` + "`" + `][^'"` + "`" + `]+['"` + "`" + `])`)

func findAddedNodeSpawnShellCall(text string, addedSpans []byteSpan) string {
	for _, loc := range nodeSpawnPattern.FindAllStringIndex(text, -1) {
		openIdx := loc[1] - 1
		callEnd := scanBalancedParenCall(text, openIdx, false)
		if callEnd <= loc[0] {
			continue
		}
		if !spanOverlapsAny(loc[0], callEnd, addedSpans) {
			continue
		}
		argsEnd := callEnd
		if argsEnd > openIdx+1 && text[argsEnd-1] == ')' {
			argsEnd--
		}
		args := splitTopLevelCallArgs(text[openIdx+1:argsEnd], false)
		if len(args) == 0 {
			continue
		}
		firstArg := strings.TrimSpace(stripGoComments(args[0]))
		targetsShell := isJSShellExecutableLiteral(firstArg)
		if !targetsShell {
			for _, arg := range args[1:] {
				cleaned := strings.TrimSpace(stripGoComments(arg))
				if strings.HasPrefix(cleaned, "{") && nodeShellOptionTruthyPattern.MatchString(cleaned) {
					targetsShell = true
					break
				}
			}
		}
		if !targetsShell {
			continue
		}
		if !isOutsideStringOrComment(text, loc[0], false) {
			continue
		}
		return text[loc[0]:callEnd]
	}
	return ""
}

func isJSShellExecutableLiteral(expr string) bool {
	if isGoShellExecutableLiteral(expr) {
		return true
	}
	if len(expr) >= 2 && expr[0] == '\'' && expr[len(expr)-1] == '\'' {
		inner := expr[1 : len(expr)-1]
		escapedDouble := strings.ReplaceAll(inner, `"`, `\"`)
		unquoted, err := strconv.Unquote(`"` + escapedDouble + `"`)
		if err == nil && isShellExecutableName(unquoted) {
			return true
		}
	}
	return false
}

func extractCallArgument(argsText string, targetIndex int) string {
	args := splitTopLevelCallArgs(argsText, false)
	if targetIndex < 0 || targetIndex >= len(args) {
		return ""
	}
	return args[targetIndex]
}

func splitTopLevelCallArgs(argsText string, skipHashComments bool) []string {
	var args []string
	depth := 0
	var quote byte
	escaped := false
	inLineComment := false
	inBlockComment := false
	argStart := 0
	for i := 0; i < len(argsText); i++ {
		ch := argsText[i]
		if inLineComment {
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if ch == '*' && i+1 < len(argsText) && argsText[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if quote != 0 {
			if quote != '`' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if skipHashComments && ch == '#' {
			inLineComment = true
			continue
		}
		if !skipHashComments && ch == '/' && i+1 < len(argsText) {
			if argsText[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if argsText[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth > 0 {
				depth--
			}
		case ',':
			if depth == 0 {
				args = append(args, argsText[argStart:i])
				argStart = i + 1
			}
		}
	}
	args = append(args, argsText[argStart:])
	return args
}

func scanBalancedParenCall(text string, openParenIdx int, skipHashComments bool) int {
	if openParenIdx < 0 || openParenIdx >= len(text) || text[openParenIdx] != '(' {
		return -1
	}
	depth := 0
	var quote byte
	escaped := false
	inLineComment := false
	inBlockComment := false
	for i := openParenIdx; i < len(text); i++ {
		ch := text[i]
		if inLineComment {
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if inBlockComment {
			if ch == '*' && i+1 < len(text) && text[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if quote != 0 {
			if quote != '`' {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
			}
			if ch == quote {
				quote = 0
			}
			continue
		}
		if skipHashComments && ch == '#' {
			inLineComment = true
			continue
		}
		if !skipHashComments && ch == '/' && i+1 < len(text) {
			if text[i+1] == '/' {
				inLineComment = true
				i++
				continue
			}
			if text[i+1] == '*' {
				inBlockComment = true
				i++
				continue
			}
		}
		switch ch {
		case '"', '\'', '`':
			quote = ch
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(text)
}

func decodeGitDiffHeaderPath(raw string) string {
	p := strings.TrimSpace(raw)
	if tab := strings.IndexByte(p, '\t'); tab >= 0 {
		p = p[:tab]
	}
	if strings.HasPrefix(p, `"`) && strings.HasSuffix(p, `"`) && len(p) >= 2 {
		if unquoted, err := strconv.Unquote(p); err == nil {
			p = unquoted
		} else {
			p = strings.Trim(p, `"`)
		}
	}
	p = strings.TrimPrefix(p, "b/")
	if p == "/dev/null" {
		return ""
	}
	return p
}

type lexicalStringFrame struct {
	quote        byte
	triple       bool
	interpolated bool
	braceDepth   int
}

func isTripleQuoteAt(text string, i int, quote byte) bool {
	return i+2 < len(text) && text[i] == quote && text[i+1] == quote && text[i+2] == quote
}

func advanceInsideStringFrame(text string, i int, isPython bool, stack *[]lexicalStringFrame, escaped *bool) int {
	top := &(*stack)[len(*stack)-1]
	ch := text[i]
	if top.quote != '`' {
		if *escaped {
			*escaped = false
			return i
		}
		if ch == '\\' {
			*escaped = true
			return i
		}
	}
	if top.interpolated {
		if isPython && ch == '{' {
			if i+1 < len(text) && text[i+1] == '{' {
				return i + 1
			}
			top.braceDepth = 1
			return i
		}
		if !isPython && top.quote == '`' && ch == '$' && i+1 < len(text) && text[i+1] == '{' {
			top.braceDepth = 1
			return i + 1
		}
	}
	if top.triple {
		if isTripleQuoteAt(text, i, top.quote) {
			*stack = (*stack)[:len(*stack)-1]
			return i + 2
		}
		return i
	}
	if ch == top.quote {
		*stack = (*stack)[:len(*stack)-1]
	}
	return i
}

func startsCommentAt(text string, i int, isPython bool) (lineComment, blockComment bool) {
	ch := text[i]
	if isPython {
		return ch == '#', false
	}
	if ch == '/' && i+1 < len(text) {
		return text[i+1] == '/', text[i+1] == '*'
	}
	return false, false
}

func scanLexicalState(text string, limit int, isPython bool, stack []lexicalStringFrame, onTripleClose func(int)) ([]lexicalStringFrame, bool, bool) {
	escaped := false
	inLineComment := false
	inBlockComment := false
	for i := 0; i < limit; i++ {
		ch := text[i]
		if inLineComment {
			inLineComment = ch != '\n'
			continue
		}
		if inBlockComment {
			if ch == '*' && i+1 < len(text) && text[i+1] == '/' {
				inBlockComment = false
				i++
			}
			continue
		}
		if len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.braceDepth == 0 {
				triple, depth, start := top.triple, len(stack), i
				i = advanceInsideStringFrame(text, i, isPython, &stack, &escaped)
				if onTripleClose != nil && triple && len(stack) < depth {
					onTripleClose(start)
				}
				continue
			}
			if ch == '{' {
				top.braceDepth++
				continue
			}
			if ch == '}' {
				top.braceDepth--
				continue
			}
		}
		if lineCmt, blockCmt := startsCommentAt(text, i, isPython); lineCmt || blockCmt {
			inLineComment = lineCmt
			inBlockComment = blockCmt
			if !isPython {
				i++
			}
			continue
		}
		if ch == '"' || ch == '\'' || (!isPython && ch == '`') {
			interpolated := (!isPython && ch == '`') || (isPython && hasPythonFStringPrefix(text, i))
			triple := isPython && (ch == '"' || ch == '\'') && isTripleQuoteAt(text, i, ch)
			stack = append(stack, lexicalStringFrame{quote: ch, triple: triple, interpolated: interpolated})
			if triple {
				i += 2
			}
		}
	}
	return stack, inLineComment, inBlockComment
}

func isOutsideStringOrComment(text string, targetIdx int, isPython bool) bool {
	limit := min(targetIdx, len(text))
	stack, inLineComment, inBlockComment := scanLexicalState(text, limit, isPython, nil, nil)
	inComment := inLineComment || inBlockComment
	if !inComment && (len(stack) == 0 || stack[len(stack)-1].braceDepth > 0) {
		return true
	}
	quote := byte(0)
	endStack, _, _ := scanLexicalState(text, len(text), isPython, nil, func(i int) {
		if quote == 0 && pythonTripleQuoteMustOpen(text, i) {
			quote = text[i]
		}
	})
	if !inComment && len(endStack) > 0 {
		return true
	}
	if quote == 0 {
		return false
	}
	stack, inLineComment, _ = scanLexicalState(text, limit, isPython, []lexicalStringFrame{{quote: quote, triple: true}}, nil)
	return !inLineComment && (len(stack) == 0 || stack[len(stack)-1].braceDepth > 0)
}

var (
	pythonBlockHeaderPattern  = regexp.MustCompile(`^[ \t]*(?:(?:async[ \t]+)?def|class)\b.*:[ \t]*(?:#.*)?$`)
	pythonLeadingWordPattern  = regexp.MustCompile(`^[\p{L}\p{N}_]+`)
	pythonAfterStringKeywords = map[string]struct{}{
		"and": {}, "as": {}, "else": {}, "for": {}, "if": {}, "in": {}, "is": {}, "not": {}, "or": {},
	}
)

func pythonTripleQuoteMustOpen(text string, i int) bool {
	rest := text[i+3:]
	if word := pythonLeadingWordPattern.FindString(rest); word != "" {
		_, keyword := pythonAfterStringKeywords[word]
		next := strings.TrimPrefix(rest, word)
		return !keyword && !strings.HasPrefix(next, `"`) && !strings.HasPrefix(next, "'")
	}
	lineStart := strings.LastIndexByte(text[:i], '\n') + 1
	indent := text[lineStart:i]
	if strings.Trim(indent, " \t") != "" {
		return false
	}
	before := strings.TrimRight(text[:lineStart], "\n")
	header := before[strings.LastIndexByte(before, '\n')+1:]
	headerIndent := header[:len(header)-len(strings.TrimLeft(header, " \t"))]
	return pythonBlockHeaderPattern.MatchString(header) && len(indent) > len(headerIndent)
}

func hasPythonFStringPrefix(text string, quoteIdx int) bool {
	start := quoteIdx
	for start > 0 && quoteIdx-start < 2 {
		prev := text[start-1]
		switch prev {
		case 'f', 'F', 'r', 'R', 'u', 'U', 'b', 'B':
			start--
		default:
			goto done
		}
	}
done:
	if start == quoteIdx {
		return false
	}
	if start > 0 {
		before := text[start-1]
		if (before >= 'a' && before <= 'z') || (before >= 'A' && before <= 'Z') || (before >= '0' && before <= '9') || before == '_' {
			return false
		}
	}
	prefix := text[start:quoteIdx]
	return strings.ContainsAny(prefix, "fF")
}

func FormatPatchSafetyFailure(violations []PatchSafetyViolation) string {
	if len(violations) == 0 {
		return ""
	}
	v := violations[0]
	if v.Path != "" {
		return fmt.Sprintf("patch safety gate rejected %s (%s: %s)", v.Path, v.Rule, v.Reason)
	}
	return fmt.Sprintf("patch safety gate rejected diff (%s: %s)", v.Rule, v.Reason)
}

func isTestFileForPatchSafety(filePath string) bool {
	if filePath == "" {
		return false
	}
	base := path.Base(filePath)
	return strings.HasSuffix(base, "_test.go") ||
		(strings.HasPrefix(base, "test_") && strings.HasSuffix(base, ".py")) ||
		strings.HasSuffix(base, "_test.py") ||
		strings.HasSuffix(base, ".test.ts") ||
		strings.HasSuffix(base, ".test.tsx") ||
		strings.HasSuffix(base, ".spec.ts") ||
		strings.HasSuffix(base, ".spec.tsx") ||
		strings.HasSuffix(base, ".test.js") ||
		strings.HasSuffix(base, ".spec.js") ||
		strings.HasPrefix(filePath, "testdata/") ||
		strings.Contains(filePath, "/testdata/")
}
