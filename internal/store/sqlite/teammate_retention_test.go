package sqlite

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

func (f *teammateFixture) mustListContiguous() []storagev1.TeammateMessage {
	f.t.Helper()
	page, err := f.list("", teammateMaxPageMessages)
	require.NoError(f.t, err)
	require.Empty(f.t, page.Next)
	require.NotEmpty(f.t, page.Messages)
	for i, message := range page.Messages {
		require.Equal(f.t, page.Messages[0].Order+int64(i), message.Order)
	}
	return page.Messages
}

func (f *teammateFixture) dump(table string) string {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(f.t.Context(), `SELECT * FROM `+table)
	require.NoError(f.t, err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	require.NoError(f.t, err)
	var text strings.Builder
	for rows.Next() {
		values := make([]sql.NullString, len(columns))
		targets := make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		require.NoError(f.t, rows.Scan(targets...))
		for _, value := range values {
			text.WriteString(value.String + "\n")
		}
	}
	require.NoError(f.t, rows.Err())
	return text.String()
}

func TestTeammateRetentionKeepsQuestionClaimedIntoRetainedEpoch(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 1})
	f.mustSend("one", "question one")
	waiting := f.mustSend("two", "question two")
	before := f.mustListContiguous()
	require.Len(t, before, 2)
	require.Equal(t, int64(1), f.mustAnswer("answer one").Epoch)
	second := f.mustAnswer("answer two")
	require.Equal(t, waiting.EntryID, second.EntryID)
	require.Equal(t, int64(2), second.Epoch)
	f.mustSend("three", "question three")
	require.Equal(t, int64(3), f.mustAnswer("answer three").Epoch)

	require.Equal(t, []string{"question two", "answer one", "answer two", "question three", "answer three"},
		teammateTexts(f.mustListContiguous()))
	_, err := f.list(before[0].ID, 0)
	require.ErrorIs(t, err, storagev1.ErrTeammateCursorExpired)
	page, err := f.list(before[1].ID, 0)
	require.NoError(t, err)
	require.Equal(t, []string{"answer one", "answer two", "question three", "answer three"}, teammateTexts(page.Messages))

	f.mustSend("four", "question four")
	require.Equal(t, int64(4), f.mustAnswer("answer four").Epoch)
	require.Equal(t, []string{"question three", "answer three", "question four", "answer four"},
		teammateTexts(f.mustListContiguous()))
}

func TestTeammateRetentionProgressesWithBacklog(t *testing.T) {
	t.Parallel()
	const turns = 12
	question := func(i int) string { return fmt.Sprintf("question %d", i) }
	for _, retain := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("retain %d", retain), func(t *testing.T) {
			t.Parallel()
			f := newHeldTeammate(t, storagev1.TeammateClaimRequest{
				RotateAtMessages: 2, RetainEpochs: int64(retain), RetainEpochsSet: true,
			})
			entries := make([]string, 0, turns+2)
			entries = append(entries, f.mustSend("key-0", question(0)).EntryID, f.mustSend("key-1", question(1)).EntryID)
			for i := range turns {
				entries = append(entries, f.mustSend(fmt.Sprintf("key-%d", i+2), question(i+2)).EntryID)
				turn := f.mustAnswer(fmt.Sprintf("answer %d", i))
				require.Equal(t, entries[i], turn.EntryID)
				require.Equal(t, int64(i+1), turn.Epoch)

				messages := f.mustListContiguous()
				oldest := max(i-retain, 0)
				require.Equal(t, question(oldest), messages[0].Text)
				require.LessOrEqual(t, len(messages), 2*retain+6)
				texts := teammateTexts(messages)
				for kept := oldest; kept <= i; kept++ {
					require.Contains(t, texts, question(kept))
					require.Contains(t, texts, fmt.Sprintf("answer %d", kept))
				}
				require.Contains(t, texts, question(i+1))
				require.Contains(t, texts, question(i+2))
			}
			require.Less(t, f.count("teammate_epochs"), turns)

			f.mustAnswer(fmt.Sprintf("answer %d", turns))
			f.mustAnswer(fmt.Sprintf("answer %d", turns+1))
			require.Equal(t, question(turns+1-retain), f.mustListContiguous()[0].Text)
			require.Equal(t, turns+2, f.count("teammate_entries"))
		})
	}
}

func TestTeammateRetentionKeepsSuspendedQuestionWithItsNotice(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochs: 1})
	for i := range 3 {
		f.mustSend(fmt.Sprintf("key-%d", i), fmt.Sprintf("question %d", i))
	}
	f.mustAnswer("answer 0")
	f.mustAnswer("answer 1")
	f.mustClaim("suspend")
	f.mustClaim("resume")
	f.mustSend("key-3", "question 3")
	require.Equal(t, int64(3), f.mustAnswer("answer 3").Epoch)
	require.Equal(t, []string{
		"question 1", "question 2", "answer 0", "answer 1", teammateNotices[teammateOutcomeSuspended], "question 3", "answer 3",
	}, teammateTexts(f.mustListContiguous()))
}

func TestTeammateFinishStaysIdempotentAfterPruning(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{RotateAtMessages: 2, RetainEpochsSet: true})
	first := f.mustSend("one", "private question")
	staged := f.mustStage("private answer")
	done := f.mustStep("finish", staged, finishTeammateTest("Succeeded"))
	require.Contains(t, f.dump("teammate_messages"), "private answer")

	f.mustSend("two", "second question")
	running := f.mustBegin()
	require.Equal(t, int64(2), running.Epoch)
	replay := f.mustStep("replay", running, nil)
	require.Len(t, replay.Messages, 2)
	require.Equal(t, "journal", replay.Messages[0].Kind)
	require.NotContains(t, replay.Messages[0].Text, first.EntryID)
	require.Equal(t, "second question", replay.Messages[1].Text)
	next := f.mustStep("stage", running, func(r *storagev1.TeammateTurnRequest) { r.Reply = "second answer" })
	f.mustStep("finish", next, finishTeammateTest("Succeeded"))

	retained := []string{"second question", "second answer"}
	require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
	for _, table := range append([]string{"teammate_claims"}, teammatePrivateTables...) {
		require.NotContains(t, f.dump(table), "private", table)
	}
	require.Contains(t, f.dump("teammate_entries"), first.EntryID)

	require.Equal(t, done, f.mustStep("finish", staged, finishTeammateTest("Succeeded")))
	for _, outcome := range []string{"Failed", "Interrupted", "Cancelled"} {
		_, err := f.step("finish", staged, finishTeammateTest(outcome))
		require.ErrorIs(t, err, store.ErrConflict, outcome)
	}
	for name, change := range map[string]func(*storagev1.TeammateTurnRequest){
		"attempt":          func(r *storagev1.TeammateTurnRequest) { r.AttemptID = "another attempt" },
		"task":             func(r *storagev1.TeammateTurnRequest) { r.TaskUID = "replacement" },
		"claim generation": func(r *storagev1.TeammateTurnRequest) { r.ClaimGeneration++ },
	} {
		_, err := f.step("finish", staged, func(r *storagev1.TeammateTurnRequest) {
			r.Outcome = "Succeeded"
			change(r)
		})
		require.ErrorIs(t, err, store.ErrConflict, name)
	}
	_, err := f.step("replay", staged, nil)
	require.ErrorIs(t, err, store.ErrConflict)
	inspected := f.mustStep("inspect", staged, nil)
	require.Equal(t, done, inspected)
	require.Empty(t, inspected.Messages)
	require.Equal(t, retained, teammateTexts(f.mustListContiguous()))
	require.Equal(t, storagev1.TeammateReceipt{EntryID: first.EntryID, State: "Succeeded"}, f.mustSend("one", "private question"))

	f.mustClaim("retire")
	require.Equal(t, done, f.mustStep("finish", staged, finishTeammateTest("Succeeded")))
	f.mustClaim("purge")
	for _, table := range teammatePrivateTables {
		require.Zero(t, f.count(table), table)
	}
	_, err = f.step("finish", staged, finishTeammateTest("Succeeded"))
	require.ErrorIs(t, err, store.ErrNotFound)
}

func TestTeammateUsageCannotLosePrivacyOnSnapshotMerge(t *testing.T) {
	t.Parallel()
	previous := store.UsageTask{TaskName: "turn", TeammateTurn: true}
	current := store.UsageTask{TaskName: "turn"}
	require.NoError(t, mergeUsageTaskSnapshot(&current, previous))
	require.True(t, current.TeammateTurn)
}
