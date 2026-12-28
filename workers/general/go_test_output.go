/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

const (
	goTestOutputMaxLineBytes    = 1 << 20
	goTestOutputMaxPerTestBytes = 8 << 10
	goTestOutputMaxHeldBytes    = 16 << 20
)

type goTestEvent struct {
	Action      string `json:"Action"`
	Package     string `json:"Package,omitempty"`
	ImportPath  string `json:"ImportPath,omitempty"`
	Test        string `json:"Test,omitempty"`
	Output      string `json:"Output,omitempty"`
	FailedBuild string `json:"FailedBuild,omitempty"`
}

type goTestID struct {
	pkg  string
	test string
}

type goTestHeldOutput struct {
	lines []string
	bytes int
}

func isGoTestCrashHeader(output string) bool {
	return strings.HasPrefix(output, "panic: ") || strings.HasPrefix(output, "fatal error: ")
}

type goTestOutputCompactor struct {
	out     io.Writer
	pending []byte
	raw     bool
	held    map[goTestID]*goTestHeldOutput
	order   map[string][]string
	bytes   int
	err     error
}

func newGoTestOutputCompactor(out io.Writer) *goTestOutputCompactor {
	return &goTestOutputCompactor{out: out, held: map[goTestID]*goTestHeldOutput{}, order: map[string][]string{}}
}

func (c *goTestOutputCompactor) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 && c.err == nil {
		newline := bytes.IndexByte(p, '\n')
		if newline < 0 {
			c.pending = append(c.pending, p...)
			if c.raw || len(c.pending) > goTestOutputMaxLineBytes {
				c.raw = true
				c.emit(c.pending)
				c.pending = c.pending[:0]
			}
			break
		}
		c.pending = append(c.pending, p[:newline+1]...)
		if c.raw {
			c.emit(c.pending)
			c.raw = false
		} else {
			c.line(c.pending)
		}
		c.pending = c.pending[:0]
		p = p[newline+1:]
	}
	return written, c.err
}

func (c *goTestOutputCompactor) Close() error {
	if len(c.pending) > 0 {
		c.line(c.pending)
		c.pending = nil
	}
	return c.err
}

func (c *goTestOutputCompactor) emit(line []byte) {
	if c.err == nil {
		_, c.err = c.out.Write(line)
	}
}

func (c *goTestOutputCompactor) emitEvent(event goTestEvent) {
	encoded, err := json.Marshal(event)
	if err != nil {
		c.err = err
		return
	}
	c.emit(append(encoded, '\n'))
}

func (c *goTestOutputCompactor) line(line []byte) {
	var event goTestEvent
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &event) != nil {
		c.emit(line)
		return
	}
	id := goTestID{pkg: event.Package, test: event.Test}
	switch event.Action {
	case "pause", "cont":
		return
	case "run":
		c.hold(id)
	case "output":
		if event.Test != "" && !isGoTestCrashHeader(event.Output) {
			c.append(id, event.Output)
			return
		}
	case "pass", "skip":
		if event.Test != "" {
			c.release(id)
		}
	case "fail":
		if event.Test != "" {
			c.flush(id)
		} else {
			for _, test := range c.order[event.Package] {
				c.flush(goTestID{pkg: event.Package, test: test})
			}
		}
	case "start", "bench", "build-output", "build-fail":
	default:
		c.emit(line)
		return
	}
	if event.Test == "" && (event.Action == "pass" || event.Action == "skip" || event.Action == "fail") {
		for _, test := range c.order[event.Package] {
			c.release(goTestID{pkg: event.Package, test: test})
		}
		delete(c.order, event.Package)
	}
	c.emitEvent(event)
}

func (c *goTestOutputCompactor) hold(id goTestID) *goTestHeldOutput {
	held, ok := c.held[id]
	if !ok {
		held = &goTestHeldOutput{}
		c.held[id] = held
		c.order[id.pkg] = append(c.order[id.pkg], id.test)
	}
	return held
}

func (c *goTestOutputCompactor) append(id goTestID, output string) {
	held := c.hold(id)
	if len(output) > goTestOutputMaxPerTestBytes {
		output = strings.Clone(strings.ToValidUTF8(output[len(output)-goTestOutputMaxPerTestBytes:], ""))
	}
	held.lines = append(held.lines, output)
	held.bytes += len(output)
	c.bytes += len(output)
	for len(held.lines) > 0 && (held.bytes > goTestOutputMaxPerTestBytes || c.bytes > goTestOutputMaxHeldBytes) {
		dropped := len(held.lines[0])
		held.lines[0] = ""
		held.lines = held.lines[1:]
		held.bytes -= dropped
		c.bytes -= dropped
	}
}

func (c *goTestOutputCompactor) release(id goTestID) {
	if held, ok := c.held[id]; ok {
		c.bytes -= held.bytes
		delete(c.held, id)
	}
}

func (c *goTestOutputCompactor) flush(id goTestID) {
	held, ok := c.held[id]
	if !ok {
		return
	}
	for _, output := range held.lines {
		c.emitEvent(goTestEvent{Action: "output", Package: id.pkg, Test: id.test, Output: output})
	}
	c.release(id)
}
