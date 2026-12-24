package security

import (
	"slices"
	"strings"
	"unicode"
)

func splitDirectCommand(command string) ([]string, bool) {
	var words []string
	var word strings.Builder
	var quote rune
	inWord := false
	for _, char := range strings.TrimSpace(command) {
		switch {
		case quote == '\'' && char != '\'':
			word.WriteRune(char)
		case strings.ContainsRune("$`\\", char):
			return nil, false
		case quote != 0 && char == quote:
			quote = 0
		case quote != 0:
			word.WriteRune(char)
		case strings.ContainsRune(";|&<>()#\r\n", char):
			return nil, false
		case char == '\'' || char == '"':
			quote, inWord = char, true
		case char == ' ' || char == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(char)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, false
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, len(words) > 0
}

func directTestHarness(command string) string {
	words, ok := splitDirectCommand(command)
	if !ok {
		return ""
	}
	for len(words) > 0 && isEnvAssignment(words[0]) {
		words = words[1:]
	}
	if len(words) == 0 {
		return ""
	}
	name, args := words[0][strings.LastIndex(words[0], "/")+1:], words[1:]
	switch {
	case name == "pytest":
		return PoCHarnessPytest
	case (name == "python" || name == "python3") && len(args) > 1 && args[0] == "-m" && args[1] == "pytest":
		return PoCHarnessPytest
	case name == "go":
		if len(args) > 2 && args[0] == "-C" {
			args = args[2:]
		}
		if len(args) > 0 && args[0] == verificationTestSubcommand {
			return PoCHarnessGoTest
		}
	case name == "cargo":
		if len(args) > 0 && strings.HasPrefix(args[0], "+") {
			args = args[1:]
		}
		if len(args) > 0 && (args[0] == verificationTestSubcommand || args[0] == "t") {
			return PoCHarnessCargoTest
		}
	}
	return ""
}

func isEnvAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	return ok && name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_0123456789") == ""
}

func CommandEmitsGoTestJSON(command string) bool {
	return strings.Contains(command, "-json") && (strings.Contains(command, "go test") || directTestHarness(command) == PoCHarnessGoTest)
}

func WithReadonlyGoModules(command string) string {
	words, ok := splitDirectCommand(command)
	if !ok || len(words) < 2 || words[0] != "go" || words[1] != verificationTestSubcommand {
		return command
	}
	changed := false
	for i, word := range words {
		if word == "-args" || word == "--args" {
			break
		}
		isValue := i > 0 && slices.Contains([]string{"-run", "--run", "-skip", "--skip", "-bench", "--bench"}, words[i-1])
		if !isValue && (word == "-mod=vendor" || word == "--mod=vendor") {
			words[i], changed = "-mod=readonly", true
		}
	}
	if !changed {
		return command
	}
	for i, word := range words {
		if word == "" || strings.ContainsFunc(word, func(char rune) bool {
			return !unicode.IsLetter(char) && !unicode.IsDigit(char) && !strings.ContainsRune("_@%+=:,./-", char)
		}) {
			words[i] = "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'"
		}
	}
	return strings.Join(words, " ")
}

func WithGoTestJSON(command string) string {
	words, ok := splitDirectCommand(command)
	rest, prefixed := strings.CutPrefix(strings.TrimSpace(command), "go test")
	if !ok || !prefixed || len(words) < 2 || words[1] != verificationTestSubcommand {
		return command
	}
	if slices.ContainsFunc(words[2:], func(word string) bool {
		name, _, _ := strings.Cut(strings.TrimLeft(word, "-"), "=")
		return strings.HasPrefix(word, "-") && slices.Contains([]string{"json", "c", "list", "args"}, name)
	}) {
		return command
	}
	return "go test -json" + rest
}
