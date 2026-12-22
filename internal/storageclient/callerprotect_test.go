package storageclient

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/orka-agents/orka/internal/events"
	"github.com/orka-agents/orka/internal/store"
)

func (s *digestCheckingStore) UpdateMemory(ctx context.Context, memory *store.Memory) error {
	s.check(ctx, "UpdateMemory", memory)
	return s.Store.UpdateMemory(ctx, memory)
}

func (s *digestCheckingStore) RetryGatewayEvent(ctx context.Context, namespace, id, owner, reason string, nextAttemptAt time.Time) error {
	s.check(ctx, "RetryGatewayEvent", namespace, id, owner, reason, nextAttemptAt)
	return s.Store.RetryGatewayEvent(ctx, namespace, id, owner, reason, nextAttemptAt)
}

func (s *digestCheckingStore) AdmitGatewayEvent(ctx context.Context, admission store.GatewayEventAdmission) (*store.GatewayEvent, bool, error) {
	s.check(ctx, "AdmitGatewayEvent", admission)
	return s.Store.AdmitGatewayEvent(ctx, admission)
}

func (s *digestCheckingStore) CreateGatewayDelivery(ctx context.Context, delivery *store.GatewayDelivery) (*store.GatewayDelivery, bool, error) {
	s.check(ctx, "CreateGatewayDelivery", delivery)
	return s.Store.CreateGatewayDelivery(ctx, delivery)
}

func (s *digestCheckingStore) EnqueueGatewayMessage(ctx context.Context, request store.GatewayMessageEnqueue) (*store.GatewayDelivery, bool, error) {
	s.check(ctx, "EnqueueGatewayMessage", request)
	return s.Store.EnqueueGatewayMessage(ctx, request)
}

func (s *digestCheckingStore) SaveThreatModel(ctx context.Context, model *store.ThreatModel) error {
	s.check(ctx, "SaveThreatModel", model)
	return s.Store.SaveThreatModel(ctx, model)
}

func (s *digestCheckingStore) RecordUsage(ctx context.Context, observation store.UsageObservation) error {
	s.check(ctx, "RecordUsage", observation)
	return s.Store.RecordUsage(ctx, observation)
}

func (s *digestCheckingStore) AppendExecutionEvent(ctx context.Context, event *store.ExecutionEvent) (*store.ExecutionEvent, error) {
	s.check(ctx, "AppendExecutionEvent", event)
	return s.Store.AppendExecutionEvent(ctx, event)
}

func (s *digestCheckingStore) ReviewMemoryProposal(ctx context.Context, review store.MemoryProposalReview) error {
	s.check(ctx, "ReviewMemoryProposal", review)
	return s.Store.ReviewMemoryProposal(ctx, review)
}

func (s *digestCheckingStore) SaveThreatModelIfVersion(ctx context.Context, model *store.ThreatModel, expectedVersion int64) error {
	s.check(ctx, "SaveThreatModelIfVersion", model, expectedVersion)
	return s.Store.SaveThreatModelIfVersion(ctx, model, expectedVersion)
}

func (s *digestCheckingStore) ExpireGatewayEvent(ctx context.Context, namespace, id, owner, reason string, now time.Time) error {
	s.check(ctx, "ExpireGatewayEvent", namespace, id, owner, reason, now)
	return s.Store.ExpireGatewayEvent(ctx, namespace, id, owner, reason, now)
}

func (s *digestCheckingStore) ExpireGatewayEventWithDelivery(
	ctx context.Context, projection store.GatewayExpiryProjection,
) (*store.GatewayDelivery, bool, error) {
	s.check(ctx, "ExpireGatewayEventWithDelivery", projection)
	return s.Store.ExpireGatewayEventWithDelivery(ctx, projection)
}

func (s *digestCheckingStore) MarkExpiredGatewayEventDeadLettered(ctx context.Context, namespace, id, reason string, now time.Time) error {
	s.check(ctx, "MarkExpiredGatewayEventDeadLettered", namespace, id, reason, now)
	return s.Store.MarkExpiredGatewayEventDeadLettered(ctx, namespace, id, reason, now)
}

func (s *digestCheckingStore) ProjectGatewayTerminal(
	ctx context.Context, projection store.GatewayTerminalProjection,
) (*store.GatewayDelivery, bool, error) {
	s.check(ctx, "ProjectGatewayTerminal", projection)
	return s.Store.ProjectGatewayTerminal(ctx, projection)
}

func (s *digestCheckingStore) MarkGatewayDeliveryDelivered(
	ctx context.Context, namespace, id, owner, providerMessageID string, now time.Time,
) error {
	s.check(ctx, "MarkGatewayDeliveryDelivered", namespace, id, owner, providerMessageID, now)
	return s.Store.MarkGatewayDeliveryDelivered(ctx, namespace, id, owner, providerMessageID, now)
}

func (s *digestCheckingStore) ScheduleGatewayDeliveryRetry(
	ctx context.Context, namespace, id, owner, reason string, nextAttemptAt time.Time,
) error {
	s.check(ctx, "ScheduleGatewayDeliveryRetry", namespace, id, owner, reason, nextAttemptAt)
	return s.Store.ScheduleGatewayDeliveryRetry(ctx, namespace, id, owner, reason, nextAttemptAt)
}

func (s *digestCheckingStore) MarkGatewayDeliveryTerminal(
	ctx context.Context, namespace, id, owner string, state store.GatewayDeliveryState, reason string, now time.Time,
) error {
	s.check(ctx, "MarkGatewayDeliveryTerminal", namespace, id, owner, state, reason, now)
	return s.Store.MarkGatewayDeliveryTerminal(ctx, namespace, id, owner, state, reason, now)
}

const secretText = "dial failed: password=correct-horse-battery-staple rejected"

func protectedEvent() *store.ExecutionEvent {
	return &store.ExecutionEvent{
		Namespace: "tenant", StreamType: store.ExecutionEventStreamTypeTask, StreamID: "task", TaskName: "task",
		Type: events.ExecutionEventTypePlanUpdated, Summary: "planned", CreatedAt: callerStamp,
	}
}

func TestCallerEnvelopeRefusesARequestTheClientWouldProtect(t *testing.T) {
	long := strings.Repeat("r", gatewayReasonBytes+1)
	cases := map[string]struct {
		method string
		write  func(*testing.T, *lossyFixture) (func(*testing.T), error)
	}{
		"memory content with a credential": {"CreateMemory", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			memory := &store.Memory{ID: "mem-caller", Namespace: "tenant", Content: secretText, CreatedAt: callerStamp, UpdatedAt: callerStamp}
			err := f.client.CreateMemory(callerEnvelope(t, t.Context(), f, "CreateMemory", memory), memory)
			return func(t *testing.T) {
				if memory.Content != secretText {
					t.Fatalf("the caller's memory changed: %q", memory.Content)
				}
			}, err
		}},
		"memory update with a credential": {"UpdateMemory", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			memory := &store.Memory{ID: "mem-caller", Namespace: "tenant", Content: secretText, UpdatedAt: callerStamp}
			return nil, f.client.UpdateMemory(callerEnvelope(t, t.Context(), f, "UpdateMemory", memory), memory)
		}},
		"gateway reason over its limit": {"RetryGatewayEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			ctx := callerEnvelope(t, t.Context(), f, "RetryGatewayEvent", "tenant", "event", "owner", long, callerStamp)
			return nil, f.client.RetryGatewayEvent(ctx, "tenant", "event", "owner", long, callerStamp)
		}},
		"gateway reason with a credential": {"RetryGatewayEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			ctx := callerEnvelope(t, t.Context(), f, "RetryGatewayEvent", "tenant", "event", "owner", secretText, callerStamp)
			return nil, f.client.RetryGatewayEvent(ctx, "tenant", "event", "owner", secretText, callerStamp)
		}},
		"gateway admission with a credential in its state message": {"AdmitGatewayEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			admission := store.GatewayEventAdmission{Event: store.GatewayEvent{Namespace: "tenant", ID: "event", StateMessage: secretText}}
			_, _, err := f.client.AdmitGatewayEvent(callerEnvelope(t, t.Context(), f, "AdmitGatewayEvent", admission), admission)
			return nil, err
		}},
		"gateway delivery error with a credential": {"CreateGatewayDelivery", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			delivery := &store.GatewayDelivery{Namespace: "tenant", ID: "delivery", LastError: secretText}
			_, _, err := f.client.CreateGatewayDelivery(callerEnvelope(t, t.Context(), f, "CreateGatewayDelivery", delivery), delivery)
			return func(t *testing.T) {
				if delivery.LastError != secretText {
					t.Fatalf("the caller's delivery changed: %q", delivery.LastError)
				}
			}, err
		}},
		"gateway message with a credential": {"EnqueueGatewayMessage", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			request := store.GatewayMessageEnqueue{Text: secretText}
			_, _, err := f.client.EnqueueGatewayMessage(callerEnvelope(t, t.Context(), f, "EnqueueGatewayMessage", request), request)
			return nil, err
		}},
		"threat model with a credential": {"SaveThreatModel", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			model := &store.ThreatModel{Namespace: "tenant", Content: secretText}
			err := f.client.SaveThreatModel(callerEnvelope(t, t.Context(), f, "SaveThreatModel", model), model)
			return func(t *testing.T) {
				if model.Content != secretText {
					t.Fatalf("the caller's threat model changed: %q", model.Content)
				}
			}, err
		}},
		"proposal content with a credential": {"CreateMemoryProposal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			proposal := &store.MemoryProposal{
				ID: "proposal", Namespace: "tenant", Content: secretText, CreatedAt: callerStamp, UpdatedAt: callerStamp,
			}
			err := f.client.CreateMemoryProposal(callerEnvelope(t, t.Context(), f, "CreateMemoryProposal", proposal), proposal)
			return func(t *testing.T) {
				if proposal.Content != secretText {
					t.Fatalf("the caller's proposal changed: %q", proposal.Content)
				}
			}, err
		}},
		"proposal review note with a credential": {"ReviewMemoryProposal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			review := store.MemoryProposalReview{Namespace: "tenant", ID: "proposal", Status: "approved", ReviewNote: secretText}
			return nil, f.client.ReviewMemoryProposal(callerEnvelope(t, t.Context(), f, "ReviewMemoryProposal", review), review)
		}},
		"conditional threat model with a credential": {"SaveThreatModelIfVersion", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			model := &store.ThreatModel{Namespace: "tenant", Content: secretText}
			err := f.client.SaveThreatModelIfVersion(callerEnvelope(t, t.Context(), f, "SaveThreatModelIfVersion", model, int64(1)), model, 1)
			return func(t *testing.T) {
				if model.Content != secretText {
					t.Fatalf("the caller's threat model changed: %q", model.Content)
				}
			}, err
		}},
		"expiry reason with a credential": {"ExpireGatewayEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			ctx := callerEnvelope(t, t.Context(), f, "ExpireGatewayEvent", "tenant", "event", "owner", secretText, callerStamp)
			return nil, f.client.ExpireGatewayEvent(ctx, "tenant", "event", "owner", secretText, callerStamp)
		}},
		"expiry projection reason over its limit": {"ExpireGatewayEventWithDelivery", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			projection := store.GatewayExpiryProjection{EventID: "event", Owner: "owner", Reason: long, CompletedAt: callerStamp}
			_, _, err := f.client.ExpireGatewayEventWithDelivery(
				callerEnvelope(t, t.Context(), f, "ExpireGatewayEventWithDelivery", projection), projection)
			return nil, err
		}},
		"expiry projection delivery error with a credential": {"ExpireGatewayEventWithDelivery", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			projection := store.GatewayExpiryProjection{
				EventID: "event", Owner: "owner", Reason: "expired", CompletedAt: callerStamp,
				Delivery: store.GatewayDelivery{Namespace: "tenant", ID: "delivery", LastError: secretText},
			}
			_, _, err := f.client.ExpireGatewayEventWithDelivery(
				callerEnvelope(t, t.Context(), f, "ExpireGatewayEventWithDelivery", projection), projection)
			return nil, err
		}},
		"dead-letter reason with a credential": {"MarkExpiredGatewayEventDeadLettered", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			ctx := callerEnvelope(t, t.Context(), f, "MarkExpiredGatewayEventDeadLettered", "tenant", "event", secretText, callerStamp)
			return nil, f.client.MarkExpiredGatewayEventDeadLettered(ctx, "tenant", "event", secretText, callerStamp)
		}},
		"terminal projection delivery error with a credential": {"ProjectGatewayTerminal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			projection := store.GatewayTerminalProjection{
				EventID: "event", CompletedAt: callerStamp,
				Delivery: store.GatewayDelivery{Namespace: "tenant", ID: "delivery", LastError: secretText},
			}
			_, _, err := f.client.ProjectGatewayTerminal(callerEnvelope(t, t.Context(), f, "ProjectGatewayTerminal", projection), projection)
			return nil, err
		}},
		"terminal message metadata with a credential": {"ProjectGatewayTerminal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			projection := store.GatewayTerminalProjection{
				EventID: "event", CompletedAt: callerStamp,
				Message: store.SessionMessage{ID: "message", Role: "assistant", Metadata: map[string]string{"error": secretText}},
			}
			_, _, err := f.client.ProjectGatewayTerminal(callerEnvelope(t, t.Context(), f, "ProjectGatewayTerminal", projection), projection)
			return nil, err
		}},
		"provider message ID over its limit": {"MarkGatewayDeliveryDelivered", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			id := strings.Repeat("i", gatewayIdentityBytes+1)
			ctx := callerEnvelope(t, t.Context(), f, "MarkGatewayDeliveryDelivered", "tenant", "delivery", "owner", id, callerStamp)
			return nil, f.client.MarkGatewayDeliveryDelivered(ctx, "tenant", "delivery", "owner", id, callerStamp)
		}},
		"delivery retry reason with a credential": {"ScheduleGatewayDeliveryRetry", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			ctx := callerEnvelope(t, t.Context(), f, "ScheduleGatewayDeliveryRetry", "tenant", "delivery", "owner", secretText, callerStamp)
			return nil, f.client.ScheduleGatewayDeliveryRetry(ctx, "tenant", "delivery", "owner", secretText, callerStamp)
		}},
		"delivery terminal reason with a credential": {"MarkGatewayDeliveryTerminal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			state := store.GatewayDeliveryFailed
			ctx := callerEnvelope(t, t.Context(), f, "MarkGatewayDeliveryTerminal", "tenant", "delivery", "owner", state, secretText, callerStamp)
			return nil, f.client.MarkGatewayDeliveryTerminal(ctx, "tenant", "delivery", "owner", state, secretText, callerStamp)
		}},
		"usage model name over its limit": {"RecordUsage", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			observation := store.UsageObservation{Provider: "provider", Model: strings.Repeat("m", maxUsageNameChars+1)}
			return nil, f.client.RecordUsage(callerEnvelope(t, t.Context(), f, "RecordUsage", observation), observation)
		}},
		"execution event with an untrimmed stream": {"AppendExecutionEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			event := protectedEvent()
			event.StreamID = " task "
			_, err := f.client.AppendExecutionEvent(callerEnvelope(t, t.Context(), f, "AppendExecutionEvent", event), event)
			return nil, err
		}},
		"execution event without a time": {"AppendExecutionEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			event := protectedEvent()
			event.CreatedAt = time.Time{}
			_, err := f.client.AppendExecutionEvent(callerEnvelope(t, t.Context(), f, "AppendExecutionEvent", event), event)
			return nil, err
		}},
		"execution event summary with U+0000": {"AppendExecutionEvent", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			event := protectedEvent()
			event.Summary = "a\x00b"
			_, err := f.client.AppendExecutionEvent(callerEnvelope(t, t.Context(), f, "AppendExecutionEvent", event), event)
			return nil, err
		}},
		"message content with U+0000": {"SendMessage", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			sent := &store.Message{Namespace: "tenant", FromTask: "writer", ToTask: "reader", ParentTask: "parent",
				Content: "a\x00b", CreatedAt: callerStamp}
			err := f.client.SendMessage(callerEnvelope(t, t.Context(), f, "SendMessage", sent), sent)
			return func(t *testing.T) {
				if sent.Content != "a\x00b" {
					t.Fatalf("the caller's message changed: %q", sent.Content)
				}
			}, err
		}},
		"transcript content with U+0000": {"AppendMessages", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			transcript := []store.SessionMessage{{ID: "m1", Role: "tool", Content: "a\x00b", Timestamp: callerStamp}}
			err := f.client.AppendMessages(callerEnvelope(t, t.Context(), f, "AppendMessages", "tenant", "session", transcript),
				"tenant", "session", transcript)
			return func(t *testing.T) {
				if transcript[0].Content != "a\x00b" {
					t.Fatalf("the caller's transcript changed: %q", transcript[0].Content)
				}
			}, err
		}},
		"transcript metadata with U+0000": {"AppendMessagesWithLock", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			owner := store.SessionOwnerWrite{Namespace: "tenant", Name: "session", OwnerName: "task", OwnerUID: "uid", Now: callerStamp}
			metadata := map[string]string{"k": "a\x00b"}
			transcript := []store.SessionMessage{{ID: "m1", Role: "tool", Metadata: metadata, Timestamp: callerStamp}}
			err := f.client.AppendMessagesWithLock(callerEnvelope(t, t.Context(), f, "AppendMessagesWithLock", owner, transcript),
				owner, transcript)
			return func(t *testing.T) {
				if metadata["k"] != "a\x00b" {
					t.Fatalf("the caller's metadata changed: %q", metadata["k"])
				}
			}, err
		}},
		"turn message with U+0000": {"CommitSessionTurn", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			request := store.CommitSessionTurnRequest{Messages: []store.SessionMessage{
				{ID: "m1", Role: "assistant", Content: "a\x00b", Timestamp: callerStamp},
			}}
			return nil, f.client.CommitSessionTurn(callerEnvelope(t, t.Context(), f, "CommitSessionTurn", request), request)
		}},
		"terminal message content with U+0000": {"ProjectGatewayTerminal", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			projection := store.GatewayTerminalProjection{
				EventID: "event", CompletedAt: callerStamp,
				Message: store.SessionMessage{ID: "message", Role: "assistant", Content: "a\x00b"},
			}
			_, _, err := f.client.ProjectGatewayTerminal(callerEnvelope(t, t.Context(), f, "ProjectGatewayTerminal", projection), projection)
			return nil, err
		}},
		"memory content with U+0000": {"CreateMemory", func(t *testing.T, f *lossyFixture) (func(*testing.T), error) {
			memory := &store.Memory{ID: "mem-caller", Namespace: "tenant", Content: "a\x00b", CreatedAt: callerStamp, UpdatedAt: callerStamp}
			return nil, f.client.CreateMemory(callerEnvelope(t, t.Context(), f, "CreateMemory", memory), memory)
		}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f, checking := newDigestFixture(t)
			unchanged, err := c.write(t, f)
			if !errors.Is(err, store.ErrValidation) || !strings.Contains(err.Error(), callerEnvelopeProtectRule) {
				t.Fatalf("%s = %v, want ErrValidation naming the protection rule", c.method, err)
			}
			if attempts := checking.attempts(c.method); len(attempts) != 0 {
				t.Fatalf("%s reached the provider %d times; want it refused before", c.method, len(attempts))
			}
			if unchanged != nil {
				unchanged(t)
			}
		})
	}
}

func TestCallerEnvelopeSendsAProtectedRequestUnchanged(t *testing.T) {
	cases := map[string]func(*testing.T, *lossyFixture) error{
		"UpdateMemory": func(t *testing.T, f *lossyFixture) error {
			memory := &store.Memory{ID: "mem-caller", Namespace: "tenant", Content: "nothing secret", UpdatedAt: callerStamp}
			return f.client.UpdateMemory(callerEnvelope(t, t.Context(), f, "UpdateMemory", memory), memory)
		},
		"RetryGatewayEvent": func(t *testing.T, f *lossyFixture) error {
			ctx := callerEnvelope(t, t.Context(), f, "RetryGatewayEvent", "tenant", "event", "owner", "transient", callerStamp)
			return f.client.RetryGatewayEvent(ctx, "tenant", "event", "owner", "transient", callerStamp)
		},
		"AdmitGatewayEvent": func(t *testing.T, f *lossyFixture) error {
			admission := store.GatewayEventAdmission{Event: store.GatewayEvent{
				Namespace: "tenant", ID: "event", StateMessage: "queued", SenderDisplayName: "a sender", Metadata: map[string]string{"channel": "c1"},
				ExplicitRepliesOnly: true, RoomLinkDigest: "sha256:" + strings.Repeat("a", 64),
			}}
			_, _, err := f.client.AdmitGatewayEvent(callerEnvelope(t, t.Context(), f, "AdmitGatewayEvent", admission), admission)
			return err
		},
		"ProjectGatewayTerminal": func(t *testing.T, f *lossyFixture) error {
			projection := store.GatewayTerminalProjection{
				EventID: "event", CompletedAt: callerStamp, SuppressDelivery: true,
				Message:  store.SessionMessage{ID: "message", Role: "assistant", Content: "done"},
				Delivery: store.GatewayDelivery{Namespace: "tenant", ID: "delivery"},
			}
			_, _, err := f.client.ProjectGatewayTerminal(callerEnvelope(t, t.Context(), f, "ProjectGatewayTerminal", projection), projection)
			return err
		},
		"CreateGatewayDelivery": func(t *testing.T, f *lossyFixture) error {
			delivery := &store.GatewayDelivery{Namespace: "tenant", ID: "delivery", LastError: "timed out", Metadata: map[string]string{}}
			_, _, err := f.client.CreateGatewayDelivery(callerEnvelope(t, t.Context(), f, "CreateGatewayDelivery", delivery), delivery)
			return err
		},
		"EnqueueGatewayMessage": func(t *testing.T, f *lossyFixture) error {
			request := store.GatewayMessageEnqueue{Text: "an update"}
			_, _, err := f.client.EnqueueGatewayMessage(callerEnvelope(t, t.Context(), f, "EnqueueGatewayMessage", request), request)
			return err
		},
		"SaveThreatModel": func(t *testing.T, f *lossyFixture) error {
			model := &store.ThreatModel{Namespace: "tenant", Content: "trust boundaries"}
			return f.client.SaveThreatModel(callerEnvelope(t, t.Context(), f, "SaveThreatModel", model), model)
		},
		"RecordUsage": func(t *testing.T, f *lossyFixture) error {
			observation := store.UsageObservation{Provider: "provider", Model: "model"}
			return f.client.RecordUsage(callerEnvelope(t, t.Context(), f, "RecordUsage", observation), observation)
		},
		"AppendExecutionEvent": func(t *testing.T, f *lossyFixture) error {
			event := protectedEvent()
			_, err := f.client.AppendExecutionEvent(callerEnvelope(t, t.Context(), f, "AppendExecutionEvent", event), event)
			return err
		},
	}
	for method, write := range cases {
		t.Run(method, func(t *testing.T) {
			f, checking := newDigestFixture(t)
			if err := write(t, f); err != nil && strings.Contains(err.Error(), callerEnvelopeProtectRule) {
				t.Fatalf("%s refused a request the client would not change: %v", method, err)
			}
			requireEveryAttemptMatched(t, checking, method, 1)
		})
	}
}
