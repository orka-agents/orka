package wire_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/wiretest"
)

const (
	admitTeammatePath  = "/orka.storage.v1.TeammateInbox/AdmitTeammateInput"
	privateTeammateRow = "private-teammate-text"
)

type teammateProvider struct {
	*recordingProvider
}

func (p *teammateProvider) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	results, err := p.called(ctx, "ReconcileTeammateClaim", request)
	return resultAs[storagev1.TeammateClaim](results, 0), err
}

func (p *teammateProvider) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	results, err := p.called(ctx, "AdmitTeammateInput", input)
	return resultAs[storagev1.TeammateReceipt](results, 0), err
}

func (p *teammateProvider) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	results, err := p.called(ctx, "ListTeammateMessages", request)
	return resultAs[storagev1.TeammatePage](results, 0), err
}

func (p *teammateProvider) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	results, err := p.called(ctx, "AdvanceTeammateTurn", request)
	return resultAs[storagev1.TeammateTurn](results, 0), err
}

type stubbedTeammateProvider struct {
	*teammateProvider
}

func (stubbedTeammateProvider) UnimplementedMethods() []string {
	return []string{"AdvanceTeammateTurn"}
}

func advertiseTeammates(provider *recordingProvider) {
	info := describeDefault()
	info.Capabilities = []string{storagev1.ExportCapability, storagev1.TeammateInboxCapability}
	provider.set("Describe", []any{info}, nil)
}

func newTeammateProvider() *teammateProvider {
	provider := &teammateProvider{recordingProvider: newRecordingProvider()}
	advertiseTeammates(provider.recordingProvider)
	return provider
}

func filled[T any](path string) T {
	return wire.FillValue(reflect.TypeFor[T](), path).Interface().(T)
}

func requireTeammateCall(t *testing.T, provider *teammateProvider, method string, request any) {
	t.Helper()
	calls := provider.callsTo(method)
	require.Len(t, calls, 1)
	require.Equal(t, wire.NormalizeValue(request), wire.NormalizeValue(calls[0].args[0]), "every request field reaches the provider")
	require.False(t, calls[0].hasEnvelope, "private requests leave no generic operation receipt")
}

func teammateCalls(client *wire.Client) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"ReconcileTeammateClaim": func(ctx context.Context) error {
			_, err := client.ReconcileTeammateClaim(ctx, storagev1.TeammateClaimRequest{Action: "activate"})
			return err
		},
		"AdmitTeammateInput": func(ctx context.Context) error {
			_, err := client.AdmitTeammateInput(ctx, storagev1.TeammateInput{Kind: "message"})
			return err
		},
		"ListTeammateMessages": func(ctx context.Context) error {
			_, err := client.ListTeammateMessages(ctx, storagev1.TeammatePageRequest{})
			return err
		},
		"AdvanceTeammateTurn": func(ctx context.Context) error {
			_, err := client.AdvanceTeammateTurn(ctx, storagev1.TeammateTurnRequest{Action: "claim"})
			return err
		},
	}
}

func TestTeammateMethodsRoundTripEveryField(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	require.True(t, client.TeammateInboxAvailable())
	ctx := storagev1.WithWriteEnvelope(t.Context(), storagev1.WriteEnvelope{DatasetID: testDataset, OperationID: "operation-1"})

	claimRequest := filled[storagev1.TeammateClaimRequest]("claim")
	claim := filled[storagev1.TeammateClaim]("result")
	claim.UID = claimRequest.UID
	provider.set("ReconcileTeammateClaim", []any{claim}, nil)
	gotClaim, err := client.ReconcileTeammateClaim(ctx, claimRequest)
	require.NoError(t, err)
	require.Equal(t, claim, gotClaim)
	requireTeammateCall(t, provider, "ReconcileTeammateClaim", claimRequest)

	input := filled[storagev1.TeammateInput]("input")
	input.Text = "<b>héllo &   goodbye</b>"
	receipt := filled[storagev1.TeammateReceipt]("receipt")
	provider.set("AdmitTeammateInput", []any{receipt}, nil)
	gotReceipt, err := client.AdmitTeammateInput(ctx, input)
	require.NoError(t, err)
	require.Equal(t, receipt, gotReceipt)
	requireTeammateCall(t, provider, "AdmitTeammateInput", input)

	pageRequest := filled[storagev1.TeammatePageRequest]("page")
	page := filled[storagev1.TeammatePage]("result")
	provider.set("ListTeammateMessages", []any{page}, nil)
	gotPage, err := client.ListTeammateMessages(ctx, pageRequest)
	require.NoError(t, err)
	require.Equal(t, wire.NormalizeValue(page), wire.NormalizeValue(gotPage))
	requireTeammateCall(t, provider, "ListTeammateMessages", pageRequest)

	turnRequest := filled[storagev1.TeammateTurnRequest]("turn")
	turn := filled[storagev1.TeammateTurn]("result")
	turn.EntryID = turnRequest.EntryID
	provider.set("AdvanceTeammateTurn", []any{turn}, nil)
	gotTurn, err := client.AdvanceTeammateTurn(ctx, turnRequest)
	require.NoError(t, err)
	require.Equal(t, wire.NormalizeValue(turn), wire.NormalizeValue(gotTurn))
	requireTeammateCall(t, provider, "AdvanceTeammateTurn", turnRequest)
}

func TestTeammateZeroTimesStayZero(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{EntryID: "entry-1"}}, nil)
	_, err := client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: "message"})
	require.NoError(t, err)
	input, ok := provider.callsTo("AdmitTeammateInput")[0].args[0].(storagev1.TeammateInput)
	require.True(t, ok)
	require.True(t, input.ScheduledAt.IsZero())

	provider.set("AdvanceTeammateTurn", []any{storagev1.TeammateTurn{EntryID: "entry-1"}}, nil)
	turn, err := client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{Action: "claim"})
	require.NoError(t, err)
	require.True(t, turn.LeaseUntil.IsZero())
}

func TestTeammateInboxStaysOutOfTheMandatoryContract(t *testing.T) {
	require.NotContains(t, wire.WiredFamilies(), wire.TeammateInboxFamily)
	require.NotContains(t, wire.UnservedFamilies(0), wire.TeammateInboxFamily)
	for name := range teammateCalls(nil) {
		_, ok := storagev1.LookupMethod(name)
		require.False(t, ok, name)
	}
	provider := newTeammateProvider()
	families := declaredFamilies(t, wire.ServerConfig{State: provider, Artifacts: provider})
	require.True(t, slices.IsSorted(families))
	require.Equal(t, wire.WiredFamilies(), without(families, wire.TeammateInboxFamily))
	require.Contains(t, families, wire.TeammateInboxFamily)
}

func TestTeammateInboxNeedsAnAdvertisingImplementation(t *testing.T) {
	older := newRecordingProvider()
	unimplemented := newRecordingProvider()
	advertiseTeammates(unimplemented)
	unadvertised := &teammateProvider{recordingProvider: newRecordingProvider()}
	stubbed := stubbedTeammateProvider{teammateProvider: newTeammateProvider()}
	for _, tc := range []struct {
		name     string
		config   wire.ServerConfig
		recorder *recordingProvider
	}{
		{name: "a provider without the capability", config: serveBoth(older), recorder: older},
		{name: "the capability without the methods", config: serveBoth(unimplemented), recorder: unimplemented},
		{name: "the methods without the capability", config: wire.ServerConfig{State: unadvertised}, recorder: unadvertised.recordingProvider},
		{name: "a stubbed method", config: wire.ServerConfig{State: stubbed}, recorder: stubbed.recordingProvider},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conn := wiretest.Dial(t, tc.config)
			info, server, err := wire.NewClient(conn, wire.ClientConfig{}).DescribeServer(t.Context())
			require.NoError(t, err)
			require.NotContains(t, info.Capabilities, storagev1.TeammateInboxCapability)
			negotiated := wire.NewClient(conn, wire.ClientConfig{
				Dataset: info.DatasetID, ServerRevision: int(server.ProtocolRevision), Families: server.Families, Capabilities: info.Capabilities,
			})
			require.False(t, negotiated.TeammateInboxAvailable())
			assuming := wire.NewClient(conn, wire.ClientConfig{
				Dataset: info.DatasetID, Capabilities: []string{storagev1.TeammateInboxCapability},
			})
			for name, call := range teammateCalls(negotiated) {
				err := call(t.Context())
				refusal, ok := errors.AsType[wire.UnservedFamilyError](err)
				require.True(t, ok, "%s: %v", name, err)
				require.Equal(t, wire.UnservedFamilyError{Family: wire.TeammateInboxFamily, Method: name, Undeclared: true}, refusal)
			}
			for name, call := range teammateCalls(assuming) {
				err := call(t.Context())
				require.ErrorIs(t, err, storagev1.ErrIncompatible, name)
				require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, name)
				require.Empty(t, tc.recorder.callsTo(name))
			}
			require.NoError(t, negotiated.SavePlan(t.Context(), "n", "t", &storagev1.PlanState{}), "mandatory families keep working")
		})
	}
}

func TestTeammateNegotiationRequiresTheDeclaredFamily(t *testing.T) {
	provider := newTeammateProvider()
	client := wire.NewClient(wiretest.Dial(t, wire.ServerConfig{State: provider}), wire.ClientConfig{
		Dataset: testDataset, Families: wire.WiredFamilies(), Capabilities: []string{storagev1.TeammateInboxCapability},
	})
	require.False(t, client.TeammateInboxAvailable())
	for name, call := range teammateCalls(client) {
		require.ErrorIs(t, call(t.Context()), storagev1.ErrIncompatible, name)
		require.Empty(t, provider.callsTo(name))
	}
}

func TestTeammateCapabilityLossBlocksNegotiatedClients(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	provider.set("Describe", []any{describeDefault()}, nil)
	for name, call := range teammateCalls(client) {
		err := call(t.Context())
		require.ErrorIs(t, err, storagev1.ErrIncompatible, name)
		require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, name)
		require.Empty(t, provider.callsTo(name))
	}
}

func TestTeammateErrorsCarryNoProviderText(t *testing.T) {
	for _, sentinel := range []error{
		storagev1.ErrTeammateInputTooLarge, storagev1.ErrTeammateCursorExpired, storagev1.ErrNotFound, storagev1.ErrConflict,
		storagev1.ErrDuplicateMismatch, storagev1.ErrCapacity, storagev1.ErrFenced, storagev1.ErrPreconditionFailed,
		storagev1.ErrValidation, storagev1.ErrTooLarge, storagev1.ErrNotReady, storagev1.ErrUnavailable, storagev1.ErrOutcomeUnknown,
	} {
		t.Run(sentinel.Error(), func(t *testing.T) {
			var logs bytes.Buffer
			provider := newTeammateProvider()
			client := wiretest.Serve(t, wire.ServerConfig{State: provider, Logger: slog.New(slog.NewTextHandler(&logs,
				&slog.HandlerOptions{Level: slog.LevelDebug}))})
			for name, call := range teammateCalls(client) {
				provider.set(name, nil, fmt.Errorf("%s: %w", privateTeammateRow, sentinel))
				err := call(t.Context())
				require.ErrorIs(t, err, sentinel, name)
				require.NotContains(t, err.Error(), privateTeammateRow, name)
			}
			require.NotContains(t, logs.String(), privateTeammateRow)
		})
	}

	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	for _, private := range []error{
		storagev1.ValidationErrorf("%s", privateTeammateRow), storagev1.FencedErrorf("%s", privateTeammateRow),
		storagev1.PreconditionFailedErrorf("%s", privateTeammateRow),
		storagev1.TooLargeError{What: privateTeammateRow, Size: 2, Limit: 1},
	} {
		provider.set("AdmitTeammateInput", nil, private)
		_, err := client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{})
		require.Error(t, err)
		require.NotContains(t, err.Error(), privateTeammateRow, "%T", private)
	}
}

func TestTeammateProviderFailuresAreUnknownOnlyForMutations(t *testing.T) {
	var logs bytes.Buffer
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider, Logger: slog.New(slog.NewTextHandler(&logs,
		&slog.HandlerOptions{Level: slog.LevelDebug}))})
	failure := errors.New("write failed near " + privateTeammateRow)
	for name, call := range teammateCalls(client) {
		provider.set(name, nil, failure)
		err := call(t.Context())
		require.Error(t, err)
		require.NotContains(t, err.Error(), privateTeammateRow)
		require.Equal(t, name != "ListTeammateMessages", errors.Is(err, storagev1.ErrOutcomeUnknown), name)
	}
	_, err := client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{Action: "inspect"})
	require.Error(t, err)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, "an inspection changes nothing")
	_, err = client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{Action: "inspect"})
	require.Error(t, err)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown, "an inspection changes nothing")
	_, err = client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{Action: "history", After: "cursor", PageSize: 2})
	require.Error(t, err)
	require.NotErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.Contains(t, logs.String(), "storage provider error")
	require.NotContains(t, logs.String(), privateTeammateRow)
}

func TestTeammateClientRefusesInvalidTextWithoutSending(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	for _, text := range []string{privateTeammateRow + "\x00", privateTeammateRow + "\xff"} {
		_, err := client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Text: text})
		require.ErrorIs(t, err, storagev1.ErrValidation)
		require.ErrorContains(t, err, "Text")
		require.NotContains(t, err.Error(), privateTeammateRow)
	}
	require.Empty(t, provider.callsTo("AdmitTeammateInput"))
}

func TestTeammateServerRefusesUnsafeRequests(t *testing.T) {
	provider := newTeammateProvider()
	conn := wiretest.Dial(t, wire.ServerConfig{State: provider})
	for _, tc := range []struct {
		name, body, reason string
	}{
		{name: "unknown field", body: `{"scope":{},"precondition":"new"}`, reason: wire.ReasonUnsupportedField},
		{name: "unknown scope field", body: `{"scope":{"tenant":"new"}}`, reason: wire.ReasonUnsupportedField},
		{name: "empty", body: ``, reason: wire.ReasonValidation},
		{name: "malformed", body: `{"text":"` + privateTeammateRow, reason: wire.ReasonValidation},
		{name: "trailing", body: `{"scope":{}}{}`, reason: wire.ReasonValidation},
		{name: "NUL", body: `{"scope":{},"text":"a\u0000b"}`, reason: wire.ReasonValidation},
		{name: "invalid UTF-8", body: "{\"text\":\"\xff\"}", reason: wire.ReasonValidation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := conn.Invoke(contractContext(t.Context()), admitTeammatePath,
				&storagepb.JSONValue{Json: []byte(tc.body)}, new(storagepb.JSONValue))
			code, reason := reasonOf(t, err)
			require.Equal(t, codes.InvalidArgument, code)
			require.Equal(t, tc.reason, reason)
			require.NotContains(t, err.Error(), privateTeammateRow)
		})
	}

	envelope, err := proto.Marshal(&storagepb.WriteEnvelope{DatasetId: testDataset, OperationId: "operation-1"})
	require.NoError(t, err)
	ctx := metadata.AppendToOutgoingContext(contractContext(t.Context()), wire.HeaderEnvelope, string(envelope))
	err = conn.Invoke(ctx, admitTeammatePath, &storagepb.JSONValue{Json: []byte(`{"scope":{}}`)}, new(storagepb.JSONValue))
	_, reason := reasonOf(t, err)
	require.Equal(t, wire.ReasonValidation, reason, "a private request never gets a generic receipt")

	err = conn.Invoke(datasetContext(t.Context(), "dataset-other"), admitTeammatePath,
		&storagepb.JSONValue{Json: []byte(`{"scope":{}}`)}, new(storagepb.JSONValue))
	_, reason = reasonOf(t, err)
	require.Equal(t, wire.ReasonDatasetMismatch, reason)
	require.Empty(t, provider.callsTo("AdmitTeammateInput"))
}

func TestTeammateClientRefusesAnotherRecordsResponse(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	scope := storagev1.TeammateScope{Namespace: "n", UID: "uid-1"}

	provider.set("ReconcileTeammateClaim", []any{storagev1.TeammateClaim{UID: "uid-2"}}, nil)
	claim, err := client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{TeammateScope: scope, Action: "activate"})
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	require.Zero(t, claim)
	_, err = client.ReconcileTeammateClaim(t.Context(), storagev1.TeammateClaimRequest{TeammateScope: scope, Action: "inspect"})
	require.ErrorIs(t, err, storagev1.ErrIncompatible)

	provider.set("AdvanceTeammateTurn", []any{storagev1.TeammateTurn{
		EntryID: "entry-2", Messages: []storagev1.TeammateMessage{{Text: privateTeammateRow}},
	}}, nil)
	turn, err := client.AdvanceTeammateTurn(t.Context(), storagev1.TeammateTurnRequest{
		TeammateScope: scope, Action: "replay", EntryID: "entry-1",
	})
	require.Error(t, err)
	require.NotContains(t, err.Error(), privateTeammateRow)
	require.Zero(t, turn)

	provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{}}, nil)
	_, err = client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{TeammateScope: scope})
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown, "a receipt without an entry acknowledges nothing")
}

func TestTeammatePagesFitOneMessageWithoutSkipping(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	text := strings.Repeat("x", wire.MaxMessageBytes/3)
	messages := make([]storagev1.TeammateMessage, 4)
	for index := range messages {
		messages[index] = storagev1.TeammateMessage{ID: fmt.Sprintf("message-%d", index), Order: int64(index), Text: text}
	}
	provider.set("ListTeammateMessages", []any{storagev1.TeammatePage{Messages: messages, Next: "message-3"}}, nil)

	page, err := client.ListTeammateMessages(t.Context(), storagev1.TeammatePageRequest{Limit: 4})
	require.NoError(t, err)
	require.Len(t, page.Messages, 2)
	require.Equal(t, "message-1", page.Next, "the cursor resumes at the first message left out")
	require.Equal(t, "message-1", page.Messages[1].ID)
}

func TestTeammateSkippedWakeAcknowledgement(t *testing.T) {
	provider := newTeammateProvider()
	client := wiretest.Serve(t, wire.ServerConfig{State: provider})
	receipt := storagev1.TeammateReceipt{State: "SkippedWaiting"}
	provider.set("AdmitTeammateInput", []any{receipt}, nil)
	wake := storagev1.TeammateInput{Kind: "wake", ScheduledAt: time.Now().UTC()}
	for range 2 {
		got, err := client.AdmitTeammateInput(t.Context(), wake)
		require.NoError(t, err)
		require.Equal(t, receipt, got)
	}
	_, err := client.AdmitTeammateInput(t.Context(), storagev1.TeammateInput{Kind: "message"})
	require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	for _, state := range []string{"", "Queued", "Skipped"} {
		provider.set("AdmitTeammateInput", []any{storagev1.TeammateReceipt{State: state}}, nil)
		_, err = client.AdmitTeammateInput(t.Context(), wake)
		require.ErrorIs(t, err, storagev1.ErrOutcomeUnknown)
	}
}

func TestTeammateInboxRequiresRevision14(t *testing.T) {
	provider := newTeammateProvider()
	client := wire.NewClient(wiretest.Dial(t, wire.ServerConfig{State: provider}), wire.ClientConfig{
		Dataset: testDataset, ServerRevision: 13, Families: []string{wire.TeammateInboxFamily}, Capabilities: []string{storagev1.TeammateInboxCapability},
	})
	require.False(t, client.TeammateInboxAvailable())
	for name, call := range teammateCalls(client) {
		require.ErrorIs(t, call(t.Context()), storagev1.ErrIncompatible, name)
		require.Empty(t, provider.callsTo(name))
	}
}
