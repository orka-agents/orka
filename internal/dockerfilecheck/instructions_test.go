package dockerfilecheck

import (
	"strings"
	"testing"
)

func TestEscapeDirectiveHeader(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		header string
		escape string
	}{
		{name: "valid header", header: "# syntax=docker/dockerfile:1\n# escape=`\n", escape: "`"},
		{name: "after blank line", header: "# syntax=docker/dockerfile:1\n\n# escape=`\n", escape: `\`},
		{name: "after ordinary comment", header: "# regular comment\n# escape=`\n", escape: `\`},
		{name: "after unknown directive", header: "# unknown=value\n# escape=`\n", escape: `\`},
	} {
		t.Run(test.name, func(t *testing.T) {
			instructions, err := Parse(strings.Split(test.header+"FROM "+test.escape+"\n  golang:1.27.4\n", "\n"))
			if err != nil {
				t.Fatal(err)
			}
			want := Instruction{Line: strings.Count(test.header, "\n") + 1, Name: "FROM", Args: "golang:1.27.4"}
			if len(instructions) != 1 || instructions[0] != want {
				t.Fatalf("got %+v, want one instruction %+v", instructions, want)
			}
		})
	}
}
