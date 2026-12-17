package dockerfilecheck

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

var (
	parserDirective = regexp.MustCompile(`(?i)^#\s*(syntax|escape|check)\s*=\s*(.+)$`)
	wordPattern     = regexp.MustCompile(`(?:[^\s"'\\]+|"(?:[^"\\]|\\.)*"|'[^']*'|\\.)+`)
	heredocPattern  = regexp.MustCompile(`^\d*<<(-?)([^<]+)$`)
	delimiterParts  = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|'[^']*'|\\.`)
)

type Instruction struct {
	Line int
	Name string
	Args string
}

type heredoc struct {
	end       string
	stripTabs bool
}

func Parse(lines []string) ([]Instruction, error) {
	var instructions []Instruction
	var current strings.Builder
	var pending []heredoc
	start := 0
	escape := byte('\\')
	inHeader := true
	for index, raw := range lines {
		line := strings.TrimSuffix(raw, "\r")
		if len(pending) > 0 {
			if pending[0].stripTabs {
				line = strings.TrimLeft(line, "\t")
			}
			if line == pending[0].end {
				pending = pending[1:]
			}
			continue
		}

		trimmed := strings.TrimSpace(line)
		if inHeader {
			if directive := parserDirective.FindStringSubmatch(trimmed); directive != nil {
				if strings.EqualFold(directive[1], "escape") {
					if directive[2] != "`" && directive[2] != `\` {
						return nil, fmt.Errorf("line %d: invalid escape directive %q", index+1, directive[2])
					}
					escape = directive[2][0]
				}
				continue
			}
			inHeader = false
		}
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if start == 0 {
			start = index + 1
			line = strings.TrimLeft(line, " \t")
		}
		line = strings.TrimRight(line, " \t")
		if continues(line, escape) {
			current.WriteString(line[:len(line)-1])
			continue
		}
		current.WriteString(line)
		name, args := splitInstruction(current.String())
		instructions = append(instructions, Instruction{Line: start, Name: name, Args: args})
		pending = heredocs(name, args)
		current.Reset()
		start = 0
	}
	if len(pending) > 0 {
		return nil, fmt.Errorf("line %d: unterminated heredoc %q", instructions[len(instructions)-1].Line, pending[0].end)
	}
	if start != 0 {
		return nil, fmt.Errorf("line %d: unterminated instruction continuation", start)
	}
	return instructions, nil
}

func splitInstruction(line string) (string, string) {
	if space := strings.IndexAny(line, " \t"); space >= 0 {
		return strings.ToUpper(line[:space]), strings.TrimSpace(line[space:])
	}
	return strings.ToUpper(line), ""
}

func continues(line string, escape byte) bool {
	end := len(line)
	for end > 0 && line[end-1] == escape {
		end--
	}
	return (len(line)-end)%2 != 0
}

func heredocs(name, args string) []heredoc {
	if name == "ONBUILD" {
		name, args = splitInstruction(args)
	}
	if (name != "RUN" && name != "COPY" && name != "ADD") || !strings.Contains(args, "<<") {
		return nil
	}
	for strings.HasPrefix(args, "--") {
		_, args = splitInstruction(args)
	}
	if strings.HasPrefix(args, "[") && json.Valid([]byte(args)) {
		return nil
	}

	var docs []heredoc
	for _, word := range wordPattern.FindAllString(args, -1) {
		match := heredocPattern.FindStringSubmatch(word)
		if match == nil {
			continue
		}
		end := delimiterParts.ReplaceAllStringFunc(match[2], func(part string) string {
			if part[0] == '\\' {
				return part[1:]
			}
			return part[1 : len(part)-1]
		})
		docs = append(docs, heredoc{end: end, stripTabs: match[1] == "-"})
	}
	return docs
}
