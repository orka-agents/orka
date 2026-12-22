package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateKindMessage = "message"
	teammateKindWake    = "wake"
	teammateKindReply   = "reply"
	teammateKindNotice  = "notice"
	teammateKindJournal = "journal"
)

const (
	teammateRoleUser      = "user"
	teammateRoleAssistant = "assistant"
	teammateRoleSystem    = "system"
)

const (
	teammateSenderPersonalOIDC = "personalOIDC"
	teammateSenderController   = "controller"
)

const (
	teammateChannelAPI      = "api"
	teammateChannelSchedule = "schedule"
)

const (
	teammateSkippedSuspended = "SkippedSuspended"
	teammateSkippedMissed    = "SkippedMissed"
	teammateSkippedWaiting   = "SkippedWaiting"
	teammateSkippedHourly    = "SkippedHourlyLimit"
	teammateSkippedDaily     = "SkippedDailyLimit"
)

const (
	teammateWindowBytes         = 128 * 1024
	teammateMessageHeaderBytes  = 256
	teammateMessageSchema       = 1
	teammateDefaultPageMessages = 50
	teammateMaxPageMessages     = 200
	teammateMaxPageBytes        = 1024 * 1024
	teammateDefaultWakeText     = "Scheduled wake."
)

func teammateFramedBytes(text string) int {
	return teammateMessageHeaderBytes + len(text)
}

type teammateAdmission struct {
	kind             string
	messageKind      string
	channel          string
	senderIssuer     string
	senderSubject    string
	senderMethod     string
	keyDigest        string
	requestDigest    string
	text             string
	scheduledAt      int64
	eventActiveUntil time.Time
}

func normalizeTeammateInput(input storagev1.TeammateInput) (teammateAdmission, error) {
	if !utf8.ValidString(input.Text) {
		return teammateAdmission{}, store.ValidationErrorf("teammate message must be valid UTF-8")
	}
	admission := teammateAdmission{kind: input.Kind, messageKind: input.Kind, text: input.Text}
	key, request := input.Key, input.Text
	switch input.Kind {
	case teammateKindMessage:
		admission.channel, admission.senderMethod = teammateChannelAPI, teammateSenderPersonalOIDC
		admission.senderIssuer, admission.senderSubject = input.Issuer, input.Subject
		if strings.TrimSpace(input.Text) == "" {
			return teammateAdmission{}, store.ValidationErrorf("teammate message text is required")
		}
		if err := store.ValidateControlIdentifier("teammate idempotency key", input.Key); err != nil {
			return teammateAdmission{}, err
		}
	case teammateKindWake:
		admission.channel, admission.senderMethod = teammateChannelSchedule, teammateSenderController
		if input.ScheduledAt.IsZero() {
			return teammateAdmission{}, store.ValidationErrorf("teammate wake requires its nominal schedule time")
		}
		if strings.TrimSpace(input.Text) == "" {
			admission.text = teammateDefaultWakeText
		}
		admission.scheduledAt = input.ScheduledAt.UnixNano()
		key = input.ScheduledAt.UTC().Format(time.RFC3339Nano)
		request = key
	case teammateKindEvent:
		admission.eventActiveUntil = input.EventActiveUntil
		if err := validateTeammateEvent(input); err != nil {
			return teammateAdmission{}, err
		}
		admission.kind = teammateKindWake
		admission.channel, admission.senderMethod = teammateChannelEvent, teammateSenderController
	default:
		return teammateAdmission{}, store.ValidationErrorf("unknown teammate input kind")
	}
	admission.keyDigest = store.CanonicalControlID("teammate-key",
		input.Namespace, input.UID, input.Issuer, input.Subject, admission.channel, key)
	admission.requestDigest = store.CanonicalControlID("teammate-request", input.Kind, request)
	return admission, nil
}

func (s *Store) AdmitTeammateInput(ctx context.Context, input storagev1.TeammateInput) (storagev1.TeammateReceipt, error) {
	if err := validateTeammateScope(input.TeammateScope); err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	admission, err := normalizeTeammateInput(input)
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	var receipt storagev1.TeammateReceipt
	var suspended, pruned bool
	err = s.writeTeammate(ctx, "AdmitTeammateInput", input.TeammateScope, func(ctx context.Context, t teammateTx) error {
		claim, err := t.claim(ctx)
		if err != nil {
			return err
		}
		if err := claim.matches(input.TeammateScope); err != nil {
			return err
		}
		if err := claim.requireOpen(); err != nil {
			return err
		}
		suspended = claim.state == teammateClaimSuspended
		receipt, pruned, err = t.admit(ctx, claim, admission)
		return err
	})
	if err != nil {
		return storagev1.TeammateReceipt{}, err
	}
	if pruned {
		s.pendingWALTruncate.Store(true)
	}
	if suspended {
		s.finishPendingWALTruncate(ctx)
	}
	return receipt, nil
}

func (t teammateTx) admit(
	ctx context.Context, claim teammateClaimRecord, admission teammateAdmission,
) (storagev1.TeammateReceipt, bool, error) {
	receipt, found, err := t.recordedReceipt(ctx, admission)
	if err != nil || found {
		return receipt, false, err
	}
	if teammateFramedBytes(admission.text) > teammateWindowBytes {
		return storagev1.TeammateReceipt{}, false, storagev1.ErrTeammateInputTooLarge
	}
	switch admission.messageKind {
	case teammateKindEvent:
		if err := t.admitEvent(ctx, claim, admission.eventActiveUntil); err != nil {
			return storagev1.TeammateReceipt{}, false, err
		}
	case teammateKindWake:
		skipped, err := t.admitWakeInstant(ctx, claim, admission)
		if err != nil {
			return storagev1.TeammateReceipt{}, false, err
		}
		if skipped != "" {
			return storagev1.TeammateReceipt{State: skipped}, false, t.recordReceipt(ctx, admission, "", skipped, false)
		}
	default:
		accepted, err := t.acceptedSince(ctx, teammateKindMessage, time.Hour)
		if err != nil {
			return storagev1.TeammateReceipt{}, false, err
		}
		if accepted >= claim.limits.hourly {
			return storagev1.TeammateReceipt{}, false, fmt.Errorf("%w: teammate hourly message limit reached", store.ErrCapacity)
		}
	}
	return t.enqueue(ctx, claim, admission)
}

func (t teammateTx) rotateWhileSuspended(
	ctx context.Context, claim teammateClaimRecord, conversation *teammateConversation,
) (bool, error) {
	if claim.state != teammateClaimSuspended {
		return false, nil
	}
	_, active, err := t.activeEntry(ctx)
	if err != nil || active {
		return false, err
	}
	var charterDigest string
	if err := t.queryRow(ctx, `SELECT charter_digest FROM teammate_epochs
		WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`, conversation.epoch).Scan(&charterDigest); err != nil {
		return false, fmt.Errorf("read suspended teammate epoch: %w", err)
	}
	return t.rotateIfDue(ctx, claim, conversation, storagev1.TeammateTurnRequest{CharterDigest: charterDigest})
}

func (t teammateTx) enqueue(
	ctx context.Context, claim teammateClaimRecord, admission teammateAdmission,
) (storagev1.TeammateReceipt, bool, error) {
	conversation, err := t.openConversation(ctx)
	if err != nil {
		return storagev1.TeammateReceipt{}, false, err
	}
	pruned, err := t.rotateWhileSuspended(ctx, claim, &conversation)
	if err != nil {
		return storagev1.TeammateReceipt{}, false, err
	}
	entry := teammateEntry{id: uuid.NewString(), kind: admission.kind, state: teammateEntryQueued, epoch: conversation.epoch}
	entry.inputID, entry.inputOrder, err = t.appendMessage(ctx, &conversation, entry.id, teammateMessageRecord{
		kind: admission.messageKind, role: teammateRoleUser, channel: admission.channel, body: admission.text,
		senderIssuer: admission.senderIssuer, senderSubject: admission.senderSubject, senderMethod: admission.senderMethod,
	})
	if err != nil {
		return storagev1.TeammateReceipt{}, false, err
	}
	if err := t.execOne(ctx, "enqueue teammate entry", `INSERT INTO teammate_entries
		(namespace, teammate_uid, entry_id, kind, state, epoch, input_id, input_order, created_at_ns)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)`,
		entry.id, entry.kind, entry.state, entry.epoch, entry.inputID, entry.inputOrder, t.now.UnixNano()); err != nil {
		return storagev1.TeammateReceipt{}, false, err
	}
	if err := t.recordReceipt(ctx, admission, entry.id, "", true); err != nil {
		return storagev1.TeammateReceipt{}, false, err
	}
	receipt := storagev1.TeammateReceipt{EntryID: entry.id, State: entry.state}
	if claim.state == teammateClaimSuspended {
		receipt.State = teammateOutcomeSuspended
		notice := teammateNotice(teammateNotices[teammateOutcomeSuspended])
		if err := t.completeEntry(ctx, &conversation, &entry, teammateOutcomeSuspended, notice); err != nil {
			return storagev1.TeammateReceipt{}, false, err
		}
	}
	return receipt, pruned, t.saveConversation(ctx, conversation)
}

func (t teammateTx) recordedReceipt(ctx context.Context, admission teammateAdmission) (storagev1.TeammateReceipt, bool, error) {
	var requestDigest string
	var receipt storagev1.TeammateReceipt
	err := t.queryRow(ctx, `SELECT r.request_digest, r.entry_id, COALESCE(NULLIF(r.outcome, ''), e.state, '')
		FROM teammate_receipts r LEFT JOIN teammate_entries e
			ON e.namespace = r.namespace AND e.teammate_uid = r.teammate_uid AND e.entry_id = r.entry_id
		WHERE r.namespace = ?1 AND r.teammate_uid = ?2 AND r.key_digest = ?3`, admission.keyDigest).
		Scan(&requestDigest, &receipt.EntryID, &receipt.State)
	if errors.Is(err, sql.ErrNoRows) {
		return storagev1.TeammateReceipt{}, false, nil
	}
	if err != nil {
		return storagev1.TeammateReceipt{}, false, fmt.Errorf("read teammate receipt: %w", err)
	}
	if requestDigest != admission.requestDigest {
		return storagev1.TeammateReceipt{}, false,
			fmt.Errorf("%w: teammate idempotency key was used for a different message", storagev1.ErrDuplicateMismatch)
	}
	return receipt, true, nil
}

func (t teammateTx) recordReceipt(ctx context.Context, admission teammateAdmission, entryID, outcome string, accepted bool) error {
	return t.execOne(ctx, "record teammate receipt", `INSERT INTO teammate_receipts
		(namespace, teammate_uid, key_digest, request_digest, entry_id, kind, outcome, accepted, created_at_ns)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9)`,
		admission.keyDigest, admission.requestDigest, entryID, admission.kind, outcome, accepted, t.now.UnixNano())
}

func (t teammateTx) acceptedSince(ctx context.Context, kind string, window time.Duration) (int64, error) {
	var count int64
	if err := t.queryRow(ctx, `SELECT COUNT(*) FROM teammate_receipts
		WHERE namespace = ?1 AND teammate_uid = ?2 AND kind = ?3 AND accepted = 1 AND created_at_ns > ?4`,
		kind, t.now.Add(-window).UnixNano()).Scan(&count); err != nil {
		return 0, fmt.Errorf("count teammate admissions: %w", err)
	}
	return count, nil
}

func (t teammateTx) admitWakeInstant(ctx context.Context, claim teammateClaimRecord, admission teammateAdmission) (string, error) {
	if admission.scheduledAt > t.now.Add(storagev1.MaxClockSkew).UnixNano() {
		return "", store.ValidationErrorf("teammate wake is scheduled in the future")
	}
	previous := claim.lastWakeAt
	if admission.scheduledAt > previous {
		claim.lastWakeAt = admission.scheduledAt
		if err := t.saveClaim(ctx, claim); err != nil {
			return "", err
		}
	}
	if claim.state == teammateClaimSuspended {
		return teammateSkippedSuspended, nil
	}
	if admission.scheduledAt <= previous {
		return teammateSkippedMissed, nil
	}
	return t.wakePressure(ctx, claim)
}

func (t teammateTx) wakePressure(ctx context.Context, claim teammateClaimRecord) (string, error) {
	var waiting bool
	if err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM teammate_entries
		WHERE namespace = ?1 AND teammate_uid = ?2 AND kind = ?3 AND state = ?4)`,
		teammateKindWake, teammateEntryQueued).Scan(&waiting); err != nil {
		return "", fmt.Errorf("check waiting teammate wake: %w", err)
	}
	if waiting {
		return teammateSkippedWaiting, nil
	}
	for _, limit := range []struct {
		window  time.Duration
		maximum int64
		skipped string
	}{
		{time.Hour, claim.limits.wakeHourly, teammateSkippedHourly},
		{24 * time.Hour, claim.limits.wakeDaily, teammateSkippedDaily},
	} {
		accepted, err := t.acceptedSince(ctx, teammateKindWake, limit.window)
		if err != nil {
			return "", err
		}
		if accepted >= limit.maximum {
			return limit.skipped, nil
		}
	}
	return "", nil
}

type teammateConversation struct {
	epoch               int64
	nextOrder           int64
	completedSequence   int64
	lastClaimGeneration int64
}

func (t teammateTx) conversation(ctx context.Context) (teammateConversation, error) {
	var conversation teammateConversation
	err := t.queryRow(ctx, `SELECT epoch, next_order, completed_sequence, last_claim_generation
		FROM teammate_conversations WHERE namespace = ?1 AND teammate_uid = ?2`).
		Scan(&conversation.epoch, &conversation.nextOrder, &conversation.completedSequence, &conversation.lastClaimGeneration)
	if errors.Is(err, sql.ErrNoRows) {
		return teammateConversation{}, store.ErrNotFound
	}
	if err != nil {
		return teammateConversation{}, fmt.Errorf("read teammate conversation: %w", err)
	}
	return conversation, nil
}

func (t teammateTx) openConversation(ctx context.Context) (teammateConversation, error) {
	conversation, err := t.conversation(ctx)
	if !errors.Is(err, store.ErrNotFound) {
		return conversation, err
	}
	conversation = teammateConversation{epoch: 1, nextOrder: 1}
	if err := t.execOne(ctx, "create teammate conversation", `INSERT INTO teammate_conversations
		(namespace, teammate_uid, epoch, next_order, created_at_ns) VALUES (?1, ?2, ?3, ?4, ?5)`,
		conversation.epoch, conversation.nextOrder, t.now.UnixNano()); err != nil {
		return teammateConversation{}, err
	}
	return conversation, t.createEpoch(ctx, conversation.epoch, "")
}

func (t teammateTx) createEpoch(ctx context.Context, epoch int64, charterDigest string) error {
	return t.execOne(ctx, "create teammate epoch", `INSERT INTO teammate_epochs
		(namespace, teammate_uid, epoch, charter_digest, created_at_ns) VALUES (?1, ?2, ?3, ?4, ?5)`,
		epoch, charterDigest, t.now.UnixNano())
}

func (t teammateTx) saveConversation(ctx context.Context, conversation teammateConversation) error {
	return t.execOne(ctx, "update teammate conversation", `UPDATE teammate_conversations
		SET epoch = ?3, next_order = ?4, completed_sequence = ?5, last_claim_generation = ?6
		WHERE namespace = ?1 AND teammate_uid = ?2`,
		conversation.epoch, conversation.nextOrder, conversation.completedSequence, conversation.lastClaimGeneration)
}

type teammateMessageRecord struct {
	kind          string
	role          string
	channel       string
	replyTo       string
	senderIssuer  string
	senderSubject string
	senderMethod  string
	body          string
}

func teammateNotice(text string) *teammateMessageRecord {
	if text == "" {
		return nil
	}
	return &teammateMessageRecord{kind: teammateKindNotice, body: text}
}

func (t teammateTx) appendMessage(
	ctx context.Context, conversation *teammateConversation, entryID string, message teammateMessageRecord,
) (string, int64, error) {
	id, order := uuid.NewString(), conversation.nextOrder
	if err := t.execOne(ctx, "append teammate message", `INSERT INTO teammate_messages
		(namespace, teammate_uid, message_id, entry_id, reply_to, message_order, epoch, kind, role,
		 sender_issuer, sender_subject, sender_method, channel, schema_version, body, created_at_ns)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15, ?16)`,
		id, entryID, message.replyTo, order, conversation.epoch, message.kind, message.role,
		message.senderIssuer, message.senderSubject, message.senderMethod, message.channel,
		teammateMessageSchema, message.body, t.now.UnixNano()); err != nil {
		return "", 0, err
	}
	conversation.nextOrder++
	return id, order, nil
}

func (s *Store) ListTeammateMessages(ctx context.Context, request storagev1.TeammatePageRequest) (storagev1.TeammatePage, error) {
	if err := validateTeammateScope(request.TeammateScope); err != nil {
		return storagev1.TeammatePage{}, err
	}
	limit := request.Limit
	if limit == 0 {
		limit = teammateDefaultPageMessages
	}
	if limit < 1 || limit > teammateMaxPageMessages {
		return storagev1.TeammatePage{}, store.ValidationErrorf("teammate page limit must be between 1 and %d", teammateMaxPageMessages)
	}
	var page storagev1.TeammatePage
	err := s.readSnapshot(ctx, func(q taskDataExecutor) error {
		t := s.newTeammateTx(q, request.TeammateScope)
		claim, err := t.claim(ctx)
		if err != nil {
			return err
		}
		if err := claim.matches(request.TeammateScope); err != nil {
			return err
		}
		if err := claim.requireOpen(); err != nil {
			return err
		}
		page, err = t.page(ctx, request.After, limit)
		return err
	})
	if err != nil {
		return storagev1.TeammatePage{}, err
	}
	return page, nil
}

func (t teammateTx) page(ctx context.Context, cursor string, limit int) (storagev1.TeammatePage, error) {
	var after int64
	if cursor != "" {
		err := t.queryRow(ctx, `SELECT message_order FROM teammate_messages
			WHERE namespace = ?1 AND teammate_uid = ?2 AND message_id = ?3`, cursor).Scan(&after)
		if errors.Is(err, sql.ErrNoRows) {
			return storagev1.TeammatePage{}, storagev1.ErrTeammateCursorExpired
		}
		if err != nil {
			return storagev1.TeammatePage{}, fmt.Errorf("read teammate cursor: %w", err)
		}
	}
	rows, err := t.queryRows(ctx, `SELECT message_id, entry_id, message_order, epoch, kind, role, body, created_at_ns
		FROM teammate_messages WHERE namespace = ?1 AND teammate_uid = ?2 AND message_order > ?3
		ORDER BY message_order LIMIT ?4`, after, limit+1)
	if err != nil {
		return storagev1.TeammatePage{}, fmt.Errorf("list teammate messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	page := storagev1.TeammatePage{Messages: []storagev1.TeammateMessage{}}
	size := 0
	for rows.Next() {
		var message storagev1.TeammateMessage
		var createdAt int64
		if err := rows.Scan(&message.ID, &message.EntryID, &message.Order, &message.Epoch, &message.Kind, &message.Role,
			&message.Text, &createdAt); err != nil {
			return storagev1.TeammatePage{}, fmt.Errorf("scan teammate message: %w", err)
		}
		message.CreatedAt = time.Unix(0, createdAt).UTC()
		size += len(message.Text)
		if count := len(page.Messages); count == limit || count > 0 && size > teammateMaxPageBytes {
			page.Next = page.Messages[count-1].ID
			break
		}
		page.Messages = append(page.Messages, message)
	}
	if err := rows.Err(); err != nil {
		return storagev1.TeammatePage{}, fmt.Errorf("iterate teammate messages: %w", err)
	}
	return page, nil
}
