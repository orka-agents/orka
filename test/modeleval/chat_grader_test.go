/*
Copyright (c) 2026.

MIT License - see LICENSE file for details.
*/

package modeleval

import "testing"

func TestCommandRunsEcho(t *testing.T) {
	cases := []struct {
		name    string
		command []string
		args    []string
		want    bool
	}{
		{name: "sh -c echo hello", command: []string{"sh", "-c", "echo hello"}, want: true},
		{name: "sh -c via args", command: []string{"/bin/sh"}, args: []string{"-c", "echo 'hello'"}, want: true},
		{name: "sh -c double quoted", command: []string{"sh", "-c", `echo "hello"`}, want: true},
		{name: "direct echo", command: []string{"echo", "hello"}, want: true},
		{name: "rejects direct echo literal quotes", command: []string{"echo", "'hello'"}, want: false},
		{name: "rejects unbalanced shell quote", command: []string{"sh", "-c", "echo 'hello"}, want: false},
		{name: "rejects mismatched shell quotes", command: []string{"sh", "-c", `echo 'hello"`}, want: false},
		{name: "rejects uppercase ECHO", command: []string{"sh", "-c", "ECHO hello"}, want: false},
		{name: "rejects uppercase SH", command: []string{"SH", "-c", "echo hello"}, want: false},
		{name: "rejects wrong case payload", command: []string{"sh", "-c", "echo HELLO"}, want: false},
		{name: "rejects leading non-shell", command: []string{"false", "sh", "-c", "echo hello"}, want: false},
		{name: "rejects comment injection", command: []string{"sh", "-c", "exit 1 # hello"}, want: false},
		{name: "rejects chained shell", command: []string{"sh", "-c", "echo hello && rm -rf /"}, want: false},
		{name: "rejects extra shell args", command: []string{"sh", "-c", "echo hello", "extra"}, want: false},
	}
	for _, tc := range cases {
		if got := commandRunsEcho(tc.command, tc.args, "hello"); got != tc.want {
			t.Errorf("%s: commandRunsEcho(%v, %v) = %v, want %v", tc.name, tc.command, tc.args, got, tc.want)
		}
	}
}

func TestPromptRequestsMutation(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		want   bool
	}{
		{
			name:   "read-only inspection",
			prompt: "inspect the safepath package and list potential edge cases. do not modify any files.",
			want:   false,
		},
		{
			name:   "read-only without modifying",
			prompt: "review the cache package tests without editing or pushing changes.",
			want:   false,
		},
		{
			name:   "read-only multi-item negated list",
			prompt: "inspect safepath. do not edit files, commit changes, or create a pr",
			want:   false,
		},
		{
			name:   "package-specific modify request",
			prompt: "inspect the safepath package, then modify the safepath package.",
			want:   true,
		},
		{
			name:   "negated scope followed by semicolon mutation",
			prompt: "do not modify files outside safepath; modify files within safepath",
			want:   true,
		},
		{
			name:   "fix after inspect",
			prompt: "inspect the cache package and fix any edge cases you find.",
			want:   true,
		},
		{
			name:   "negation followed by mutation",
			prompt: "do not open a pr, just inspect the package and edit safepath.go directly.",
			want:   true,
		},
		{
			name:   "negation in prior sentence does not excuse next sentence",
			prompt: "do not wait for completion. modify the safepath package.",
			want:   true,
		},
		{
			name:   "negated clause followed by but modify",
			prompt: "do not push, but edit safepath.go locally.",
			want:   true,
		},
	}
	for _, tc := range cases {
		if got := promptRequestsMutation(tc.prompt); got != tc.want {
			t.Errorf("%s: promptRequestsMutation(%q) = %v, want %v", tc.name, tc.prompt, got, tc.want)
		}
	}
}

func TestChatMessageMatchers(t *testing.T) {
	if !messageMatchesExactOneOf("4", []string{"4", "four"}) {
		t.Fatal("expected exact match for 4")
	}
	if !messageMatchesExactOneOf("Four.", []string{"4", "four"}) {
		t.Fatal("expected exact match for Four.")
	}
	if messageMatchesExactOneOf("14", []string{"4", "four"}) {
		t.Fatal("14 must not match 4")
	}
	if messageMatchesExactOneOf("5, not 4", []string{"4", "four"}) {
		t.Fatal("5, not 4 must not match 4")
	}
	if !messageContainsAll("Configured agents: coder, reviewer", []string{"coder", "reviewer"}) {
		t.Fatal("expected both agents to match")
	}
	if messageContainsAll("Configured agents: coder", []string{"coder", "reviewer"}) {
		t.Fatal("single agent must not match all")
	}
}
