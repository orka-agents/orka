package gateway

import (
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/gateway/protocol"
	"github.com/stretchr/testify/require"
)

func TestCheckedReplyAllowsEverydayText(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"status":            "The rollout finished at 14:05 and all 12 pods are healthy.",
		"list":              "Hi Sam,\n\n- build passed\n- 3 tests were skipped\n\nShould I retry?",
		"light formatting":  "**Summary**\n1. Check `go test ./...`\n2. Restart the `web` pod",
		"tabs":              "Name\tState\nweb\tready",
		"address and link":  "Email support@example.com or read https://example.com/docs/setup?page=2&sort=asc#step-1.",
		"link with handle":  "Read https://example.com/@writer/post-1 for background.",
		"comparison":        "Two lunches @ $9, and 3 < 5 but 7 > 6.",
		"entities":          "Tom &amp; Ana agree that 5 &lt; 6.",
		"versions":          "Pin react@latest and actions/checkout@v4.",
		"placeholders":      "Run `kubectl logs <pod> -n <namespace>`, which returns List<String>.",
		"languages":         "Großartig, das hat geklappt. ¿Todo bien? 进展顺利，谢谢！",
		"emoji":             "\U0001F469\u200d\U0001F4BB shipped it \u2764\ufe0f 1\ufe0f\u20e3",
		"joining script":    "می\u200cخواهم",
		"web paths":         "Open https://example.com/home/welcome or call GET /users/42.",
		"generic paths":     "Replace /home/<user> and edit ~/.config/tool.",
		"credential topics": "The token count rose 4%, the password policy changed and the secret to good soup is time.",
		"hyphenated words":  "The risk-assessment and task-scheduler notes are ready.",
		"divider":           "First part.\n-----\nBegin with the smaller change.",
		"ASCII limit":       strings.Repeat("a", checkedReplyMaxBytes),
		"multibyte limit":   strings.Repeat("é", checkedReplyMaxBytes/2),
		"repeated at":       strings.Repeat("@ ", checkedReplyMaxBytes/2),
		"repeated angle":    strings.Repeat("<", checkedReplyMaxBytes),
		"repeated bracket":  strings.Repeat("[", checkedReplyMaxBytes),
		"repeated entity":   strings.Repeat("&", checkedReplyMaxBytes),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.True(t, checkedReplyAllowed(text))
			require.Equal(t, strings.TrimSpace(text), protocol.SanitizeMessage(text, 0), "sanitization must not alter a checked reply")
		})
	}
}

func TestCheckedReplyRefusesInvalidText(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"empty":                       "",
		"whitespace":                  " \n\t",
		"no-break space":              "\u00a0",
		"invalid UTF-8":               "done\xff",
		"over ASCII limit":            strings.Repeat("a", checkedReplyMaxBytes+1),
		"over multibyte limit":        strings.Repeat("é", checkedReplyMaxBytes/2) + "a",
		"far over limit":              strings.Repeat("@a", 1<<20),
		"null":                        "do\x00ne",
		"terminal escape":             "\x1b[31mdone",
		"carriage return":             "safe\rdone",
		"C1 control":                  "do\u0085ne",
		"zero width space":            "do\u200bne",
		"right-to-left override":      "do\u202ene",
		"directional isolate":         "do\u2066ne",
		"byte order mark":             "\ufeffdone",
		"soft hyphen":                 "do\u00adne",
		"line separator":              "do\u2028ne",
		"filler":                      "do\u3164ne",
		"blank braille":               "do\u2800ne",
		"tag character":               "done\U000E0041",
		"private use":                 "done\ue000",
		"joiner between letters":      "do\u200dne",
		"non-joiner between letters":  "do\u200cne",
		"selector after letter":       "do\ufe0fne",
		"repeated variation selector": "\u2764\ufe0f\ufe0f",
		"encoded invisible":           "do&#8203;ne",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, checkedReplyAllowed(text))
		})
	}
}

func TestCheckedReplyRefusesMentionsAndMarkup(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"here":                "@here the build is done",
		"channel":             "Please look, @Channel",
		"everyone":            "Hello @everyone!",
		"all":                 "Done (@all)",
		"emphasized":          "_@here_",
		"attached":            "hi@everyone",
		"broadcast in link":   "https://example.com/@here",
		"person":              "Thanks @sample-user",
		"bracketed person":    "Thanks @[Sample User]",
		"no spaces":           "请@所有人查看",
		"fullwidth":           "\uff20here",
		"small at":            "\ufe6bhere",
		"named entity":        "&commat;here",
		"numeric entity":      "&#64;channel",
		"repeated":            strings.Repeat("@a", checkedReplyMaxBytes/2),
		"Slack broadcast":     "<!here> done",
		"Slack group":         "<!subteam^S00000000>",
		"Slack person":        "<@U00000000>",
		"Slack channel":       "<#C00000000|general>",
		"Slack escaped":       "&lt;!channel&gt;",
		"Slack labelled link": "<https://example.com|report>",
		"Teams mention":       "<at>Sample</at>",
		"Teams mention ID":    `<at id="0">Sample</at>`,
		"Teams attachment":    `<attachment id="1"></attachment>`,
		"HTML image":          "<img src=x>",
		"HTML break":          "one<br/>two",
		"labelled link":       "[report](https://example.com)",
		"scheme-less link":    "[report](//example.com)",
		"image":               "![chart](https://example.com/x.png)",
		"image reference":     "![chart][one]",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, checkedReplyAllowed(text))
		})
	}
}

func TestCheckedReplyRefusesCredentialShapes(t *testing.T) {
	t.Parallel()
	value := strings.Repeat("A1b2", 9)
	prefix := "gh" + "p_"
	for name, text := range map[string]string{
		"prefixed token":        "Use " + prefix + value,
		"wrapped token":         "Use " + prefix + "A1b2\n" + value,
		"assignment":            "password=" + "sample-value",
		"fullwidth assignment":  "password\uff1d" + "sample-value",
		"entity assignment":     "password&#61;" + "sample-value",
		"natural language":      "The password is " + "sample-value",
		"header":                "Authorization: Bearer " + value,
		"header no-break space": "Authorization:\u00a0Bearer\u00a0" + value,
		"cookie":                "Set-Cookie: session=" + value,
		"signed token":          "eyJ" + value + "." + value + "." + value,
		"private key":           "-----BEGIN " + "PRIVATE KEY-----\n" + value,
		"signed link":           "https://example.com/object?sig=" + value,
		"link user info":        "https://user:" + "sample@example.com/project",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, checkedReplyAllowed(text))
		})
	}
}

func TestCheckedReplyRefusesHomePaths(t *testing.T) {
	t.Parallel()
	for name, text := range map[string]string{
		"macOS":             "Saved to /Users/sample/project",
		"Linux":             "Saved to `/home/sample/project`",
		"start of text":     "/home/sample",
		"root":              "Saved to (/root/.config/tool)",
		"var home":          "/var/home/sample/project",
		"mounted volume":    "/Volumes/Backup/Users/sample",
		"file link":         "file:///Users/sample/report",
		"localhost link":    "file://localhost/home/sample/report",
		"Windows":           `C:\Users\Sample\report`,
		"Windows escaped":   `C:\\Users\\Sample\\report`,
		"Windows slashes":   "c:/users/Sample/report",
		"Windows subsystem": "/mnt/c/Users/Sample/report",
		"network share":     `\\host\Linux\home\sample`,
		"entity":            "&#47;home&#47;sample",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require.False(t, checkedReplyAllowed(text))
		})
	}
}
