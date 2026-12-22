package approvals

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestOperationalApprovalOmitsContent(t *testing.T) {
	t.Parallel()
	const secret = "private-reply-text"
	now := time.Now().UTC()
	full := Approval{
		ID: "approval-1", Kind: KindPermission, Action: secret, RiskSummary: secret, TaskUID: "task-uid", TargetTool: "teammate_read",
		TargetArgsDigest: secret, TargetSpecDigest: secret, TargetArgsPreview: json.RawMessage(`"` + secret + `"`), Severity: "high",
		ToolCallID: "call-1", Status: StatusApproved, CreatedAt: now, ExpiresAt: &now, Timeout: secret, DecisionSeq: 4, DecisionTime: &now,
		DecisionReason: secret, DecisionActor: secret, Binding: &CallBinding{PromptID: secret, RequestDigest: secret},
		ExecutionOutcome: "succeeded", ExecutionReason: secret,
		Options: []Option{{OptionID: "allow", Name: secret, Kind: "allow_once"}}, RequestSeq: 3,
	}
	view := full.Operational()
	require.Equal(t, Approval{
		ID: "approval-1", Kind: KindPermission, TaskUID: "task-uid", TargetTool: "teammate_read", Severity: "high", ToolCallID: "call-1",
		Status: StatusApproved, CreatedAt: now, ExpiresAt: &now, DecisionSeq: 4, DecisionTime: &now, ExecutionOutcome: "succeeded",
		Options: []Option{{OptionID: "allow", Kind: "allow_once"}}, RequestSeq: 3,
	}, view)
	raw, err := json.Marshal(view)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret)
	require.Equal(t, secret, full.Options[0].Name, "the source approval is not changed")
}
