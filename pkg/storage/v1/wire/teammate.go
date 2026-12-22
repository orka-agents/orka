package wire

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
	"github.com/orka-agents/orka/pkg/storage/v1/wire/storagepb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
)

const TeammateInboxFamily = "TeammateInboxStore"

const (
	teammateServiceName    = "orka.storage.v1.TeammateInbox"
	teammateActionInspect  = "inspect"
	teammateActionHistory  = "history"
	maxTeammatePageBytes   = MaxMessageBytes - 64<<10
	teammateServerMetadata = "orka/storage/v1/teammate"
)

var _ storagev1.TeammateInboxStore = (*Client)(nil)

var (
	methodReconcileTeammateClaim = teammateMethod("ReconcileTeammateClaim", storagev1.MethodAdmin)
	methodAdmitTeammateInput     = teammateMethod("AdmitTeammateInput", storagev1.MethodAdmin)
	methodListTeammateMessages   = teammateMethod("ListTeammateMessages", storagev1.MethodRead)
	methodAdvanceTeammateTurn    = teammateMethod("AdvanceTeammateTurn", storagev1.MethodAdmin)
)

var teammateMethodsByFullName = map[string]*method{
	methodReconcileTeammateClaim.fullName: &methodReconcileTeammateClaim,
	methodAdmitTeammateInput.fullName:     &methodAdmitTeammateInput,
	methodListTeammateMessages.fullName:   &methodListTeammateMessages,
	methodAdvanceTeammateTurn.fullName:    &methodAdvanceTeammateTurn,
}

var (
	errTeammateResponse = errors.New("the Teammate response is malformed")
	errTeammateIdentity = errors.New("the Teammate response names another record")
	errTeammateProvider = errors.New("the Teammate inbox provider failed")
)

func teammateMethod(name string, kind storagev1.MethodKind) method {
	return method{
		name: name, fullName: "/" + teammateServiceName + "/" + name, kind: kind, class: storagev1.CallInteractive,
		since: 14, stream: streamNone, contract: storagev1.StateContract, family: TeammateInboxFamily,
	}
}

func isTeammateMethod(name string) bool {
	return teammateMethodsByFullName["/"+teammateServiceName+"/"+name] != nil
}

func isTeammateCapability(capability string) bool {
	return capability == storagev1.TeammateInboxCapability || capability == storagev1.TeammateEventsCapability
}

func teammateEventsMissing() error {
	return fmt.Errorf("%w: the storage provider does not serve %s", storagev1.ErrIncompatible, storagev1.TeammateEventsCapability)
}

func teammateCall(m method, action string) *method {
	if action == teammateActionInspect || action == teammateActionHistory {
		m.kind = storagev1.MethodRead
	}
	return &m
}

type teammateScopeWire struct {
	Namespace  string                         `json:"namespace"`
	UID        string                         `json:"uid"`
	Issuer     string                         `json:"issuer,omitempty"`
	Subject    string                         `json:"subject,omitempty"`
	Generation int64                          `json:"generation,omitempty"`
	Fence      storagev1.ControllerEpochFence `json:"fence"`
}

type teammateClaimRequestWire struct {
	RetainEpochsSet   bool              `json:"retainEpochsSet,omitempty"`
	Scope             teammateScopeWire `json:"scope"`
	Action            string            `json:"action"`
	AgentUID          string            `json:"agentUID,omitempty"`
	ServiceAccountUID string            `json:"serviceAccountUID,omitempty"`
	StopGeneration    int64             `json:"stopGeneration,omitempty"`
	HourlyLimit       int64             `json:"hourlyLimit,omitempty"`
	WakeHourlyLimit   int64             `json:"wakeHourlyLimit,omitempty"`
	WakeDailyLimit    int64             `json:"wakeDailyLimit,omitempty"`
	RotateAtMessages  int64             `json:"rotateAtMessages,omitempty"`
	RetainEpochs      int64             `json:"retainEpochs,omitempty"`
	MaxAge            time.Duration     `json:"maxAgeNanos,omitempty"`
}

func teammateClaimRequestToWire(request storagev1.TeammateClaimRequest) teammateClaimRequestWire {
	return teammateClaimRequestWire{
		Scope: teammateScopeWire(request.TeammateScope), Action: request.Action,
		AgentUID: request.AgentUID, ServiceAccountUID: request.ServiceAccountUID, StopGeneration: request.StopGeneration,
		HourlyLimit: request.HourlyLimit, WakeHourlyLimit: request.WakeHourlyLimit, WakeDailyLimit: request.WakeDailyLimit,
		RotateAtMessages: request.RotateAtMessages, RetainEpochs: request.RetainEpochs, RetainEpochsSet: request.RetainEpochsSet, MaxAge: request.MaxAge,
	}
}

func (w teammateClaimRequestWire) request() storagev1.TeammateClaimRequest {
	return storagev1.TeammateClaimRequest{
		TeammateScope: storagev1.TeammateScope(w.Scope), Action: w.Action,
		AgentUID: w.AgentUID, ServiceAccountUID: w.ServiceAccountUID, StopGeneration: w.StopGeneration,
		HourlyLimit: w.HourlyLimit, WakeHourlyLimit: w.WakeHourlyLimit, WakeDailyLimit: w.WakeDailyLimit,
		RotateAtMessages: w.RotateAtMessages, RetainEpochs: w.RetainEpochs, RetainEpochsSet: w.RetainEpochsSet, MaxAge: w.MaxAge,
	}
}

type teammateInputWire struct {
	Scope            teammateScopeWire `json:"scope"`
	Kind             string            `json:"kind"`
	Key              string            `json:"key,omitempty"`
	Text             string            `json:"text,omitempty"`
	ScheduledAt      time.Time         `json:"scheduledAt,omitzero"`
	EventActiveUntil time.Time         `json:"eventActiveUntil,omitzero"`
}

func teammateInputToWire(input storagev1.TeammateInput) teammateInputWire {
	return teammateInputWire{
		Scope: teammateScopeWire(input.TeammateScope), Kind: input.Kind, Key: input.Key, Text: input.Text,
		ScheduledAt:      input.ScheduledAt.UTC(),
		EventActiveUntil: input.EventActiveUntil.UTC(),
	}
}

func (w teammateInputWire) request() storagev1.TeammateInput {
	return storagev1.TeammateInput{
		TeammateScope: storagev1.TeammateScope(w.Scope), Kind: w.Kind, Key: w.Key, Text: w.Text,
		ScheduledAt:      w.ScheduledAt.UTC(),
		EventActiveUntil: w.EventActiveUntil.UTC(),
	}
}

type teammatePageRequestWire struct {
	Scope teammateScopeWire `json:"scope"`
	After string            `json:"after,omitempty"`
	Limit int               `json:"limit,omitempty"`
}

func teammatePageRequestToWire(request storagev1.TeammatePageRequest) teammatePageRequestWire {
	return teammatePageRequestWire{Scope: teammateScopeWire(request.TeammateScope), After: request.After, Limit: request.Limit}
}

func (w teammatePageRequestWire) request() storagev1.TeammatePageRequest {
	return storagev1.TeammatePageRequest{TeammateScope: storagev1.TeammateScope(w.Scope), After: w.After, Limit: w.Limit}
}

type teammateTurnRequestWire struct {
	Scope           teammateScopeWire `json:"scope"`
	Action          string            `json:"action"`
	EntryID         string            `json:"entryID,omitempty"`
	TaskName        string            `json:"taskName,omitempty"`
	TaskUID         string            `json:"taskUID,omitempty"`
	AttemptID       string            `json:"attemptID,omitempty"`
	Reply           string            `json:"reply,omitempty"`
	Outcome         string            `json:"outcome,omitempty"`
	SoulDigest      string            `json:"soulDigest,omitempty"`
	CharterDigest   string            `json:"charterDigest,omitempty"`
	ClaimGeneration int64             `json:"claimGeneration,omitempty"`
	Epoch           int64             `json:"epoch,omitempty"`
	StopGeneration  int64             `json:"stopGeneration,omitempty"`
	LeaseDuration   time.Duration     `json:"leaseNanos,omitempty"`
	After           string            `json:"after,omitempty"`
	PageSize        int               `json:"pageSize,omitempty"`
}

func teammateTurnRequestToWire(request storagev1.TeammateTurnRequest) teammateTurnRequestWire {
	return teammateTurnRequestWire{
		Scope: teammateScopeWire(request.TeammateScope), Action: request.Action,
		EntryID: request.EntryID, TaskName: request.TaskName, TaskUID: request.TaskUID, AttemptID: request.AttemptID,
		Reply: request.Reply, Outcome: request.Outcome, SoulDigest: request.SoulDigest, CharterDigest: request.CharterDigest,
		ClaimGeneration: request.ClaimGeneration, Epoch: request.Epoch, StopGeneration: request.StopGeneration,
		LeaseDuration: request.LeaseDuration, After: request.After, PageSize: request.PageSize,
	}
}

func (w teammateTurnRequestWire) request() storagev1.TeammateTurnRequest {
	return storagev1.TeammateTurnRequest{
		TeammateScope: storagev1.TeammateScope(w.Scope), Action: w.Action,
		EntryID: w.EntryID, TaskName: w.TaskName, TaskUID: w.TaskUID, AttemptID: w.AttemptID,
		Reply: w.Reply, Outcome: w.Outcome, SoulDigest: w.SoulDigest, CharterDigest: w.CharterDigest,
		ClaimGeneration: w.ClaimGeneration, Epoch: w.Epoch, StopGeneration: w.StopGeneration,
		LeaseDuration: w.LeaseDuration, After: w.After, PageSize: w.PageSize,
	}
}

type teammateClaimWire struct {
	UID               string `json:"uid"`
	AgentUID          string `json:"agentUID,omitempty"`
	ServiceAccountUID string `json:"serviceAccountUID,omitempty"`
	State             string `json:"state,omitempty"`
	ActiveEntryID     string `json:"activeEntryID,omitempty"`
	Generation        int64  `json:"generation,omitempty"`
	StopGeneration    int64  `json:"stopGeneration,omitempty"`
	Epoch             int64  `json:"epoch,omitempty"`
	Queued            int64  `json:"queued,omitempty"`
}

type teammateTurnWire struct {
	EntryID         string                      `json:"entryID"`
	TaskName        string                      `json:"taskName,omitempty"`
	TaskUID         string                      `json:"taskUID,omitempty"`
	AttemptID       string                      `json:"attemptID,omitempty"`
	State           string                      `json:"state,omitempty"`
	Outcome         string                      `json:"outcome,omitempty"`
	SoulDigest      string                      `json:"soulDigest,omitempty"`
	CharterDigest   string                      `json:"charterDigest,omitempty"`
	ClaimGeneration int64                       `json:"claimGeneration,omitempty"`
	Epoch           int64                       `json:"epoch,omitempty"`
	StopGeneration  int64                       `json:"stopGeneration,omitempty"`
	LeaseUntil      time.Time                   `json:"leaseUntil,omitzero"`
	Messages        []storagev1.TeammateMessage `json:"messages,omitempty"`
	Next            string                      `json:"next,omitempty"`
}

func (c *Client) TeammateInboxAvailable() bool {
	return c.serverRevision >= methodAdvanceTeammateTurn.since && c.teammateInbox && (c.declared == nil || c.declared[TeammateInboxFamily])
}

func (c *Client) TeammateEventsAvailable() bool {
	return c.teammateEvents && c.TeammateInboxAvailable()
}

func (c *Client) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	m := teammateCall(methodReconcileTeammateClaim, request.Action)
	claim, err := callTeammate[teammateClaimWire](ctx, c, m, teammateClaimRequestToWire(request))
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if claim.UID != "" && claim.UID != request.UID {
		return storagev1.TeammateClaim{}, c.responseError(m, errTeammateIdentity)
	}
	return storagev1.TeammateClaim(claim), nil
}

func (c *Client) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	if input.Kind == storagev1.TeammateInputKindEvent && !c.TeammateEventsAvailable() {
		return storagev1.TeammateReceipt{}, teammateEventsMissing()
	}
	receipt, err := callTeammate[storagev1.TeammateReceipt](ctx, c, &methodAdmitTeammateInput, teammateInputToWire(input))
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	if receipt.EntryID == "" && (input.Kind != "wake" || !strings.HasPrefix(receipt.State, "Skipped") || receipt.State == "Skipped") {
		return storagev1.TeammateReceipt{}, c.responseError(&methodAdmitTeammateInput, errTeammateResponse)
	}
	return receipt, nil
}

func (c *Client) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	page, err := callTeammate[storagev1.TeammatePage](ctx, c, &methodListTeammateMessages, teammatePageRequestToWire(request))
	if err != nil {
		return storagev1.TeammatePage{}, err
	}
	utcTeammateMessages(page.Messages)
	return page, nil
}

func (c *Client) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	m := teammateCall(methodAdvanceTeammateTurn, request.Action)
	turn, err := callTeammate[teammateTurnWire](ctx, c, m, teammateTurnRequestToWire(request))
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if request.EntryID != "" && turn.EntryID != "" && turn.EntryID != request.EntryID {
		return storagev1.TeammateTurn{}, c.responseError(m, errTeammateIdentity)
	}
	turn.LeaseUntil = turn.LeaseUntil.UTC()
	utcTeammateMessages(turn.Messages)
	return storagev1.TeammateTurn(turn), nil
}

func utcTeammateMessages(messages []storagev1.TeammateMessage) {
	for index := range messages {
		messages[index].CreatedAt = messages[index].CreatedAt.UTC()
	}
}

func callTeammate[Resp any](ctx context.Context, c *Client, m *method, request any) (Resp, error) {
	var none Resp
	if !c.TeammateInboxAvailable() {
		return none, UnservedFamilyError{Family: m.family, Method: m.name, Undeclared: true}
	}
	if problem, found := teammateTextProblem(reflect.ValueOf(request), "", false); found {
		return none, storagev1.ValidationErrorf("%s request field %s", m.name, problem)
	}
	payload, err := teammateToWire(request)
	if err != nil {
		return none, storagev1.ValidationErrorf("%s request cannot be encoded", m.name)
	}
	response := new(storagepb.JSONValue)
	if err := c.invoke(ctx, m, payload, func(ctx context.Context, opts ...grpc.CallOption) error {
		return c.teammates.Invoke(ctx, m.fullName, payload, response, append([]grpc.CallOption{grpc.StaticMethod()}, opts...)...)
	}); err != nil {
		return none, err
	}
	var decoded Resp
	if err := json.Unmarshal(response.GetJson(), &decoded); err != nil {
		return none, c.responseError(m, errTeammateResponse)
	}
	return decoded, nil
}

func teammateToWire(value any) (*storagepb.JSONValue, error) {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, errors.New("the Teammate record cannot be encoded")
	}
	return &storagepb.JSONValue{Json: body.Bytes()}, nil
}

func teammatePageToWire(page storagev1.TeammatePage) (*storagepb.JSONValue, error) {
	encoded, err := teammateToWire(page)
	for err == nil && len(encoded.GetJson()) > maxTeammatePageBytes && len(page.Messages) > 1 {
		page.Messages = page.Messages[:len(page.Messages)/2]
		page.Next = page.Messages[len(page.Messages)-1].ID
		encoded, err = teammateToWire(page)
	}
	return encoded, err
}

func teammateFromWire[Req any](payload *storagepb.JSONValue) (Req, error) {
	var none, known, request Req
	raw := payload.GetJson()
	if !utf8.Valid(raw) || json.Unmarshal(raw, &known) != nil {
		return none, validationStatus("the Teammate request cannot be decoded")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return none, unsupportedFieldStatus()
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return none, validationStatus("the Teammate request cannot be decoded")
	}
	if problem, found := teammateTextProblem(reflect.ValueOf(request), "", false); found {
		return none, validationStatus("the request field " + problem)
	}
	return request, nil
}

func teammateTextProblem(value reflect.Value, path string, allowNUL bool) (problem string, found bool) {
	switch value.Kind() {
	case reflect.String:
		text := value.String()
		if !utf8.ValidString(text) {
			return path + " is not valid UTF-8", true
		}
		if !allowNUL && strings.IndexByte(text, 0) >= 0 {
			return path + " contains U+0000", true
		}
	case reflect.Struct:
		for index := range value.NumField() {
			name := value.Type().Field(index).Name
			if path != "" {
				name = path + "." + name
			}
			if problem, found = teammateTextProblem(value.Field(index), name, allowNUL); found {
				return problem, true
			}
		}
	case reflect.Slice:
		for index := range value.Len() {
			if problem, found = teammateTextProblem(value.Index(index), path+"["+strconv.Itoa(index)+"]", allowNUL); found {
				return problem, true
			}
		}
	default:
	}
	return "", false
}

func privateTeammateError(err error) error {
	for _, entry := range outcomeReasons {
		if errors.Is(err, entry.sentinel) {
			return entry.sentinel
		}
	}
	for _, sentinel := range []error{storagev1.ErrTeammateInputTooLarge, storagev1.ErrTeammateCursorExpired} {
		if errors.Is(err, sentinel) {
			return sentinel
		}
	}
	switch {
	case errors.Is(err, storagev1.ErrFenced):
		return storagev1.FencedErrorf("the Teammate request is fenced")
	case errors.Is(err, storagev1.ErrPreconditionFailed):
		return storagev1.PreconditionFailedErrorf("the Teammate record changed")
	case errors.Is(err, storagev1.ErrTooLarge):
		return storagev1.ErrTooLarge
	case errors.Is(err, storagev1.ErrValidation):
		return storagev1.ValidationErrorf("the Teammate request is invalid")
	}
	for _, entry := range sentinelReasons {
		if errors.Is(err, entry.sentinel) {
			return entry.sentinel
		}
	}
	if errors.Is(err, storagev1.ErrConflict) {
		return storagev1.ErrConflict
	}
	return errTeammateProvider
}

func servedTeammateInbox(state storagev1.StateProvider) storagev1.TeammateInboxStore {
	inbox, ok := state.(storagev1.TeammateInboxStore)
	if !ok {
		return nil
	}
	if partial, ok := state.(PartialProvider); ok && slices.ContainsFunc(partial.UnimplementedMethods(), isTeammateMethod) {
		return nil
	}
	return inbox
}

type teammateInboxServer interface {
	teammateInbox() (storagev1.TeammateInboxStore, error)
}

func (s *Server) teammateInbox() (storagev1.TeammateInboxStore, error) {
	described := s.described.Load()
	switch {
	case s.teammates == nil:
		return nil, storagev1.ErrIncompatible
	case described == nil:
		return nil, storagev1.ErrUnavailable
	case !described.teammates:
		return nil, storagev1.ErrIncompatible
	default:
		return s.teammates, nil
	}
}

func (s *Server) requireTeammateEvents() error {
	described := s.described.Load()
	switch {
	case described == nil:
		return storagev1.ErrUnavailable
	case !described.events:
		return teammateEventsMissing()
	default:
		return nil
	}
}

func teammateServiceDesc() *grpc.ServiceDesc {
	return &grpc.ServiceDesc{
		ServiceName: teammateServiceName,
		HandlerType: (*teammateInboxServer)(nil),
		Methods: []grpc.MethodDesc{
			teammateHandler(&methodReconcileTeammateClaim,
				func(ctx context.Context, inbox storagev1.TeammateInboxStore, request teammateClaimRequestWire) (any, error) {
					claim, err := inbox.ReconcileTeammateClaim(ctx, request.request())
					return teammateClaimWire(claim), err
				}),
			teammateHandler(&methodAdmitTeammateInput,
				func(ctx context.Context, inbox storagev1.TeammateInboxStore, request teammateInputWire) (any, error) {
					return inbox.AdmitTeammateInput(ctx, request.request())
				}),
			teammateHandler(&methodListTeammateMessages,
				func(ctx context.Context, inbox storagev1.TeammateInboxStore, request teammatePageRequestWire) (any, error) {
					return inbox.ListTeammateMessages(ctx, request.request())
				}),
			teammateHandler(&methodAdvanceTeammateTurn,
				func(ctx context.Context, inbox storagev1.TeammateInboxStore, request teammateTurnRequestWire) (any, error) {
					turn, err := inbox.AdvanceTeammateTurn(ctx, request.request())
					return teammateTurnWire(turn), err
				}),
		},
		Metadata: teammateServerMetadata,
	}
}

type teammateServe[Req any] func(ctx context.Context, inbox storagev1.TeammateInboxStore, request Req) (any, error)

func teammateHandler[Req any](m *method, serve teammateServe[Req]) grpc.MethodDesc {
	return grpc.MethodDesc{
		MethodName: m.name,
		Handler: func(srv any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			payload := new(storagepb.JSONValue)
			if err := decode(payload); err != nil {
				return nil, err
			}
			server, ok := srv.(*Server)
			if !ok {
				return nil, errorStatus(codes.FailedPrecondition, ReasonIncompatible, storagev1.ErrIncompatible.Error(), nil)
			}
			handle := func(ctx context.Context, request any) (any, error) {
				body, _ := request.(*storagepb.JSONValue)
				return serveTeammate(ctx, server, m, body, serve)
			}
			if interceptor == nil {
				return handle(ctx, payload)
			}
			return interceptor(ctx, payload, &grpc.UnaryServerInfo{Server: srv, FullMethod: m.fullName}, handle)
		},
	}
}

func serveTeammate[Req any](ctx context.Context, server *Server, m *method, payload *storagepb.JSONValue,
	serve teammateServe[Req]) (any, error) {
	if err := server.requireIntercepted(ctx); err != nil {
		return nil, err
	}
	inbox, err := server.teammateInbox()
	if err != nil {
		return nil, err
	}
	request, err := teammateFromWire[Req](payload)
	if err != nil {
		return nil, err
	}
	if input, ok := any(request).(teammateInputWire); ok && input.Kind == storagev1.TeammateInputKindEvent {
		if err := server.requireTeammateEvents(); err != nil {
			return nil, err
		}
	}
	response, err := serve(ctx, inbox, request)
	if err != nil {
		return nil, privateTeammateError(err)
	}
	if problem, found := teammateTextProblem(reflect.ValueOf(response), "", true); found {
		return nil, server.encodeError(ctx, m, errors.New("response field "+problem))
	}
	var encoded *storagepb.JSONValue
	if page, ok := response.(storagev1.TeammatePage); ok {
		encoded, err = teammatePageToWire(page)
	} else {
		encoded, err = teammateToWire(response)
	}
	if err != nil {
		return nil, server.encodeError(ctx, m, err)
	}
	return encoded, nil
}
