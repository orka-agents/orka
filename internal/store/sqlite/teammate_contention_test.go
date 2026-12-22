package sqlite

import (
	"sync"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

type teammatePeers [2]*teammateFixture

func newTeammatePeers(t *testing.T) teammatePeers {
	t.Helper()
	first := newTeammateOnDisk(t)
	first.scope.UID = "teammate-1"
	resources := storagev1.TeammateClaimRequest{AgentUID: "agent-1", ServiceAccountUID: "account-1", HourlyLimit: 1}
	pending, err := first.claim("reserve", resources)
	require.NoError(t, err)
	first.scope.Generation = pending.Generation
	_, err = first.claim("activate", resources)
	require.NoError(t, err)

	db, err := NewDB(first.s.dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	second := *first
	second.s = NewStore(db, first.s.dbPath)
	second.s.clock = first.s.clock
	return teammatePeers{first, &second}
}

func (p teammatePeers) contend(attempt func(int) error) [2]error {
	holder, waiter := p[0], p[1]
	holder.t.Helper()
	waiterPragma := func(statement string) {
		_, err := waiter.s.db.ExecContext(waiter.t.Context(), statement)
		require.NoError(waiter.t, err)
	}
	var errs [2]error
	var group sync.WaitGroup
	overlapped := false
	clock := holder.s.clock
	holder.s.clock = func() time.Time {
		holder.s.clock = clock
		waiterPragma(`PRAGMA busy_timeout=0`)
		blocked := attempt(1)
		require.True(holder.t, isSQLiteRetryableError(blocked), "%v", blocked)
		waiterPragma(`PRAGMA busy_timeout=5000`)
		overlapped = true
		group.Go(func() { errs[1] = attempt(1) })
		return clock()
	}
	errs[0] = attempt(0)
	group.Wait()
	require.True(holder.t, overlapped, "the first writer never opened its transaction")
	return errs
}

func TestTeammateConnectionsAdmitOneInputPerKey(t *testing.T) {
	t.Parallel()
	const question = "which failures are new?"
	for name, test := range map[string]struct {
		text string
		want error
	}{
		"same text":    {text: question},
		"changed text": {text: "which failures are old?", want: storagev1.ErrDuplicateMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			peers := newTeammatePeers(t)
			texts := [2]string{question, test.text}
			var receipts [2]storagev1.TeammateReceipt
			errs := peers.contend(func(i int) error {
				var err error
				receipts[i], err = peers[i].send("first", texts[i])
				return err
			})
			require.NoError(t, errs[0])
			require.NotEmpty(t, receipts[0].EntryID)
			if test.want == nil {
				require.NoError(t, errs[1])
				require.Equal(t, receipts[0], receipts[1])
			} else {
				require.ErrorIs(t, errs[1], test.want)
			}
			for _, peer := range peers {
				for _, table := range []string{
					"teammate_conversations", "teammate_epochs", "teammate_entries", "teammate_messages", "teammate_receipts",
				} {
					require.Equal(t, 1, peer.count(table), table)
				}
				page, err := peer.list("", 0)
				require.NoError(t, err)
				require.Equal(t, []string{question}, teammateTexts(page.Messages))
			}
		})
	}
}

func TestTeammateConnectionsBindOneOwnerAndPublishOneReply(t *testing.T) {
	t.Parallel()
	peers := newTeammatePeers(t)
	peers[0].mustSend("first", "question")
	var claimed [2]storagev1.TeammateTurn
	errs := peers.contend(func(i int) error {
		var err error
		claimed[i], err = peers[i].claimTurn()
		return err
	})
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, claimed[0], claimed[1])

	tasks := [2]string{"task-owner", "task-rival"}
	replies := [2]string{"owner answer", "rival answer"}
	for _, action := range []string{"bind", "begin", "stage", "finish"} {
		errs := peers.contend(func(i int) error {
			_, err := peers[i].step(action, claimed[i], func(r *storagev1.TeammateTurnRequest) {
				r.TaskUID = tasks[i]
				if action != "bind" {
					beginTeammateTest(r)
				}
				switch action {
				case "stage":
					r.Reply = replies[i]
				case "finish":
					r.Outcome = "Succeeded"
				}
			})
			return err
		})
		require.NoError(t, errs[0], action)
		require.ErrorIs(t, errs[1], store.ErrConflict, action)
		require.Equal(t, tasks[0], peers[1].mustStep("inspect", claimed[1], nil).TaskUID, action)
	}

	for _, peer := range peers {
		page, err := peer.list("", 0)
		require.NoError(t, err)
		require.Equal(t, []string{"question", replies[0]}, teammateTexts(page.Messages))
		require.Zero(t, peer.count("teammate_stages"))
		_, err = peer.claimTurn()
		require.ErrorIs(t, err, store.ErrNotFound)
	}
}
