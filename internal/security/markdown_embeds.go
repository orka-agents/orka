package security

import "strings"

const zeroWidthSpace = "\u200b"

func NeutralizeMarkdownEmbeds(value string) string {
	if value == "" {
		return value
	}
	var b strings.Builder
	b.Grow(len(value) + len(value)/8)
	for i := 0; i < len(value); i++ {
		ch := value[i]
		b.WriteByte(ch)
		var next byte
		if i+1 < len(value) {
			next = value[i+1]
		}
		switch ch {
		case '!':
			if next == '[' {
				b.WriteString(zeroWidthSpace)
			}
		case '<':
			if isASCIILetter(next) || next == '/' || next == '!' {
				b.WriteString(zeroWidthSpace)
			}
		case ']':
			if next == '(' || next == '[' || next == ':' {
				b.WriteString(zeroWidthSpace)
			}
		case ':':
			if strings.HasPrefix(value[i+1:], "//") && precededByURLScheme(value[:i]) {
				b.WriteString(zeroWidthSpace)
			}
		case 'w', 'W':
			if len(value)-i >= 4 && strings.EqualFold(value[i:i+4], "www.") {
				b.WriteString(value[i+1 : i+3])
				b.WriteString(zeroWidthSpace)
				i += 2
			}
		}
	}
	return b.String()
}

func MarkdownCodeSpan(value string) string {
	value = strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ").Replace(value)
	longest, current := 0, 0
	for i := 0; i < len(value); i++ {
		if value[i] == '`' {
			current++
			longest = max(longest, current)
			continue
		}
		current = 0
	}
	fence := strings.Repeat("`", longest+1)
	if strings.HasPrefix(value, "`") || strings.HasSuffix(value, "`") {
		value = " " + value + " "
	}
	return fence + value + fence
}

func precededByURLScheme(prefix string) bool {
	for i := len(prefix) - 1; i >= 0; i-- {
		c := prefix[i]
		if isASCIILetter(c) {
			return true
		}
		if (c >= '0' && c <= '9') || c == '+' || c == '.' || c == '-' {
			continue
		}
		return false
	}
	return false
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
