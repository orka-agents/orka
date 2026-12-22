package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/orka-agents/orka/internal/cli/client"
)

const (
	teammateWikiTestPrivate  = "Private-Answer"
	teammateWikiTestQuestion = "Private-Question"
	teammateWikiTestReply    = `{"audience":"platform","page":"inbox.md","base":"empty","text":"# Inbox\n\n\tPrivate-Answer café"}`
	teammateWikiTestExport   = `{"namespace":"team","teammate":"installation","uid":"uid-1","message":"m-2",` +
		`"audience":"platform","page":"inbox.md","base":"empty","text":"# Inbox\n\n\tPrivate-Answer café"}`
)

func teammateWikiMessage(id, text string) client.TeammateMessage {
	return client.TeammateMessage{
		ID: id, EntryID: "entry-1", Order: 3, Epoch: 1, Kind: teammateWikiReplyKind, Role: teammateWikiReplyRole, Text: text,
	}
}

func teammateWikiInput() client.TeammateMessage {
	return client.TeammateMessage{
		ID: "m-1", EntryID: "entry-1", Order: 2, Epoch: 1,
		Kind: teammateWikiInputKind, Role: teammateWikiInputRole, Text: teammateWikiTestQuestion,
	}
}

func changeTeammateWikiMessage(message client.TeammateMessage, change func(*client.TeammateMessage)) client.TeammateMessage {
	change(&message)
	return message
}

func newTeammateWikiPagedServer(t *testing.T, pages ...[]client.TeammateMessage) *teammateServer {
	t.Helper()
	return newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != teammateTestPath+"/messages" {
			return false
		}
		index := 0
		if after := r.URL.Query().Get("after"); after != "" {
			index = 1 + slices.IndexFunc(pages, func(page []client.TeammateMessage) bool { return page[len(page)-1].ID == after })
		}
		page := client.TeammateMessagePage{Messages: pages[index]}
		if index < len(pages)-1 {
			page.Next = page.Messages[len(page.Messages)-1].ID
		}
		_ = json.NewEncoder(w).Encode(page)
		return true
	})
}

func newTeammateWikiServer(t *testing.T, messages ...client.TeammateMessage) *teammateServer {
	t.Helper()
	return newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != teammateTestPath+"/messages" {
			return false
		}
		_ = json.NewEncoder(w).Encode(client.TeammateMessagePage{Messages: messages})
		return true
	})
}

func (s *teammateServer) runWiki(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	return s.run(t, "", append([]string{"wiki-proposal", "installation", "--uid", "uid-1", "--message", "m-2"}, args...)...)
}

func teammateWikiTestDigest() string {
	sum := sha256.Sum256([]byte(teammateWikiTestExport))
	return hex.EncodeToString(sum[:])
}

func TestTeammateWikiProposalPreviewsThenReleasesExactBytes(t *testing.T) {
	other := changeTeammateWikiMessage(teammateWikiMessage("m-0", "Other-Private"), func(message *client.TeammateMessage) {
		message.EntryID, message.Order = "entry-0", 1
	})
	server := newTeammateWikiServer(t, other, teammateWikiInput(), teammateWikiMessage("m-2", teammateWikiTestReply))
	digest := teammateWikiTestDigest()

	out, errOut, err := server.runWiki(t)
	require.NoError(t, err)
	require.Empty(t, errOut)
	for _, want := range []string{
		`Namespace: "team"`, `Teammate: "installation"`, `UID: "uid-1"`, `Message: "m-2"`,
		`Audience: "platform"`, `Page: "inbox.md"`, `Base: "empty"`,
		`  "# Inbox\n"` + "\n" + `  "\n"` + "\n" + `  "\tPrivate-Answer caf\u00e9"` + "\n",
		"SHA256: " + digest + "\n",
		"orka teammate wiki-proposal installation --namespace team --uid uid-1 --message m-2 --release " + digest,
	} {
		require.Contains(t, out, want)
	}
	require.NotContains(t, out, "Other-Private")
	require.NotContains(t, out, teammateWikiTestQuestion)
	require.False(t, json.Valid([]byte(out)))

	out, errOut, err = server.runWiki(t, "--release", digest)
	require.NoError(t, err)
	require.Equal(t, teammateWikiTestExport, out)
	require.Empty(t, errOut)

	calls := server.seen()
	require.Len(t, calls, 4)
	for i, call := range calls {
		require.Equal(t, http.MethodGet, call.method)
		if i%2 == 0 {
			require.Equal(t, teammateTestPath, call.path)
		} else {
			require.Equal(t, teammateTestPath+"/messages", call.path)
			require.Equal(t, "namespace=team&uid=uid-1", call.query)
		}
	}
}

func TestTeammateWikiProposalRefusesAChangedExport(t *testing.T) {
	digest := teammateWikiTestDigest()
	for name, tc := range map[string]struct {
		message client.TeammateMessage
		args    []string
	}{
		"text": {message: teammateWikiMessage("m-2", strings.Replace(teammateWikiTestReply, "# Inbox", "# Outbox", 1))},
		"page": {message: teammateWikiMessage("m-2", strings.Replace(teammateWikiTestReply, "inbox.md", "other.md", 1))},
		"message with the same text": {
			message: teammateWikiMessage("m-4", teammateWikiTestReply), args: []string{"--message", "m-4"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateWikiServer(t, teammateWikiInput(), tc.message)
			out, errOut, err := server.runWiki(t, append([]string{"--release", digest}, tc.args...)...)
			require.ErrorContains(t, err, "does not match --release")
			require.Empty(t, out)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
		})
	}
}

func TestTeammateWikiProposalRejectsReplies(t *testing.T) {
	replace := func(old, replacement string) string {
		return strings.Replace(teammateWikiTestReply, old, replacement, 1)
	}
	for name, tc := range map[string]struct{ reply, want string }{
		"prose":              {teammateWikiTestPrivate, "one JSON object"},
		"code fence":         {"```json\n" + teammateWikiTestReply + "\n```", "one JSON object"},
		"trailing object":    {teammateWikiTestReply + "{}", "one JSON object"},
		"trailing comma":     {strings.TrimSuffix(teammateWikiTestReply, "}") + ",}", "one JSON object"},
		"array":              {"[" + teammateWikiTestReply + "]", "one JSON object"},
		"null":               {"null", "one JSON object"},
		"oversized reply":    {teammateWikiTestReply + strings.Repeat(" ", teammateWikiReplyMaxBytes), "exceeds 65536 bytes"},
		"missing key":        {replace(`"base":"empty",`, ""), "must have the keys"},
		"extra key":          {replace(`"base"`, `"Private-Answer":"x","base"`), "unknown or repeated key"},
		"metadata key":       {replace(`"base"`, `"uid":"uid-2","base"`), "unknown or repeated key"},
		"repeated key":       {replace(`"base"`, `"page":"other.md","base"`), "unknown or repeated key"},
		"key case":           {replace(`"base"`, `"Base"`), "unknown or repeated key"},
		"null value":         {replace(`"empty"`, "null"), "must be a string"},
		"object value":       {replace(`"empty"`, `{"a":"b"}`), "must be a string"},
		"audience case":      {replace("platform", "Platform"), "audience must be"},
		"audience length":    {replace("platform", strings.Repeat("a", 49)), "audience must be"},
		"audience newline":   {replace("platform", `platform\n`), "audience must be"},
		"page traversal":     {replace("inbox.md", "../inbox.md"), "page must be"},
		"page extension":     {replace("inbox.md", "inbox.txt"), "page must be"},
		"page length":        {replace("inbox", strings.Repeat("a", 49)), "page must be"},
		"short base":         {replace(`"empty"`, `"abc123"`), "base must be"},
		"base case":          {replace(`"empty"`, `"`+strings.Repeat("A", 40)+`"`), "base must be"},
		"blank base":         {replace(`"empty"`, `""`), "base must be"},
		"blank text":         {`{"audience":"platform","page":"inbox.md","base":"empty","text":"  "}`, "text must be"},
		"empty text":         {`{"audience":"platform","page":"inbox.md","base":"empty","text":""}`, "text must be"},
		"text length":        {replace("# Inbox", strings.Repeat("x", teammateWikiTextMaxBytes)), "text must be"},
		"carriage return":    {replace("# Inbox", `\r`), "control, format or replacement"},
		"escape character":   {replace("# Inbox", `\u001b[31m`), "control, format or replacement"},
		"C1 control":         {replace("# Inbox", `\u0085`), "control, format or replacement"},
		"bidi override":      {replace("# Inbox", `\u202e`), "control, format or replacement"},
		"zero width space":   {replace("# Inbox", `\u200b`), "control, format or replacement"},
		"unpaired surrogate": {replace("# Inbox", `\ud800`), "control, format or replacement"},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateWikiServer(t, teammateWikiInput(), teammateWikiMessage("m-2", tc.reply))
			out, errOut, err := server.runWiki(t)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
		})
	}
}

func TestTeammateWikiProposalAcceptsTheLimits(t *testing.T) {
	audience := "a" + strings.Repeat("-", 47)
	base := strings.Repeat("0a", 20)
	text := strings.Repeat("é", teammateWikiTextMaxBytes/2)
	reply := fmt.Sprintf(" {\"text\":\"%s\",\"base\":%q,\"page\":%q,\"audience\":%q}\n",
		strings.Repeat(`é`, teammateWikiTextMaxBytes/2), base, audience+".md", audience)
	proposal, err := parseTeammateWikiProposal(reply)
	require.NoError(t, err)
	require.Equal(t, teammateWikiProposal{audience: audience, page: audience + ".md", base: base, text: text}, *proposal)
}

func TestTeammateWikiProposalPreviewEscapesUnusualText(t *testing.T) {
	reply := strings.Replace(teammateWikiTestReply, "# Inbox", `\u2028\ufe0f\u0430`, 1)
	server := newTeammateWikiServer(t, teammateWikiInput(), teammateWikiMessage("m-2", reply))
	out, _, err := server.runWiki(t)
	require.NoError(t, err)
	require.Contains(t, out, `"\u2028\ufe0f\u0430\n"`)
	for _, r := range out {
		require.True(t, r == '\n' || r >= ' ' && r <= '~')
	}
}

func TestTeammateWikiProposalSelectsOnlyOneReply(t *testing.T) {
	question := teammateWikiMessage("m-2", teammateWikiTestReply)
	question.Kind, question.Role = teammateWikiInputKind, teammateWikiInputRole
	otherRole := teammateWikiMessage("m-2", teammateWikiTestReply)
	otherRole.Role = teammateWikiInputRole
	otherKind := teammateWikiMessage("m-2", teammateWikiTestReply)
	otherKind.Kind = "wake"
	for name, tc := range map[string]struct {
		messages []client.TeammateMessage
		want     string
	}{
		"owner message": {[]client.TeammateMessage{question}, "not a reply"},
		"other role":    {[]client.TeammateMessage{otherRole}, "not a reply"},
		"other kind":    {[]client.TeammateMessage{otherKind}, "not a reply"},
		"absent":        {[]client.TeammateMessage{teammateWikiMessage("m-3", teammateWikiTestReply)}, "not in the retained conversation"},
		"empty":         {nil, "not in the retained conversation"},
		"ambiguous":     {[]client.TeammateMessage{teammateWikiMessage("m-2", teammateWikiTestReply), question}, "more than one message"},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateWikiServer(t, tc.messages...)
			out, errOut, err := server.runWiki(t)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
		})
	}
}

func TestTeammateWikiProposalFindsTheOwnerMessageAcrossPages(t *testing.T) {
	unrelated := func(id, entryID, kind, role string, order int64) client.TeammateMessage {
		return client.TeammateMessage{ID: id, EntryID: entryID, Order: order, Epoch: 1, Kind: kind, Role: role, Text: "Other-Private"}
	}
	reply := changeTeammateWikiMessage(teammateWikiMessage("m-2", teammateWikiTestReply), func(message *client.TeammateMessage) {
		message.Order = 7
	})
	server := newTeammateWikiPagedServer(t,
		[]client.TeammateMessage{unrelated("w-1", "entry-w", "wake", teammateWikiInputRole, 1), teammateWikiInput()},
		[]client.TeammateMessage{
			unrelated("w-2", "entry-w", teammateWikiReplyKind, teammateWikiReplyRole, 3),
			unrelated("e-1", "entry-e", "event", teammateWikiInputRole, 4),
		},
		[]client.TeammateMessage{
			unrelated("e-2", "entry-e", teammateWikiReplyKind, teammateWikiReplyRole, 5),
			unrelated("q-1", "entry-q", teammateWikiInputKind, teammateWikiInputRole, 6),
			reply,
			unrelated("q-2", "entry-q", teammateWikiReplyKind, teammateWikiReplyRole, 8),
		},
		[]client.TeammateMessage{unrelated("q-3", "entry-z", teammateWikiInputKind, teammateWikiInputRole, 9)},
	)
	digest := teammateWikiTestDigest()

	preview, errOut, err := server.runWiki(t)
	require.NoError(t, err)
	require.Contains(t, preview, "SHA256: "+digest+"\n")
	require.NotContains(t, preview+errOut, "Other-Private")
	require.NotContains(t, preview+errOut, teammateWikiTestQuestion)

	out, errOut, err := server.runWiki(t, "--release", digest)
	require.NoError(t, err)
	require.Equal(t, teammateWikiTestExport, out)
	require.Empty(t, errOut)
	calls := server.seen()
	require.Len(t, calls, 10)
	for _, i := range []int{4, 9} {
		require.Equal(t, "after=q-2&namespace=team&uid=uid-1", calls[i].query)
	}
}

func TestTeammateWikiProposalRequiresOneOwnerMessage(t *testing.T) {
	input, reply := teammateWikiInput(), teammateWikiMessage("m-2", teammateWikiTestReply)
	withID := func(message client.TeammateMessage, id string) client.TeammateMessage {
		message.ID = id
		return message
	}
	withKind := func(kind, role string) client.TeammateMessage {
		return changeTeammateWikiMessage(input, func(message *client.TeammateMessage) { message.Kind, message.Role = kind, role })
	}
	withEntry := func(message client.TeammateMessage, entryID string) client.TeammateMessage {
		message.EntryID = entryID
		return message
	}
	withEpoch := func(message client.TeammateMessage, epoch int64) client.TeammateMessage {
		message.Epoch = epoch
		return message
	}
	lateInput := changeTeammateWikiMessage(input, func(message *client.TeammateMessage) { message.Order = 4 })
	longEntry := strings.Repeat("e", 129)
	const (
		notOwner  = "does not answer a message from the owner"
		notKept   = "not retained before it"
		ambiguous = "origin is ambiguous"
		epochs    = "different conversation epochs"
		unusable  = "without a usable entry ID and epoch"
	)
	for name, tc := range map[string]struct {
		pages [][]client.TeammateMessage
		want  string
	}{
		"scheduled input":        {[][]client.TeammateMessage{{withKind("wake", teammateWikiInputRole)}, {reply}}, notOwner},
		"event input":            {[][]client.TeammateMessage{{withKind("event", teammateWikiInputRole)}, {reply}}, notOwner},
		"event on the same page": {[][]client.TeammateMessage{{withKind("event", teammateWikiInputRole), reply}}, notOwner},
		"input with other role":  {[][]client.TeammateMessage{{withKind(teammateWikiInputKind, teammateWikiReplyRole)}, {reply}}, notOwner},
		"no input":               {[][]client.TeammateMessage{{reply}}, notKept},
		"input of other entry":   {[][]client.TeammateMessage{{withEntry(input, "entry-2")}, {reply}}, notKept},
		"input after the reply":  {[][]client.TeammateMessage{{reply, lateInput}}, notKept},
		"input ordered later":    {[][]client.TeammateMessage{{lateInput}, {reply}}, "not ordered after"},
		"input in older epoch":   {[][]client.TeammateMessage{{input}, {withEpoch(reply, 2)}}, epochs},
		"input in newer epoch":   {[][]client.TeammateMessage{{withEpoch(input, 2)}, {reply}}, epochs},
		"two inputs":             {[][]client.TeammateMessage{{input}, {withID(input, "m-3")}, {reply}}, ambiguous},
		"two epochs":             {[][]client.TeammateMessage{{withEpoch(withID(input, "m-3"), 2)}, {input}, {reply}}, ambiguous},
		"event and message":      {[][]client.TeammateMessage{{withID(withKind("event", teammateWikiInputRole), "m-3")}, {input}, {reply}}, ambiguous},
		"two replies":            {[][]client.TeammateMessage{{input}, {withID(reply, "m-3")}, {reply}}, ambiguous},
		"second input afterward": {[][]client.TeammateMessage{{input}, {reply, withID(lateInput, "m-3")}}, ambiguous},
		"no entry ID":            {[][]client.TeammateMessage{{withEntry(input, "")}, {withEntry(reply, "")}}, unusable},
		"oversized entry ID":     {[][]client.TeammateMessage{{withEntry(input, longEntry)}, {withEntry(reply, longEntry)}}, unusable},
		"no epoch":               {[][]client.TeammateMessage{{withEpoch(input, 0)}, {withEpoch(reply, 0)}}, unusable},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateWikiPagedServer(t, tc.pages...)
			out, errOut, err := server.runWiki(t, "--release", teammateWikiTestDigest())
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestQuestion)
		})
	}
}

func TestTeammateWikiProposalBoundsTrackedEntries(t *testing.T) {
	messages := make([]client.TeammateMessage, teammateWikiMaxEntries+1)
	for i := range messages {
		messages[i] = client.TeammateMessage{ID: fmt.Sprintf("x-%d", i), EntryID: fmt.Sprintf("entry-x-%d", i)}
	}
	server := newTeammateWikiPagedServer(t, messages,
		[]client.TeammateMessage{teammateWikiInput(), teammateWikiMessage("m-2", teammateWikiTestReply)})
	out, errOut, err := server.runWiki(t)
	require.ErrorContains(t, err, "more than 65536 entries")
	require.Empty(t, out)
	require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
	require.Len(t, server.seen(), 2)
}

func TestTeammateWikiProposalRejectsLaterConflicts(t *testing.T) {
	input := teammateWikiInput()
	reply := teammateWikiMessage("m-2", teammateWikiTestReply)
	other := changeTeammateWikiMessage(input, func(m *client.TeammateMessage) {
		m.ID, m.EntryID, m.Order = "m-3", "entry-2", 4
	})
	for name, tc := range map[string]struct {
		message client.TeammateMessage
		id      string
		want    string
	}{
		"another reply":                    {reply, "m-4", "origin is ambiguous"},
		"another input":                    {input, "m-4", "origin is ambiguous"},
		"same message ID on another entry": {other, reply.ID, "more than one message"},
	} {
		t.Run(name, func(t *testing.T) {
			last := tc.message
			last.Order, last.ID = 5, tc.id
			server := newTeammateWikiPagedServer(t, []client.TeammateMessage{input, reply}, []client.TeammateMessage{other}, []client.TeammateMessage{last})
			for _, args := range [][]string{nil, {"--release", teammateWikiTestDigest()}} {
				out, errOut, err := server.runWiki(t, args...)
				require.ErrorContains(t, err, tc.want)
				require.Empty(t, out)
				require.NotContains(t, errOut+err.Error(), teammateWikiTestQuestion)
				require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
			}
		})
	}
}

func TestTeammateWikiProposalRefusesIncompleteHistoryAfterReply(t *testing.T) {
	other := []client.TeammateMessage{{ID: "m-3", EntryID: "entry-2", Order: 4}}
	for name, page := range map[string]*client.TeammateMessagePage{
		"read failure":            nil,
		"repeated cursor":         {Messages: other, Next: "m-2"},
		"invalid cursor":          {Messages: other, Next: "invalid cursor"},
		"empty with continuation": {Next: "m-3"},
		"empty terminal page":     {},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != teammateTestPath+"/messages" {
					return false
				}
				switch {
				case r.URL.Query().Get("after") == "":
					_ = json.NewEncoder(w).Encode(client.TeammateMessagePage{
						Messages: []client.TeammateMessage{teammateWikiInput(), teammateWikiMessage("m-2", teammateWikiTestReply)},
						Next:     "m-2",
					})
				case page == nil:
					http.Error(w, teammateWikiTestPrivate, http.StatusServiceUnavailable)
				default:
					_ = json.NewEncoder(w).Encode(page)
				}
				return true
			})
			for _, args := range [][]string{nil, {"--release", teammateWikiTestDigest()}} {
				out, errOut, err := server.runWiki(t, args...)
				require.Error(t, err)
				require.Empty(t, out)
				require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
				require.NotContains(t, errOut+err.Error(), teammateWikiTestQuestion)
			}
			require.Len(t, server.seen(), 6)
		})
	}
}

func TestTeammateWikiProposalBoundsPaging(t *testing.T) {
	for name, tc := range map[string]struct {
		next  func(int64) string
		want  string
		calls int
	}{
		"repeated cursor": {func(int64) string { return "m-1" }, "repeated a message cursor", 3},
		"unusable cursor": {func(int64) string { return strings.Repeat("c", 129) }, "unusable message cursor", 2},
		"endless pages":   {func(n int64) string { return fmt.Sprintf("c-%d", n) }, "first 1000 pages", teammateWikiMaxPages + 1},
	} {
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int64
			server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != teammateTestPath+"/messages" {
					return false
				}
				_ = json.NewEncoder(w).Encode(client.TeammateMessagePage{
					Messages: []client.TeammateMessage{teammateWikiMessage("m-1", teammateWikiTestPrivate)},
					Next:     tc.next(requests.Add(1)),
				})
				return true
			})
			out, errOut, err := server.runWiki(t)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
			require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
			require.Len(t, server.seen(), tc.calls)
		})
	}
}

func TestTeammateWikiProposalStopsBeforeReadingMessages(t *testing.T) {
	for name, tc := range map[string]struct{ detail, want string }{
		"replaced Teammate": {`{"name":"installation","namespace":"team","uid":"uid-2"}`, "does not have the UID"},
		"other namespace":   {`{"name":"installation","namespace":"other","uid":"uid-1"}`, "does not describe the requested Teammate"},
	} {
		t.Run(name, func(t *testing.T) {
			server := newTeammateServer(t, func(w http.ResponseWriter, _ *http.Request) bool {
				_, _ = io.WriteString(w, tc.detail)
				return true
			})
			out, _, err := server.runWiki(t)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
			require.Len(t, server.seen(), 1)
		})
	}
}

func TestTeammateWikiProposalHidesServerErrors(t *testing.T) {
	server := newTeammateServer(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != teammateTestPath+"/messages" {
			return false
		}
		http.Error(w, teammateWikiTestPrivate, http.StatusForbidden)
		return true
	})
	out, errOut, err := server.runWiki(t)
	require.ErrorContains(t, err, "access denied")
	require.Empty(t, out)
	require.NotContains(t, errOut+err.Error(), teammateWikiTestPrivate)
}

func TestTeammateWikiProposalRejectsArgumentsBeforeAnyRequest(t *testing.T) {
	server := newTeammateServer(t, nil)
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"no name":        {[]string{"--uid", "uid-1", "--message", "m-2"}, "exactly one Teammate name"},
		"no uid":         {[]string{"installation", "--message", "m-2"}, "--uid is required"},
		"unsafe uid":     {[]string{"installation", "--uid", "uid 1", "--message", "m-2"}, "--uid must be"},
		"no message":     {[]string{"installation", "--uid", "uid-1"}, "--message is required"},
		"unsafe message": {[]string{"installation", "--uid", "uid-1", "--message", "m 2"}, "--message must be"},
		"empty release":  {[]string{"installation", "--uid", "uid-1", "--message", "m-2", "--release", ""}, "--release must be"},
		"short release":  {[]string{"installation", "--uid", "uid-1", "--message", "m-2", "--release", "abc"}, "--release must be"},
		"release case": {
			[]string{"installation", "--uid", "uid-1", "--message", "m-2", "--release", strings.Repeat("A", 64)}, "--release must be",
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, _, err := server.run(t, "", append([]string{"wiki-proposal"}, tc.args...)...)
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, out)
		})
	}
	require.Empty(t, server.seen())
}
