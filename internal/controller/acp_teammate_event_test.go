package controller

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	acpTeammateEventTestKind     = "event"
	acpTeammateEventTestSource   = "event_wake"
	acpTeammateEventTestBoundary = "boundary"
	acpTeammateEventTestText     = `Event subscription "deploy-finished" fired. Follow your charter.`
	acpTeammateEventTestReport   = "the deployment finished cleanly"
	acpTeammateEventTestQuestion = "what changed since the event"
)

func acpTeammateEventTestMessage(order int64, entryID, kind, text string) storagev1.TeammateMessage {
	role := "user"
	if kind == "reply" {
		role = "assistant"
	}
	return storagev1.TeammateMessage{
		ID: fmt.Sprintf("m%d", order), EntryID: entryID, Order: order, Epoch: 1, Kind: kind, Role: role, Text: text,
		CreatedAt: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
	}
}

func acpTeammateEventTestFrame(source, entryID, text string) string {
	return fmt.Sprintf(
		"[orka-record %s source=%s entry=%q time=2026-03-01T09:00:00Z bytes=%d]\n%s\n[/orka-record %s]\n",
		acpTeammateEventTestBoundary, source, entryID, len(text), text, acpTeammateEventTestBoundary,
	)
}

func composeACPTeammateEventTestPrompt(
	t *testing.T, messages []storagev1.TeammateMessage, fits acpTeammatePromptFit,
) (string, string) {
	t.Helper()
	bootstrap, userPrompt, err := composeACPTeammatePrompt(
		messages, "current", acpTeammateEventTestBoundary, acpTeammateTestCharter, fits,
	)
	require.NoError(t, err)
	return bootstrap, userPrompt
}

func TestACPTeammateMessageSourceSeparatesEvents(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name   string
		kind   string
		role   string
		source string
		input  bool
	}{
		{name: "event", kind: acpTeammateEventTestKind, role: "user", source: acpTeammateEventTestSource, input: true},
		{name: "scheduled wake", kind: "wake", role: "user", source: "scheduled_wake", input: true},
		{name: "owner message", kind: "message", role: "user", source: "owner_input", input: true},
		{name: "event claimed by the assistant", kind: acpTeammateEventTestKind, role: "assistant", source: "agent_reply"},
		{name: "event with another case", kind: "Event", role: "user", source: "controller_record"},
		{name: "unknown event kind", kind: "events", role: "user", source: "controller_record"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			source, input := acpTeammateMessageSource(storagev1.TeammateMessage{Kind: test.kind, Role: test.role})
			require.Equal(t, test.source, source)
			require.Equal(t, test.input, input)
		})
	}
}

func TestACPTeammatePrepareFramesCurrentEvent(t *testing.T) {
	t.Parallel()
	f := newACPTeammateUnitFixture(t, "")
	current := &f.inbox.messages[len(f.inbox.messages)-1]
	current.Kind, current.Text = acpTeammateEventTestKind, acpTeammateEventTestText
	require.NoError(t, f.prepare(t.Context()))

	require.Contains(t, f.turn.userPrompt, fmt.Sprintf("source=%s entry=%q", acpTeammateEventTestSource, acpTeammateTestEntry))
	require.Contains(t, f.turn.userPrompt, "\n"+acpTeammateEventTestText+"\n")
	require.NotContains(t, f.turn.userPrompt, "source=owner_input")
	require.NotContains(t, f.turn.userPrompt, "source=scheduled_wake")
	require.NotContains(t, f.turn.bootstrap, acpTeammateEventTestText)
	require.NotContains(t, f.turn.bootstrap, "source="+acpTeammateEventTestSource)
	require.Contains(t, f.turn.bootstrap, "source=owner_input")
	require.Contains(t, f.turn.bootstrap, acpTeammateTestHistory)
}

func TestComposeACPTeammatePromptFramesRetainedEvent(t *testing.T) {
	t.Parallel()
	bootstrap, userPrompt := composeACPTeammateEventTestPrompt(t, []storagev1.TeammateMessage{
		acpTeammateEventTestMessage(1, "retained", acpTeammateEventTestKind, acpTeammateEventTestText),
		acpTeammateEventTestMessage(2, "current", "message", acpTeammateEventTestText),
		acpTeammateEventTestMessage(3, "retained", "reply", acpTeammateEventTestReport),
	}, acceptACPTeammatePrompt)

	require.True(t, strings.HasSuffix(bootstrap, acpTeammateHistoryNotice+
		acpTeammateEventTestFrame(acpTeammateEventTestSource, "retained", acpTeammateEventTestText)+
		acpTeammateEventTestFrame("agent_reply", "retained", acpTeammateEventTestReport)))
	require.NotContains(t, bootstrap, "source=owner_input")
	require.Equal(t, acpTeammatePromptNotice+
		acpTeammateEventTestFrame("owner_input", "current", acpTeammateEventTestText), userPrompt)
}

func TestComposeACPTeammatePromptGivesEventsWakeMembership(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name     string
		messages func(string) []storagev1.TeammateMessage
		fits     acpTeammatePromptFit
		dropped  bool
	}{
		{name: "current", fits: acceptACPTeammatePrompt, messages: func(kind string) []storagev1.TeammateMessage {
			return []storagev1.TeammateMessage{
				acpTeammateEventTestMessage(1, "earlier", "message", acpTeammateEventTestQuestion),
				acpTeammateEventTestMessage(2, "earlier", "reply", acpTeammateEventTestReport),
				acpTeammateEventTestMessage(3, "current", kind, acpTeammateEventTestText),
			}
		}},
		{name: "retained", fits: acceptACPTeammatePrompt, messages: func(kind string) []storagev1.TeammateMessage {
			return []storagev1.TeammateMessage{
				acpTeammateEventTestMessage(1, "retained", kind, acpTeammateEventTestText),
				acpTeammateEventTestMessage(2, "retained", "reply", acpTeammateEventTestReport),
				acpTeammateEventTestMessage(3, "current", "message", acpTeammateEventTestQuestion),
			}
		}},
		{name: "trimmed as one turn", dropped: true, fits: func(bootstrap, _ string) (bool, error) {
			return !strings.Contains(bootstrap, acpTeammateEventTestReport), nil
		}, messages: func(kind string) []storagev1.TeammateMessage {
			return []storagev1.TeammateMessage{
				acpTeammateEventTestMessage(1, "retained", kind, acpTeammateEventTestText),
				acpTeammateEventTestMessage(2, "retained", "reply", acpTeammateEventTestReport),
				acpTeammateEventTestMessage(3, "newer", "message", "newer question"),
				acpTeammateEventTestMessage(4, "newer", "reply", "newer answer"),
				acpTeammateEventTestMessage(5, "current", "message", acpTeammateEventTestQuestion),
			}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			wakeBootstrap, wakePrompt := composeACPTeammateEventTestPrompt(t, test.messages("wake"), test.fits)
			eventBootstrap, eventPrompt := composeACPTeammateEventTestPrompt(t, test.messages(acpTeammateEventTestKind), test.fits)
			relabel := strings.NewReplacer("source=scheduled_wake", "source="+acpTeammateEventTestSource)
			require.Equal(t, relabel.Replace(wakeBootstrap), eventBootstrap)
			require.Equal(t, relabel.Replace(wakePrompt), eventPrompt)
			require.Equal(t, !test.dropped, strings.Contains(eventBootstrap+eventPrompt, acpTeammateEventTestText))
			if test.dropped {
				require.Contains(t, eventBootstrap, "newer question")
			}
		})
	}
}

func TestComposeACPTeammatePromptRejectsInvalidCurrentEvent(t *testing.T) {
	t.Parallel()
	assistant := acpTeammateEventTestMessage(1, "current", acpTeammateEventTestKind, acpTeammateEventTestText)
	assistant.Role = "assistant"
	for _, test := range []struct {
		name     string
		messages []storagev1.TeammateMessage
	}{
		{name: "blank", messages: []storagev1.TeammateMessage{
			acpTeammateEventTestMessage(1, "current", acpTeammateEventTestKind, " \n"),
		}},
		{name: "assistant role", messages: []storagev1.TeammateMessage{assistant}},
		{name: "unknown kind", messages: []storagev1.TeammateMessage{
			acpTeammateEventTestMessage(1, "current", "events", acpTeammateEventTestText),
		}},
		{name: "event and owner message", messages: []storagev1.TeammateMessage{
			acpTeammateEventTestMessage(1, "current", acpTeammateEventTestKind, acpTeammateEventTestText),
			acpTeammateEventTestMessage(2, "current", "message", acpTeammateEventTestQuestion),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, _, err := composeACPTeammatePrompt(
				test.messages, "current", acpTeammateEventTestBoundary, acpTeammateTestCharter, acceptACPTeammatePrompt,
			)
			require.ErrorIs(t, err, errACPTeammateUnverified)
		})
	}
}

func TestTeammateBrokerHistoryIdentifiesEvents(t *testing.T) {
	t.Parallel()
	inbox := newTeammateBrokerHistoryInbox()
	inbox.messages[0].Kind, inbox.messages[3].Kind = acpTeammateEventTestKind, acpTeammateEventTestKind

	messages := readTeammateBrokerTestPage[teammateBrokerMessage](t, inbox, teammateBrokerReadArguments{View: teammateBrokerViewMessages})
	require.NotEmpty(t, messages.Items)
	require.Equal(t, acpTeammateEventTestKind, messages.Items[0].Kind)

	journal := readTeammateBrokerTestPage[teammateBrokerJournalEntry](t, inbox, teammateBrokerReadArguments{View: teammateBrokerViewJournal})
	entries := make([]string, 0, len(journal.Items))
	for _, entry := range journal.Items {
		entries = append(entries, entry.EntryID+" "+entry.Kind+" "+entry.State)
	}
	require.Equal(t, []string{"entry-1 event Completed", "entry-2 message Completed", "entry-3 event Running"}, entries)
}
