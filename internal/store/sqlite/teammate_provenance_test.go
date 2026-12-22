package sqlite

import (
	"encoding/json"
	"testing"
	"time"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/stretchr/testify/require"
)

type teammateProvenance struct {
	kind, method, channel, issuer, subject string
}

func (f *teammateFixture) provenance() []teammateProvenance {
	f.t.Helper()
	rows, err := f.s.db.QueryContext(f.t.Context(), `SELECT kind, sender_method, channel, sender_issuer, sender_subject
		FROM teammate_messages WHERE namespace = ? AND teammate_uid = ? ORDER BY message_order`, f.scope.Namespace, f.scope.UID)
	require.NoError(f.t, err)
	defer func() { _ = rows.Close() }()
	var records []teammateProvenance
	for rows.Next() {
		var record teammateProvenance
		require.NoError(f.t, rows.Scan(&record.kind, &record.method, &record.channel, &record.issuer, &record.subject))
		records = append(records, record)
	}
	require.NoError(f.t, rows.Err())
	return records
}

func (f *teammateFixture) ownerProvenance() teammateProvenance {
	return teammateProvenance{
		kind: "message", method: "personalOIDC", channel: "api", issuer: f.scope.Issuer, subject: f.scope.Subject,
	}
}

func TestTeammateInputsRecordServerDerivedProvenance(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	wake := teammateProvenance{kind: "wake", method: "controller", channel: "schedule"}
	reply := teammateProvenance{kind: "reply", channel: "teammate"}

	f.mustSend("one", "question")
	f.mustWake(f.now)
	f.mustAnswer("answer")
	require.Equal(t, []teammateProvenance{f.ownerProvenance(), wake, reply}, f.provenance())
}

func TestTeammateRetriesKeepTheOriginalProvenance(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	sent := f.mustSend("one", "question")
	woken := f.mustWake(f.now)
	before := f.provenance()
	require.Len(t, before, 2)

	require.Equal(t, sent, f.mustSend("one", "question"))
	_, err := f.send("one", "changed question")
	require.ErrorIs(t, err, storagev1.ErrDuplicateMismatch)
	again, err := f.s.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{
		TeammateScope: f.scope, Kind: "wake", ScheduledAt: f.now, Key: "personalOIDC", Text: "a different wake text",
	})
	require.NoError(t, err)
	require.Equal(t, woken, again)
	require.Equal(t, before, f.provenance())
}

func TestTeammateSuspendedInputsKeepProvenance(t *testing.T) {
	t.Parallel()
	f := newHeldTeammate(t, storagev1.TeammateClaimRequest{})
	f.mustClaim("suspend")
	require.Equal(t, "Suspended", f.mustSend("one", "question").State)
	require.Equal(t, "SkippedSuspended", f.mustWake(f.now.Add(time.Second)).State)
	require.Equal(t, []teammateProvenance{f.ownerProvenance(), {kind: "notice", channel: "teammate"}}, f.provenance())
}

func TestTeammateResponsesOmitSenderProvenance(t *testing.T) {
	t.Parallel()
	f := newTeammateFixture(t)
	f.scope.Subject = "synthetic-owner-subject"
	resources := storagev1.TeammateClaimRequest{AgentUID: "agent-1", ServiceAccountUID: "account-1"}
	claim, err := f.claim("reserve", resources)
	require.NoError(t, err)
	f.scope.Generation = claim.Generation
	_, err = f.claim("activate", resources)
	require.NoError(t, err)

	sent := f.mustSend("one", "question")
	woken := f.mustWake(f.now)
	f.mustAnswer("answer")
	running := f.mustBegin()
	page, err := f.list("", 0)
	require.NoError(t, err)
	require.Len(t, page.Messages, 3)
	for name, response := range map[string]any{
		"message receipt": sent,
		"wake receipt":    woken,
		"page":            page,
		"replay":          f.mustStep("replay", running, nil),
		"history":         f.mustHistory(running, "", 0),
		"claim":           f.mustClaim("inspect"),
	} {
		encoded, err := json.Marshal(response)
		require.NoError(t, err, name)
		for _, private := range []string{f.scope.Issuer, f.scope.Subject, "personalOIDC", `"controller"`, `"schedule"`} {
			require.NotContains(t, string(encoded), private, name)
		}
	}
}
