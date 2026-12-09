package patchverification

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/url"
	"regexp"
	"strings"
)

const (
	credentialEnvironmentName = `[A-Za-z_][A-Za-z0-9_]*`
	credentialPlaceholder     = `(?:\$` + credentialEnvironmentName + `|\$\{` + credentialEnvironmentName + `\}|%` + credentialEnvironmentName + `%)`
	credentialQuotedName      = `(?:"` + credentialEnvironmentName + `"|'` + credentialEnvironmentName + `')`
	credentialNames           = `api[_-]?key|access[_-]?token|refresh[_-]?token|client[_-]?secret|private[_-]?key|secret[_-]?key|password|passwd|authorization`
)

var (
	credentialFormats = regexp.MustCompile(
		`(?i)(-----BEGIN (?:[A-Z0-9 ]*PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----` +
			`|\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|sk-(?:proj-|ant-)?[A-Za-z0-9_-]{20,}` +
			`|xox[baprs]-[A-Za-z0-9-]{16,}|glpat-[A-Za-z0-9_-]{20,}|[sr]k_live_[A-Za-z0-9]{20,}` +
			`|AIza[0-9A-Za-z_-]{35}|hf_[A-Za-z0-9]{30,}|npm_[A-Za-z0-9]{30,}))`,
	)
	credentialAWSKey         = regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)
	credentialJWT            = regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{12,}`)
	credentialEmbeddedURL    = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@"'` + "`" + `]+:([^@\s/"'` + "`" + `]{16,})@`)
	credentialField          = regexp.MustCompile(`(?i)(` + credentialNames + `)["']?\s*(:=|[:=])\s*`)
	credentialJSONField      = regexp.MustCompile(`(?i)(?:^|[_-])(` + credentialNames + `)$|^(?:apiKey|accessToken|refreshToken|clientSecret|privateKey|secretKey)$`)
	credentialSchemaMetadata = regexp.MustCompile(
		`^(?:type|format|title|description|\$ref|\$schema|minLength|maxLength|pattern|readOnly|writeOnly|nullable|deprecated)$`,
	)
	credentialScheme          = regexp.MustCompile(`(?i)^["']?(bearer|basic)[\t ]+`)
	credentialPlaceholderOnly = regexp.MustCompile(`^` + credentialPlaceholder + `$`)
	credentialShellFallback   = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*:-([^}\r\n]+)\}`)
	credentialQuotedToken     = regexp.MustCompile(`"((?:\\.|[^"\\\r\n])+)"|'([^'\r\n]+)'|` + "`([^`\\r\\n]+)`")
	credentialRef             = regexp.MustCompile(`^(?:` + credentialPlaceholder +
		`|"` + credentialPlaceholder + `"|'` + credentialPlaceholder + `'` +
		`|(?:os\.(?:Getenv|LookupEnv|getenv)|os\.environ\.get|System\.getenv|getenv|std::env::var)\([\t ]*` + credentialQuotedName + `[\t ]*\)` +
		`|(?:os\.environ|process\.env)\[[\t ]*` + credentialQuotedName + `[\t ]*\]` +
		`|process\.env\.` + credentialEnvironmentName + `)`)
	credentialBenignWords = []string{
		"test", "dummy", "example", "sample", "mock", "fake", "fixture", "synthetic",
		"placeholder", "changeme", "redacted", "password", "passwd", "secret", "token",
		"apikey", "api_key", "api-key", "localhost", "default", "malformed", "escape",
		"parse", "format", "config", "header", "bearer",
	}
)

type CredentialMatcher struct{}

func (CredentialMatcher) Match(content []byte) bool {
	if matched, isTar := matchTarArchive(content); isTar {
		return matched
	}
	trimmed := bytes.TrimSpace(content)
	if len(trimmed) != 0 && (trimmed[0] == '{' || trimmed[0] == '[' || trimmed[0] == '"') && json.Valid(trimmed) {
		decoder := json.NewDecoder(bytes.NewReader(trimmed))
		decoder.UseNumber()
		return credentialJSONValue(decoder, "")
	}
	return credentialText(maskGoCredentialReferences(content))
}

func matchTarArchive(content []byte) (matched bool, isTar bool) {
	if len(content) < 512 || len(content)%512 != 0 || !bytes.Equal(content[257:262], []byte("ustar")) {
		return false, false
	}
	reader := tar.NewReader(bytes.NewReader(content))
	entries := 0
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return false, entries > 0
		}
		if err != nil {
			return true, true
		}
		entries++
		if (CredentialMatcher{}).MatchString(header.Name) || (CredentialMatcher{}).MatchString(header.Linkname) {
			return true, true
		}
		if header.Size > 0 {
			entryBytes, err := io.ReadAll(io.LimitReader(reader, MaxPublicSourceArchiveBytes+1))
			if err != nil || int64(len(entryBytes)) != header.Size || (CredentialMatcher{}).Match(entryBytes) {
				return true, true
			}
		}
	}
}

func credentialUnconditional(content []byte) bool {
	if credentialFormats.Match(content) || credentialJWT.Match(content) {
		return true
	}
	for _, match := range credentialAWSKey.FindAll(content, -1) {
		if !bytes.HasSuffix(match, []byte("EXAMPLE")) {
			return true
		}
	}
	for _, submatch := range credentialEmbeddedURL.FindAllSubmatch(content, -1) {
		raw := string(submatch[1])
		if decoded, err := url.QueryUnescape(raw); err == nil {
			raw = decoded
		}
		if looksLikeSecretLiteral(raw) {
			return true
		}
	}
	return false
}

func credentialJSONValue(decoder *json.Decoder, field string) bool {
	token, err := decoder.Token()
	if err != nil {
		return true
	}
	switch token := token.(type) {
	case json.Delim:
		for decoder.More() {
			name := ""
			if token == '{' {
				key, err := decoder.Token()
				if err != nil {
					return true
				}
				var ok bool
				name, ok = key.(string)
				if !ok || credentialText([]byte(name)) {
					return true
				}
			}
			if credentialJSONField.MatchString(field) && (token == '[' || !credentialSchemaMetadata.MatchString(name)) {
				name = field
			}
			if credentialJSONValue(decoder, name) {
				return true
			}
		}
		_, err := decoder.Token()
		return err != nil
	case string:
		if credentialUnconditional([]byte(token)) {
			return true
		}
		if credentialJSONField.MatchString(field) {
			if strings.HasSuffix(strings.ToLower(field), "authorization") {
				return credentialAuthorizationValue(token)
			}
			if token != "" && !credentialPlaceholderOnly.MatchString(token) && looksLikeSecretLiteral(token) {
				return true
			}
		}
		return credentialText(maskGoCredentialReferences([]byte(token)))
	default:
		return false
	}
}

func credentialText(content []byte) bool {
	if credentialUnconditional(content) {
		return true
	}
	for {
		match := credentialField.FindSubmatchIndex(content)
		if match == nil {
			return false
		}
		if match[2] > 0 {
			prev := content[match[2]-1]
			if (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
				content = content[match[1]:]
				continue
			}
		}
		field := content[match[2]:match[3]]
		operator := content[match[4]:match[5]]
		value := content[match[1]:]
		content = value
		if bytes.EqualFold(field, []byte("authorization")) {
			if credentialAuthorizationValue(string(credentialStatementPrefix(value))) {
				return true
			}
			continue
		}
		if len(value) == 0 || value[0] == 0 || (bytes.Equal(operator, []byte("=")) && value[0] == '=') {
			continue
		}
		if bytes.Equal(operator, []byte(":")) && (value[0] == '{' || value[0] == '[') {
			decoder := json.NewDecoder(bytes.NewReader(value))
			decoder.UseNumber()
			if credentialJSONValue(decoder, string(field)) {
				return true
			}
			if int(decoder.InputOffset()) <= len(value) && credentialValueEnded(value[decoder.InputOffset():]) {
				content = value[decoder.InputOffset():]
				continue
			}
		}
		if credentialNonValue(credentialRef, value) {
			continue
		}
		if credentialAssignmentHasSecret(value) {
			return true
		}
	}
}

func credentialStatementPrefix(value []byte) []byte {
	for i, b := range value {
		if b == '\n' || b == '\r' || b == 0 {
			return value[:i]
		}
	}
	return value
}

func credentialAssignmentHasSecret(value []byte) bool {
	segment := credentialStatementPrefix(value)
	if len(segment) == 0 {
		for _, b := range value {
			if b != '\n' && b != '\r' && b != ' ' && b != '\t' {
				segment = credentialStatementPrefix(bytes.TrimLeft(value, " \t\r\n"))
				break
			}
		}
	}
	for _, sub := range credentialShellFallback.FindAllSubmatch(segment, -1) {
		if looksLikeSecretLiteral(string(sub[1])) {
			return true
		}
	}
	for _, sub := range credentialQuotedToken.FindAllSubmatch(segment, -1) {
		for group := 1; group < len(sub); group++ {
			if len(sub[group]) > 0 && looksLikeSecretLiteral(string(sub[group])) {
				return true
			}
		}
	}
	trimmed := strings.TrimSpace(string(segment))
	if trimmed == "" || trimmed[0] == '"' || trimmed[0] == '\'' || trimmed[0] == '`' {
		return false
	}
	if end := strings.IndexAny(trimmed, " \t,;})]"); end >= 0 {
		trimmed = trimmed[:end]
	}
	trimmed = strings.Trim(trimmed, "{}[]()")
	return looksLikeSecretLiteral(trimmed)
}

func credentialAuthorizationValue(raw string) bool {
	loc := credentialScheme.FindStringSubmatchIndex(strings.TrimSpace(raw))
	if loc == nil {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	scheme := strings.ToLower(trimmed[loc[2]:loc[3]])
	rest := strings.TrimSpace(trimmed[loc[1]:])
	rest = strings.TrimRight(rest, `"'`+"`"+`,;})]`)
	if end := strings.IndexAny(rest, " \t\r\n"); end >= 0 {
		rest = rest[:end]
	}
	if rest == "" || credentialPlaceholderOnly.MatchString(rest) {
		return false
	}
	if credentialUnconditional([]byte(rest)) {
		return true
	}
	if scheme == "basic" {
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding} {
			if decoded, err := enc.DecodeString(rest); err == nil {
				if _, pass, ok := strings.Cut(string(decoded), ":"); ok {
					return credentialUnconditional([]byte(pass)) || looksLikeSecretLiteral(pass)
				}
			}
		}
	}
	return looksLikeSecretLiteral(rest)
}

func looksLikeSecretLiteral(raw string) bool {
	s := strings.TrimSpace(raw)
	s = strings.Trim(s, `"'`+"`")
	s = strings.ReplaceAll(s, `\"`, "")
	if len(s) < 20 || len(s) > 4096 {
		return false
	}
	if credentialUnconditional([]byte(s)) {
		return true
	}
	if strings.ContainsAny(s, " \t\r\n$<>") || strings.Contains(s, "{{") {
		return false
	}
	lower := strings.ToLower(s)
	for _, word := range credentialBenignWords {
		if strings.Contains(lower, word) {
			return false
		}
	}
	hasLower, hasUpper, hasDigit, hasSymbol := false, false, false, false
	isHex := true
	var counts [256]int
	for i := 0; i < len(s); i++ {
		c := s[i]
		counts[c]++
		switch {
		case c >= 'a' && c <= 'z':
			hasLower = true
			if c > 'f' {
				isHex = false
			}
		case c >= 'A' && c <= 'Z':
			hasUpper = true
			if c > 'F' {
				isHex = false
			}
		case c >= '0' && c <= '9':
			hasDigit = true
		default:
			hasSymbol = true
			isHex = false
		}
	}
	entropy := 0.0
	length := float64(len(s))
	for _, count := range counts {
		if count > 0 {
			p := float64(count) / length
			entropy -= p * math.Log2(p)
		}
	}
	if len(s) >= 32 && isHex && entropy >= 3.0 {
		return true
	}
	return hasDigit && ((hasLower && hasUpper) || ((hasLower || hasUpper) && hasSymbol)) && entropy >= 3.6
}

func (matcher CredentialMatcher) MatchString(content string) bool {
	return matcher.Match([]byte(content))
}

func credentialNonValue(pattern *regexp.Regexp, value []byte) bool {
	match := pattern.FindIndex(value)
	if match == nil {
		return false
	}
	return credentialValueEnded(value[match[1]:])
}

func credentialValueEnded(remainder []byte) bool {
	remainder = bytes.TrimLeft(remainder, " \t")
	if len(remainder) == 0 {
		return true
	}
	switch remainder[0] {
	case '\n', '\r', 0, ',', ';', '}', ']', ')':
		return true
	case '"', '\'':
		remainder = bytes.TrimLeft(remainder[1:], " \t\r\n")
		return len(remainder) == 0 || remainder[0] == ',' || remainder[0] == '}' || remainder[0] == ']'
	}
	return false
}
