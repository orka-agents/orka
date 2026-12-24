package security

import (
	"path"
	"slices"
	"strings"
)

type shellWord struct {
	value string
	raw   string
}

func splitDirectCommand(command string) ([]shellWord, bool) {
	var words []shellWord
	var value, raw strings.Builder
	var quote rune
	flush := func() {
		if raw.Len() > 0 {
			words = append(words, shellWord{value: value.String(), raw: raw.String()})
			value.Reset()
			raw.Reset()
		}
	}
	for _, char := range strings.TrimSpace(command) {
		if quote == 0 && (char == ' ' || char == '\t') {
			flush()
			continue
		}
		switch {
		case quote == '\'' && char != '\'':
			value.WriteRune(char)
		case strings.ContainsRune("$`\\", char):
			return nil, false
		case quote != 0 && char == quote:
			quote = 0
		case quote != 0:
			value.WriteRune(char)
		case strings.ContainsRune(";|&<>()#\r\n", char):
			return nil, false
		case char == '\'' || char == '"':
			quote = char
		default:
			value.WriteRune(char)
		}
		raw.WriteRune(char)
	}
	if quote != 0 {
		return nil, false
	}
	flush()
	return words, len(words) > 0
}

func directTestHarness(command string) string {
	harness, _, _ := parseDirectTest(command)
	return harness
}

func parseDirectTest(command string) (harness string, words []shellWord, args int) {
	words, ok := splitDirectCommand(command)
	if !ok {
		return "", nil, 0
	}
	at := 0
	for at < len(words) && isEnvAssignment(words[at].value) {
		at++
	}
	if at == len(words) {
		return "", nil, 0
	}
	name := path.Base(words[at].value)
	at++
	next := func(want ...string) bool { return at < len(words) && slices.Contains(want, words[at].value) }
	switch name {
	case "pytest":
		return PoCHarnessPytest, words, at
	case "python", "python3":
		for next("-B", "-I", "-s", "-u") {
			at++
		}
		if next("-m") && at+1 < len(words) && words[at+1].value == "pytest" {
			return PoCHarnessPytest, words, at + 2
		}
	case "go":
		if next("-C", "--C") {
			at += 2
		} else if at < len(words) && (strings.HasPrefix(words[at].value, "-C=") || strings.HasPrefix(words[at].value, "--C=")) {
			at++
		}
		if next(verificationTestSubcommand) {
			return PoCHarnessGoTest, words, at + 1
		}
	case "cargo":
		if at < len(words) && strings.HasPrefix(words[at].value, "+") {
			at++
		}
		for next("--offline", "--locked", "--frozen", "-q", "--quiet", "-v", "--verbose") {
			at++
		}
		if next(verificationTestSubcommand, "t") {
			return PoCHarnessCargoTest, words, at + 1
		}
	}
	return "", nil, 0
}

func joinShellWords(words []shellWord) string {
	raw := make([]string, len(words))
	for i, word := range words {
		raw[i] = word.raw
	}
	return strings.Join(raw, " ")
}

func isEnvAssignment(word string) bool {
	name, _, ok := strings.Cut(word, "=")
	return ok && name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz_0123456789") == ""
}

func CommandEmitsGoTestJSON(command string) bool {
	return strings.Contains(command, "-json") && (strings.Contains(command, "go test") || directTestHarness(command) == PoCHarnessGoTest)
}

func WithReadonlyGoModules(command string) string {
	harness, words, args := parseDirectTest(command)
	if harness != PoCHarnessGoTest {
		return command
	}
	changed := false
	for i := args; i < len(words) && words[i].value != "-args" && words[i].value != "--args"; i++ {
		isValue := slices.Contains([]string{"-run", "--run", "-skip", "--skip", "-bench", "--bench"}, words[i-1].value)
		if !isValue && (words[i].value == "-mod=vendor" || words[i].value == "--mod=vendor") {
			words[i].raw, changed = "-mod=readonly", true
		}
	}
	if !changed {
		return command
	}
	return joinShellWords(words)
}

func WithGoTestJSON(command string) string {
	harness, words, args := parseDirectTest(command)
	if harness != PoCHarnessGoTest || slices.ContainsFunc(words[args:], func(word shellWord) bool {
		name, _, _ := strings.Cut(strings.TrimLeft(word.value, "-"), "=")
		return strings.HasPrefix(word.value, "-") && slices.Contains([]string{"json", "c", "list", "args"}, name)
	}) {
		return command
	}
	return joinShellWords(slices.Insert(words, args, shellWord{raw: "-json"}))
}
