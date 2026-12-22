package v1

import (
	"context"
	"errors"
	"time"
)

const (
	TeammateInboxCapability  = "teammateInbox.v1"
	TeammateEventsCapability = "teammateEvents.v1"
)

const TeammateInputKindEvent = "event"

var ErrTeammateInputTooLarge = errors.New("teammate message exceeds framed limit")
var ErrTeammateCursorExpired = errors.New("teammate cursor expired")

type TeammateScope struct {
	Namespace, UID, Issuer, Subject string
	Generation                      int64
	Fence                           ControllerEpochFence
}

type TeammateClaimRequest struct {
	RetainEpochsSet bool
	TeammateScope
	Action, AgentUID, ServiceAccountUID                                          string
	StopGeneration                                                               int64
	HourlyLimit, WakeHourlyLimit, WakeDailyLimit, RotateAtMessages, RetainEpochs int64
	MaxAge                                                                       time.Duration
}

type TeammateClaim struct {
	UID, AgentUID, ServiceAccountUID, State, ActiveEntryID string
	Generation, StopGeneration, Epoch, Queued              int64
}

type TeammateInput struct {
	TeammateScope
	Kind, Key, Text  string
	ScheduledAt      time.Time
	EventActiveUntil time.Time
}

type TeammateReceipt struct {
	EntryID string `json:"entryID"`
	State   string `json:"state"`
}

type TeammateMessage struct {
	ID        string    `json:"id"`
	EntryID   string    `json:"entryID"`
	Order     int64     `json:"order"`
	Epoch     int64     `json:"epoch"`
	Kind      string    `json:"kind"`
	Role      string    `json:"role"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

type TeammatePageRequest struct {
	TeammateScope
	After string
	Limit int
}

type TeammatePage struct {
	Messages []TeammateMessage `json:"messages"`
	Next     string            `json:"next,omitempty"`
}

type TeammateTurnRequest struct {
	TeammateScope
	Action, EntryID, TaskName, TaskUID, AttemptID, Reply, Outcome, SoulDigest, CharterDigest string
	ClaimGeneration, Epoch, StopGeneration                                                   int64
	LeaseDuration                                                                            time.Duration
	After                                                                                    string
	PageSize                                                                                 int
}

type TeammateTurn struct {
	EntryID, TaskName, TaskUID, AttemptID, State, Outcome, SoulDigest, CharterDigest string
	ClaimGeneration, Epoch, StopGeneration                                           int64
	LeaseUntil                                                                       time.Time
	Messages                                                                         []TeammateMessage
	Next                                                                             string
}

type TeammateInboxStore interface {
	ReconcileTeammateClaim(context.Context, TeammateClaimRequest) (TeammateClaim, error)
	AdmitTeammateInput(context.Context, TeammateInput) (TeammateReceipt, error)
	ListTeammateMessages(context.Context, TeammatePageRequest) (TeammatePage, error)
	AdvanceTeammateTurn(context.Context, TeammateTurnRequest) (TeammateTurn, error)
}
