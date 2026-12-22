/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package cargoworkspace

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type memberRuneRange struct{ first, last rune }

type memberToken struct {
	anyRun  bool
	negated bool
	ranges  []memberRuneRange
}

func (t memberToken) matches(r rune) bool {
	in := slices.ContainsFunc(t.ranges, func(set memberRuneRange) bool { return set.first <= r && r <= set.last })
	return in != t.negated
}

type memberSegment struct {
	recursive bool
	tokens    []memberToken
}

func parseMemberSegment(segment string) (memberSegment, error) {
	if segment == "**" {
		return memberSegment{recursive: true}, nil
	}
	if strings.Contains(segment, "**") {
		return memberSegment{}, fmt.Errorf("%q must be a whole path component to use **", segment)
	}
	var tokens []memberToken
	runes := []rune(segment)
	for i := 0; i < len(runes); i++ {
		switch runes[i] {
		case '*':
			tokens = append(tokens, memberToken{anyRun: true})
		case '?':
			tokens = append(tokens, memberToken{negated: true})
		case '[':
			token := memberToken{}
			start := i + 1
			if start < len(runes) && runes[start] == '!' {
				token.negated = true
				start++
			}
			end := start + 1
			for end < len(runes) && runes[end] != ']' {
				end++
			}
			if end >= len(runes) {
				return memberSegment{}, fmt.Errorf("%q has an unclosed character class", segment)
			}
			for j := start; j < end; j++ {
				if j+2 < end && runes[j+1] == '-' {
					token.ranges = append(token.ranges, memberRuneRange{runes[j], runes[j+2]})
					j += 2
					continue
				}
				token.ranges = append(token.ranges, memberRuneRange{runes[j], runes[j]})
			}
			tokens = append(tokens, token)
			i = end
		default:
			tokens = append(tokens, memberToken{ranges: []memberRuneRange{{runes[i], runes[i]}}})
		}
	}
	return memberSegment{tokens: tokens}, nil
}

func (s memberSegment) matches(name string) bool {
	runes := []rune(name)
	reachable := make([]bool, len(runes)+1)
	reachable[0] = true
	for _, token := range s.tokens {
		next := make([]bool, len(runes)+1)
		for i, ok := range reachable {
			if token.anyRun {
				next[i] = ok || (i > 0 && next[i-1])
			} else if ok && i < len(runes) && token.matches(runes[i]) {
				next[i+1] = true
			}
		}
		reachable = next
	}
	return reachable[len(runes)]
}

type memberWalkState struct {
	dir     string
	segment int
}

type memberWalk struct {
	segments []memberSegment
	seen     map[memberWalkState]bool
	visit    func(dir string) error
}

func (w memberWalk) from(dir string, index int) error {
	state := memberWalkState{dir, index}
	if w.seen[state] {
		return nil
	}
	w.seen[state] = true
	if index == len(w.segments) {
		return w.visit(dir)
	}
	segment := w.segments[index]
	if segment.recursive {
		if err := w.from(dir, index+1); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		next := index + 1
		if segment.recursive {
			next = index
		} else if !segment.matches(entry.Name()) {
			continue
		}
		if err := w.from(filepath.Join(dir, entry.Name()), next); err != nil {
			return err
		}
	}
	return nil
}
