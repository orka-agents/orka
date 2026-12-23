package gateway

import (
	"html"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/redact"
	"github.com/orka-agents/orka/internal/security"
)

const (
	checkedReplyMaxBytes           = 3000
	checkedReplyZeroWidthNonJoiner = '‌'
	checkedReplyZeroWidthJoiner    = '‍'
	checkedReplyBlankBraille       = '⠀'
	checkedReplySmallAt            = '﹫'
	checkedReplyFullwidthFirst     = '！'
	checkedReplyFullwidthLast      = '～'
	checkedReplyFullwidthOffset    = checkedReplyFullwidthFirst - '!'
)

var (
	checkedReplyBroadcastPattern = regexp.MustCompile(`^(?i:here|channel|everyone|all)(?:$|[^\p{L}\p{N}.-]|[.-](?:$|[^\p{L}\p{N}]))`)

	checkedReplyForbiddenPatterns = []*regexp.Regexp{
		regexp.MustCompile(`<[!@#][^\s=]`),
		regexp.MustCompile(`(?i)<[a-z][a-z0-9+.-]*:[^<>\n]*\|`),
		regexp.MustCompile(`(?i)</?(?:at|a|attachment|img|script|style|iframe|svg|div|span|p|br|b|i|u|strong|em|emoji|h[1-6]|ul|ol|li|pre|blockquote|systemeventmessage)(?:\s+[a-z:_-]+|(?:[\s/]+[a-z:_-][a-z0-9:_-]*)+\s*=[^<>]*)?\s*/?>`),
		regexp.MustCompile(`!\[[^\]\n]*\][\[(]`),
		regexp.MustCompile(`(?is)!\[[^\]\n]+\].*\n[ \t>]*\[[^\]\n]+\]:\s*<?(?:[a-z][a-z0-9+.-]*:)?//`),
		regexp.MustCompile(`(?is)(?:^|\n)[ \t>]*\[[^\]\n]+\]:\s*<?(?:[a-z][a-z0-9+.-]*:)?//.*!\[[^\]\n]+\]`),
		regexp.MustCompile(`(?i)\]\(\s*<?(?:[a-z][a-z0-9+.-]*:|//)`),
		regexp.MustCompile(`(?:^|[^\p{L}\p{N}._~%-]|localhost|/(?:var|private|export|Data|[a-z]|Volumes/[^/\s]+))/(?:(?:Users|home)/[\p{L}\p{N}_]|root/[\p{L}\p{N}_.])`),
		regexp.MustCompile(`(?i)(?:\b[a-z]:[\\/]+|\\)(?:Users|home|Documents and Settings)[\\/]+[\p{L}\p{N}_]`),
	}

	checkedReplyLineJoiner = strings.NewReplacer("--\n", "-- ", "\n", "")

	checkedReplyJoiningScripts = []*unicode.RangeTable{
		unicode.Arabic, unicode.Syriac, unicode.Mongolian, unicode.Devanagari, unicode.Bengali,
		unicode.Gurmukhi, unicode.Gujarati, unicode.Oriya, unicode.Tamil, unicode.Telugu,
		unicode.Kannada, unicode.Malayalam, unicode.Sinhala, unicode.Khmer, unicode.Myanmar,
	}
)

func checkedReplyAllowed(text string) (allowed bool) {
	defer func() {
		if recover() != nil {
			allowed = false
		}
	}()
	if len(text) > checkedReplyMaxBytes || !utf8.ValidString(text) || strings.TrimSpace(text) == "" {
		return false
	}
	decoded := html.UnescapeString(text)
	if !checkedReplyRunesAllowed(text) || !checkedReplyRunesAllowed(decoded) {
		return false
	}
	folded := foldCheckedReply(decoded)
	if !checkedReplyContentAllowed(text) || (folded != text && !checkedReplyContentAllowed(folded)) {
		return false
	}
	return !security.LooksLikeSecret(checkedReplyLineJoiner.Replace(folded))
}

func checkedReplyContentAllowed(text string) bool {
	if security.LooksLikeSecret(text) || redact.SensitiveText(text) != text || checkedReplyHasMention(text) {
		return false
	}
	for _, pattern := range checkedReplyForbiddenPatterns {
		if pattern.MatchString(text) {
			return false
		}
	}
	return true
}

func checkedReplyHasMention(text string) bool {
	var previous rune
	inURL := false
	for i, r := range text {
		switch {
		case unicode.IsSpace(r):
			inURL = false
		case r == '/' && strings.HasSuffix(text[:i], ":/"):
			inURL = true
		case r == '@' && checkedReplyMentionAt(previous, text[i+1:], inURL):
			return true
		}
		previous = r
	}
	return false
}

func checkedReplyMentionAt(previous rune, rest string, inURL bool) bool {
	next, _ := utf8.DecodeRuneInString(rest)
	if next != '[' && !unicode.IsLetter(next) {
		return false
	}
	if checkedReplyBroadcastPattern.MatchString(rest) {
		return true
	}
	urlSegment := inURL && previous == '/'
	addressLocalPart := unicode.IsDigit(previous) || unicode.In(previous, unicode.Latin, unicode.Greek, unicode.Cyrillic)
	return !urlSegment && !addressLocalPart
}

func checkedReplyRunesAllowed(text string) bool {
	runes := []rune(text)
	for i, r := range runes {
		var previous, next rune
		if i > 0 {
			previous = runes[i-1]
		}
		if i+1 < len(runes) {
			next = runes[i+1]
		}
		if !checkedReplyRuneAllowed(previous, r, next) {
			return false
		}
	}
	return true
}

func checkedReplyRuneAllowed(previous, r, next rune) bool {
	switch {
	case r == '\n' || r == '\t':
		return true
	case r == checkedReplyZeroWidthJoiner && checkedReplySymbol(previous) && checkedReplySymbol(next):
		return true
	case r == checkedReplyZeroWidthJoiner || r == checkedReplyZeroWidthNonJoiner:
		return unicode.In(previous, checkedReplyJoiningScripts...) && unicode.In(next, checkedReplyJoiningScripts...)
	case unicode.Is(unicode.Variation_Selector, r):
		return checkedReplyVariationBase(previous)
	case r == checkedReplyBlankBraille:
		return false
	default:
		return !unicode.In(r, unicode.Cc, unicode.Cf, unicode.Co, unicode.Zl, unicode.Zp,
			unicode.Other_Default_Ignorable_Code_Point, unicode.Noncharacter_Code_Point)
	}
}

func checkedReplySymbol(r rune) bool {
	return r > unicode.MaxASCII && (unicode.IsSymbol(r) || unicode.Is(unicode.Variation_Selector, r))
}

func checkedReplyVariationBase(r rune) bool {
	if r <= unicode.MaxASCII {
		return r == '#' || r == '*' || unicode.IsDigit(r)
	}
	return !unicode.IsSpace(r) && !unicode.In(r, unicode.Cf, unicode.Variation_Selector)
}

func foldCheckedReply(text string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case r == checkedReplyZeroWidthJoiner || r == checkedReplyZeroWidthNonJoiner || unicode.Is(unicode.Variation_Selector, r):
			return -1
		case r == checkedReplySmallAt:
			return '@'
		case r >= checkedReplyFullwidthFirst && r <= checkedReplyFullwidthLast:
			return r - checkedReplyFullwidthOffset
		case unicode.IsSpace(r):
			return ' '
		default:
			return r
		}
	}, text)
}
