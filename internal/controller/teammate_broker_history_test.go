package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

func teammateBrokerTestHistory(
	turn storagev1.TeammateTurn,
	messages []storagev1.TeammateMessage,
	request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	input := slices.IndexFunc(messages, func(message storagev1.TeammateMessage) bool {
		return message.EntryID == request.EntryID
	})
	visible := make([]storagev1.TeammateMessage, 0, len(messages))
	for index, message := range messages {
		if input < 0 || index <= input || message.Role != teammateBrokerRoleUser {
			visible = append(visible, message)
		}
	}
	if request.After != "" {
		index := slices.IndexFunc(visible, func(message storagev1.TeammateMessage) bool { return message.ID == request.After })
		if index < 0 {
			return storagev1.TeammateTurn{}, storagev1.ErrTeammateCursorExpired
		}
		visible = visible[index+1:]
	}
	if len(visible) > request.PageSize {
		visible = visible[:request.PageSize]
		turn.Next = visible[len(visible)-1].ID
	}
	turn.Messages = visible
	return turn, nil
}

type teammateBrokerHistoryInbox struct {
	turn      storagev1.TeammateTurn
	messages  []storagev1.TeammateMessage
	rotatedAt time.Time
	change    func(*storagev1.TeammateTurn)
	requests  []storagev1.TeammateTurnRequest
}

func (i *teammateBrokerHistoryInbox) ReconcileTeammateClaim(context.Context, storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	return storagev1.TeammateClaim{}, nil
}

func (i *teammateBrokerHistoryInbox) AdvanceTeammateTurn(_ context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	i.requests = append(i.requests, request)
	page, err := teammateBrokerTestHistory(i.turn, i.messages, request)
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if request.After == "" && !i.rotatedAt.IsZero() {
		page.Messages = append([]storagev1.TeammateMessage{{
			Epoch: i.turn.Epoch, Kind: teammateBrokerJournalKind, Role: "system", Text: "journal text", CreatedAt: i.rotatedAt,
		}}, page.Messages...)
	}
	if i.change != nil {
		i.change(&page)
	}
	return page, nil
}

func newTeammateBrokerHistoryInbox() *teammateBrokerHistoryInbox {
	created := time.Now().Add(-time.Hour)
	message := func(order, epoch int64, entry, kind, role, text string) storagev1.TeammateMessage {
		return storagev1.TeammateMessage{
			ID: fmt.Sprintf("message-%d", order), EntryID: entry, Order: order, Epoch: epoch,
			Kind: kind, Role: role, Text: text, CreatedAt: created,
		}
	}
	return &teammateBrokerHistoryInbox{
		turn: storagev1.TeammateTurn{
			EntryID: "entry-3", TaskName: "turn-task", TaskUID: "task-uid", AttemptID: "attempt", State: teammateBrokerTurnRunning,
			ClaimGeneration: 4, Epoch: 2, StopGeneration: 1,
		},
		rotatedAt: created.UTC(),
		messages: []storagev1.TeammateMessage{
			message(1, 1, "entry-1", "wake", "user", "retained wake"),
			message(2, 1, "entry-1", "reply", "assistant", "retained report"),
			message(3, 2, "entry-2", "message", "user", "earlier question"),
			message(4, 2, "entry-3", "message", "user", "current question"),
			message(5, 2, "entry-4", "message", "user", teammateBrokerTestQueued),
			message(6, 2, "entry-2", "reply", "assistant", "earlier answer"),
		},
	}
}

func (i *teammateBrokerHistoryInbox) read(t *testing.T, arguments teammateBrokerReadArguments) (json.RawMessage, error) {
	t.Helper()
	if arguments.Limit == 0 {
		arguments.Limit = teammateBrokerDefaultLimit
	}
	turn := i.turn
	return (&TeammateBroker{Inbox: i}).read(t.Context(), teammateBrokerAuthority{
		turn: turn, scope: storagev1.TeammateScope{Namespace: "default", UID: teammateBrokerTestUID, Generation: 3},
	}, arguments)
}

func readTeammateBrokerTestPage[T any](
	t *testing.T, inbox *teammateBrokerHistoryInbox, arguments teammateBrokerReadArguments,
) teammateBrokerPage[T] {
	t.Helper()
	raw, err := inbox.read(t, arguments)
	require.NoError(t, err)
	require.NotContains(t, string(raw), teammateBrokerTestQueued)
	require.NotContains(t, string(raw), "journal text")
	var page teammateBrokerPage[T]
	require.NoError(t, json.Unmarshal(raw, &page))
	return page
}

func TestTeammateBrokerHistoryPagesRetainedEpochs(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	arguments := teammateBrokerReadArguments{View: teammateBrokerViewMessages, Limit: 2}
	page := readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
	require.Equal(t, &teammateBrokerRotation{RotatedAt: inbox.rotatedAt, Handover: teammateBrokerHandoverUnavailable}, page.Rotation)
	require.Equal(t, int64(1), page.Items[0].Epoch)
	require.Equal(t, storagev1.TeammateTurnRequest{
		TeammateScope: storagev1.TeammateScope{Namespace: "default", UID: teammateBrokerTestUID, Generation: 3},
		Action:        teammateBrokerActionHistory, EntryID: "entry-3", TaskName: "turn-task", TaskUID: "task-uid", AttemptID: "attempt",
		ClaimGeneration: 4, Epoch: 2, StopGeneration: 1, PageSize: 2,
	}, inbox.requests[0])

	texts := []string{page.Items[0].Text, page.Items[1].Text}
	for page.Next != "" {
		arguments.After = page.Next
		page = readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
		require.Nil(t, page.Rotation)
		for _, message := range page.Items {
			texts = append(texts, message.Text)
		}
	}
	require.Equal(t, []string{"retained wake", "retained report", "earlier question", "current question", "earlier answer"}, texts)
}

func TestTeammateBrokerHistoryJournalListsEntriesOnce(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	arguments := teammateBrokerReadArguments{View: teammateBrokerViewJournal, Limit: 1}
	var entries []string
	for {
		page := readTeammateBrokerTestPage[teammateBrokerJournalEntry](t, inbox, arguments)
		require.Equal(t, arguments.After == "", page.Rotation != nil)
		for _, entry := range page.Items {
			entries = append(entries, entry.EntryID+" "+entry.Kind+" "+entry.State)
		}
		if arguments.After = page.Next; arguments.After == "" {
			break
		}
	}
	require.Equal(t, []string{"entry-1 wake Completed", "entry-2 message Completed", "entry-3 message Running"}, entries)

	raw, err := newTeammateBrokerHistoryInbox().read(t, teammateBrokerReadArguments{View: teammateBrokerViewJournal})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "question")
	require.NotContains(t, string(raw), "retained")
}

func TestTeammateBrokerHistoryFindsOnlyVisibleMessages(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	found := readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, teammateBrokerReadArguments{View: teammateBrokerViewMessages, ID: "message-2"})
	require.Len(t, found.Items, 1)
	require.Equal(t, "retained report", found.Items[0].Text)
	require.Empty(t, found.Next)
	for _, arguments := range []teammateBrokerReadArguments{
		{View: teammateBrokerViewMessages, ID: "absent"},
		{View: teammateBrokerViewMessages, ID: "message-5"},
		{View: teammateBrokerViewMessages, After: "absent"},
		{View: teammateBrokerViewMessages, After: "message-5"},
		{View: teammateBrokerViewMessages, After: " padded "},
		{View: teammateBrokerViewJournal, After: "message-5"},
	} {
		raw, err := inbox.read(t, arguments)
		require.Equal(t, errTeammateBrokerNotFound, err)
		require.Empty(t, raw)
	}
}

func TestTeammateBrokerHistorySearchIsBounded(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	budget := teammateBrokerSearchPages * teammateBrokerSearchPageSize
	inbox.messages = nil
	for order := range budget + 1 {
		inbox.messages = append(inbox.messages, storagev1.TeammateMessage{
			ID: fmt.Sprintf("message-%d", order+1), EntryID: fmt.Sprintf("old-%d", order+1), Order: int64(order + 1), Epoch: 1, Role: "user",
		})
	}
	target := &inbox.messages[budget]
	target.EntryID, target.Text = inbox.turn.EntryID, "current question"
	arguments := teammateBrokerReadArguments{View: teammateBrokerViewMessages, ID: target.ID}
	page := readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
	require.Len(t, inbox.requests, teammateBrokerSearchPages)
	require.NotNil(t, page.Items)
	require.Empty(t, page.Items)
	require.Equal(t, fmt.Sprintf("message-%d", budget), page.Next)

	arguments.After = page.Next
	page = readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
	require.Len(t, page.Items, 1)
	require.Equal(t, "current question", page.Items[0].Text)
}

func TestTeammateBrokerHistoryBoundsMessageBytes(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	large := strings.Repeat("x", teammateBrokerMessagePageBytes*2/3)
	inbox.messages[0].Text, inbox.messages[1].Text = large, large
	arguments := teammateBrokerReadArguments{View: teammateBrokerViewMessages}
	page := readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
	require.Len(t, page.Items, 1)
	require.Equal(t, "message-1", page.Next)
	arguments.After = page.Next
	page = readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, arguments)
	require.Equal(t, "message-2", page.Items[0].ID)
}

func TestTeammateBrokerHistoryRefusesMalformedPages(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*storagev1.TeammateTurn){
		"other entry":            func(p *storagev1.TeammateTurn) { p.EntryID = "entry-4" },
		"other Task":             func(p *storagev1.TeammateTurn) { p.TaskUID = "other" },
		"other attempt":          func(p *storagev1.TeammateTurn) { p.AttemptID = "other" },
		"other claim generation": func(p *storagev1.TeammateTurn) { p.ClaimGeneration++ },
		"other stop generation":  func(p *storagev1.TeammateTurn) { p.StopGeneration++ },
		"later input":            func(p *storagev1.TeammateTurn) { p.Messages[len(p.Messages)-1].Role = "user" },
		"later epoch":            func(p *storagev1.TeammateTurn) { p.Messages[1].Epoch = p.Epoch + 1 },
		"unordered":              func(p *storagev1.TeammateTurn) { p.Messages[2].Order = p.Messages[1].Order },
		"unidentified message":   func(p *storagev1.TeammateTurn) { p.Messages[1].ID = "" },
		"unpublished reply":      func(p *storagev1.TeammateTurn) { p.Messages[len(p.Messages)-1].EntryID = p.EntryID },
		"missing input":          func(p *storagev1.TeammateTurn) { p.Messages = p.Messages[:3] },
		"foreign cursor":         func(p *storagev1.TeammateTurn) { p.Next = "message-5" },
		"empty page with next":   func(p *storagev1.TeammateTurn) { p.Messages, p.Next = nil, "message-5" },
		"oversized page": func(p *storagev1.TeammateTurn) {
			for order := range int64(teammateBrokerDefaultLimit) {
				p.Messages = append(p.Messages, storagev1.TeammateMessage{
					ID: fmt.Sprintf("extra-%d", order), EntryID: "entry-2", Order: 100 + order, Epoch: 2, Role: "assistant",
				})
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inbox := newTeammateBrokerHistoryInbox()
			inbox.change = change
			raw, err := inbox.read(t, teammateBrokerReadArguments{View: teammateBrokerViewMessages})
			require.Equal(t, errTeammateBrokerDenied, err)
			require.Empty(t, raw)
		})
	}
}

func TestDecodeTeammateBrokerHistorySearch(t *testing.T) {
	t.Parallel()
	arguments, err := decodeTeammateBrokerReadArguments(json.RawMessage(`{"view":"messages","id":"message-1","after":"message-2"}`))
	require.NoError(t, err)
	require.Equal(t, "message-1", arguments.ID)
	require.Equal(t, "message-2", arguments.After)
}
