package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

const (
	teammateEntryQueued    = "Queued"
	teammateEntryClaimed   = "Claimed"
	teammateEntryBound     = "Bound"
	teammateEntryRunning   = "Running"
	teammateEntryStaged    = "Staged"
	teammateEntryCompleted = "Completed"
)

const (
	teammateTurnClaim   = "claim"
	teammateTurnInspect = "inspect"
	teammateTurnBind    = "bind"
	teammateTurnBegin   = "begin"
	teammateTurnReplay  = "replay"
	teammateTurnHistory = "history"
	teammateTurnStage   = "stage"
	teammateTurnFinish  = "finish"
	teammateTurnAdopt   = "adopt"
)

const (
	teammateOutcomeSucceeded   = "Succeeded"
	teammateOutcomeFailed      = "Failed"
	teammateOutcomeInterrupted = "Interrupted"
	teammateOutcomeCancelled   = "Cancelled"
	teammateOutcomeSuspended   = "Suspended"
)

const (
	teammateFinishInputTooLarge         = "FailedInputTooLarge"
	teammateFinishConfigurationConflict = "FailedConfigurationConflict"
)

const (
	teammateMaxLease       = 2 * time.Hour
	teammateJournalEntries = 40
	teammateJournalBytes   = 8 * 1024
)

var teammateNotices = map[string]string{
	teammateOutcomeFailed:      "This turn could not be completed.",
	teammateOutcomeInterrupted: "This turn was interrupted before an answer was recorded.",
	teammateOutcomeCancelled:   "This turn was cancelled before an answer was recorded.",
	teammateOutcomeSuspended:   "This Teammate is suspended and did not process this message. Send a new message after it resumes.",
	teammateFinishInputTooLarge: "This input and the Teammate's required instructions are too large for its runtime, so no answer was generated. " +
		"This turn will not be retried. Send a new, shorter message. If short messages also fail, " +
		"ask the administrator to shorten the charter or raise the runtime request limit. Reason: InputTooLarge.",
	teammateFinishConfigurationConflict: "The Teammate's persona or charter does not match the configuration required for this conversation, " +
		"so no answer was generated. This turn will not be retried. Ask the administrator to restore the persona and " +
		"check that the charter matches its configured digest, then send a new message. Reason: ConfigurationConflict.",
}

func teammateRefusalFinish(outcome string) bool {
	return outcome == teammateFinishInputTooLarge || outcome == teammateFinishConfigurationConflict
}

func teammateRecordedOutcome(outcome string) string {
	if teammateRefusalFinish(outcome) {
		return teammateOutcomeFailed
	}
	return outcome
}

func teammateTurnRequiresHeldClaim(request storagev1.TeammateTurnRequest) bool {
	return request.Action != teammateTurnFinish || request.Outcome == teammateOutcomeSucceeded || teammateRefusalFinish(request.Outcome)
}

type teammateEntry struct {
	id                string
	kind              string
	state             string
	outcome           string
	inputID           string
	replyID           string
	taskName          string
	taskUID           string
	attemptID         string
	soulDigest        string
	charterDigest     string
	epoch             int64
	inputOrder        int64
	claimGeneration   int64
	stopGeneration    int64
	replayBoundary    int64
	completedSequence int64
	leaseUntil        int64
}

const teammateEntrySelect = `SELECT entry_id, kind, state, outcome, input_id, reply_id, task_name, task_uid, attempt_id,
	soul_digest, charter_digest, epoch, input_order, claim_generation, stop_generation, replay_boundary, completed_sequence, lease_until_ns
	FROM teammate_entries WHERE namespace = ?1 AND teammate_uid = ?2`

func scanTeammateEntry(row *sql.Row) (teammateEntry, error) {
	var entry teammateEntry
	err := row.Scan(&entry.id, &entry.kind, &entry.state, &entry.outcome, &entry.inputID, &entry.replyID, &entry.taskName,
		&entry.taskUID, &entry.attemptID, &entry.soulDigest, &entry.charterDigest, &entry.epoch, &entry.inputOrder,
		&entry.claimGeneration, &entry.stopGeneration, &entry.replayBoundary, &entry.completedSequence, &entry.leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return teammateEntry{}, store.ErrNotFound
	}
	if err != nil {
		return teammateEntry{}, fmt.Errorf("read teammate entry: %w", err)
	}
	return entry, nil
}

func (t teammateTx) entry(ctx context.Context, id string) (teammateEntry, error) {
	return scanTeammateEntry(t.queryRow(ctx, teammateEntrySelect+` AND entry_id = ?3`, id))
}

func (t teammateTx) oldestQueued(ctx context.Context) (teammateEntry, error) {
	return scanTeammateEntry(t.queryRow(ctx, teammateEntrySelect+` AND state = 'Queued' ORDER BY input_order LIMIT 1`))
}

func (t teammateTx) activeEntry(ctx context.Context) (teammateEntry, bool, error) {
	entry, err := scanTeammateEntry(t.queryRow(ctx, teammateEntrySelect+` AND state IN ('Claimed', 'Bound', 'Running', 'Staged')`))
	if errors.Is(err, store.ErrNotFound) {
		return teammateEntry{}, false, nil
	}
	return entry, err == nil, err
}

func (t teammateTx) saveEntry(ctx context.Context, entry teammateEntry) error {
	return t.execOne(ctx, "update teammate entry", `UPDATE teammate_entries SET
		state = ?4, outcome = ?5, reply_id = ?6, task_name = ?7, task_uid = ?8, attempt_id = ?9, soul_digest = ?10, charter_digest = ?11,
		epoch = ?12, claim_generation = ?13, stop_generation = ?14, replay_boundary = ?15, completed_sequence = ?16, lease_until_ns = ?17
		WHERE namespace = ?1 AND teammate_uid = ?2 AND entry_id = ?3`,
		entry.id, entry.state, entry.outcome, entry.replyID, entry.taskName, entry.taskUID, entry.attemptID, entry.soulDigest,
		entry.charterDigest, entry.epoch, entry.claimGeneration, entry.stopGeneration, entry.replayBoundary, entry.completedSequence, entry.leaseUntil)
}

func (e teammateEntry) turn() storagev1.TeammateTurn {
	turn := storagev1.TeammateTurn{
		EntryID: e.id, TaskName: e.taskName, TaskUID: e.taskUID, AttemptID: e.attemptID, State: e.state, Outcome: e.outcome,
		SoulDigest: e.soulDigest, CharterDigest: e.charterDigest,
		ClaimGeneration: e.claimGeneration, Epoch: e.epoch, StopGeneration: e.stopGeneration,
	}
	if e.leaseUntil > 0 {
		turn.LeaseUntil = time.Unix(0, e.leaseUntil).UTC()
	}
	return turn
}

func (e teammateEntry) matches(request storagev1.TeammateTurnRequest) error {
	if e.claimGeneration != request.ClaimGeneration || e.epoch != request.Epoch || e.stopGeneration != request.StopGeneration {
		return store.ConflictErrorf("teammate turn claim is not current")
	}
	if request.TaskName != "" && request.TaskName != e.taskName {
		return store.ConflictErrorf("teammate turn has a different Task name")
	}
	if e.taskUID != request.TaskUID && (request.Action != teammateTurnBind || e.taskUID != "") {
		return store.ConflictErrorf("teammate turn has a different Task UID")
	}
	if e.attemptID != request.AttemptID && (request.Action != teammateTurnBegin || e.attemptID != "") {
		return store.ConflictErrorf("teammate turn has a different attempt")
	}
	return nil
}

func (e teammateEntry) requireRefusable(outcome string) error {
	switch {
	case !teammateRefusalFinish(outcome), e.state == teammateEntryRunning,
		e.state == teammateEntryBound && outcome == teammateFinishConfigurationConflict:
		return nil
	default:
		return store.ConflictErrorf("teammate turn cannot be refused in its current state")
	}
}

func (e *teammateEntry) extendLease(now time.Time, duration time.Duration) {
	if duration > 0 {
		e.leaseUntil = max(e.leaseUntil, now.Add(duration).UnixNano())
	}
}

func teammateTaskName(namespace, uid, entryID string) string {
	sum := sha256.Sum256([]byte(store.CanonicalControlID("teammate-turn", namespace, uid, entryID)))
	return "teammate-turn-" + hex.EncodeToString(sum[:16])
}

func validateTeammateTurnRequest(request storagev1.TeammateTurnRequest) error {
	if err := validateTeammateScope(request.TeammateScope); err != nil {
		return err
	}
	if request.LeaseDuration < 0 || request.LeaseDuration > teammateMaxLease {
		return store.ValidationErrorf("teammate lease must not be negative or exceed %s", teammateMaxLease)
	}
	if request.LeaseDuration == 0 && (request.Action == teammateTurnClaim || request.Action == teammateTurnAdopt) {
		return store.ValidationErrorf("teammate turn requires a lease duration")
	}
	if request.CharterDigest != "" {
		if err := store.ValidateCanonicalDigest("teammate charter digest", request.CharterDigest); err != nil {
			return err
		}
	}
	if request.SoulDigest != "" {
		if err := store.ValidateCanonicalDigest("teammate soul digest", request.SoulDigest); err != nil {
			return err
		}
	}
	if request.Reply != "" && request.Action != teammateTurnStage {
		return store.ValidationErrorf("only a staged teammate turn accepts a reply")
	}
	if request.Action != teammateTurnHistory && (request.After != "" || request.PageSize != 0) {
		return store.ValidationErrorf("only teammate history accepts a page")
	}
	if request.Action == teammateTurnClaim {
		return nil
	}
	if err := store.ValidateControlIdentifier("teammate entry ID", request.EntryID); err != nil {
		return err
	}
	if request.ClaimGeneration < 1 || request.Epoch < 1 || request.StopGeneration < 1 {
		return store.ValidationErrorf("teammate turn requires its claim generation, epoch and stop generation")
	}
	return validateTeammateTurnAction(request)
}

func validateTeammateTurnAction(request storagev1.TeammateTurnRequest) error {
	switch request.Action {
	case teammateTurnBind, teammateTurnReplay:
		return store.ValidateControlIdentifier("teammate Task UID", request.TaskUID)
	case teammateTurnHistory:
		return validateTeammateHistoryRequest(request)
	case teammateTurnBegin, teammateTurnStage:
		if err := store.ValidateControlIdentifier("teammate Task UID", request.TaskUID); err != nil {
			return err
		}
		if err := store.ValidateControlIdentifier("teammate attempt ID", request.AttemptID); err != nil {
			return err
		}
		if request.Action == teammateTurnBegin {
			return store.ValidateCanonicalDigest("teammate charter digest", request.CharterDigest)
		}
		if !utf8.ValidString(request.Reply) || strings.TrimSpace(request.Reply) == "" {
			return store.ValidationErrorf("teammate reply must be nonempty UTF-8")
		}
		if teammateFramedBytes(request.Reply) > teammateWindowBytes {
			return storagev1.ErrTeammateInputTooLarge
		}
		return nil
	case teammateTurnFinish:
		switch request.Outcome {
		case teammateOutcomeSucceeded, teammateOutcomeFailed, teammateOutcomeInterrupted, teammateOutcomeCancelled,
			teammateFinishInputTooLarge, teammateFinishConfigurationConflict:
			return nil
		}
		return store.ValidationErrorf("unknown teammate turn outcome")
	case teammateTurnAdopt:
		return nil
	default:
		return store.ValidationErrorf("unknown teammate turn action")
	}
}

func (s *Store) AdvanceTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	if err := validateTeammateIdentity(request.TeammateScope); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if request.Action == teammateTurnInspect {
		return s.inspectTeammateTurn(ctx, request)
	}
	if err := validateTeammateTurnRequest(request); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if request.Action == teammateTurnHistory {
		return s.readTeammateHistory(ctx, request)
	}
	var turn storagev1.TeammateTurn
	var pruned bool
	err := s.writeTeammate(ctx, "AdvanceTeammateTurn", request.TeammateScope, func(ctx context.Context, t teammateTx) error {
		claim, err := t.claim(ctx)
		if err != nil {
			return err
		}
		if err := claim.matches(request.TeammateScope); err != nil {
			return err
		}
		if request.Action == teammateTurnClaim {
			turn, pruned, err = t.claimTurn(ctx, claim, request)
			return err
		}
		turn, pruned, err = t.advanceTurn(ctx, claim, request)
		return err
	})
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if pruned {
		s.pendingWALTruncate.Store(true)
		s.finishPendingWALTruncate(ctx)
	}
	return turn, nil
}

func (s *Store) inspectTeammateTurn(ctx context.Context, request storagev1.TeammateTurnRequest) (storagev1.TeammateTurn, error) {
	var turn storagev1.TeammateTurn
	err := s.readSnapshot(ctx, func(q taskDataExecutor) error {
		t := s.newTeammateTx(q, request.TeammateScope)
		claim, err := t.claim(ctx)
		if err != nil {
			return err
		}
		if request.Issuer != "" && request.Issuer != claim.issuer || request.Subject != "" && request.Subject != claim.subject ||
			request.Generation != 0 && request.Generation != claim.generation {
			return store.ConflictErrorf("teammate claim does not match the request")
		}
		if request.EntryID != "" {
			entry, err := t.entry(ctx, request.EntryID)
			turn = entry.turn()
			return err
		}
		entry, active, err := t.activeEntry(ctx)
		if err != nil {
			return err
		}
		if !active {
			return store.ErrNotFound
		}
		turn = entry.turn()
		return nil
	})
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	return turn, nil
}

func (t teammateTx) claimTurn(
	ctx context.Context, claim teammateClaimRecord, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, bool, error) {
	active, found, err := t.activeEntry(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if found {
		return active.turn(), false, nil
	}
	if claim.state != teammateClaimHeld {
		return storagev1.TeammateTurn{}, false, store.ErrNotFound
	}
	if request.StopGeneration != 0 && request.StopGeneration != claim.stopGeneration {
		return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate stop generation %d is not current", request.StopGeneration)
	}
	entry, err := t.oldestQueued(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	conversation, err := t.conversation(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	pruned, err := t.rotateIfDue(ctx, claim, &conversation, request)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	conversation.lastClaimGeneration++
	entry.state = teammateEntryClaimed
	entry.epoch = conversation.epoch
	entry.taskName = teammateTaskName(t.namespace, t.uid, entry.id)
	entry.claimGeneration = conversation.lastClaimGeneration
	entry.stopGeneration = claim.stopGeneration
	entry.replayBoundary = conversation.completedSequence
	entry.extendLease(t.now, request.LeaseDuration)
	if err := t.saveEntry(ctx, entry); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	return entry.turn(), pruned, t.saveConversation(ctx, conversation)
}

func (t teammateTx) rotateIfDue(
	ctx context.Context, claim teammateClaimRecord, conversation *teammateConversation, request storagev1.TeammateTurnRequest,
) (bool, error) {
	var charter, soul string
	var soulPinned bool
	var createdAt, messages int64
	if err := t.queryRow(ctx, `SELECT charter_digest, soul_digest, soul_pinned, created_at_ns, (
			SELECT COUNT(*) FROM teammate_entries e JOIN teammate_messages m
				ON m.namespace = e.namespace AND m.teammate_uid = e.teammate_uid AND m.entry_id = e.entry_id
			WHERE e.namespace = ?1 AND e.teammate_uid = ?2 AND e.epoch = ?3 AND e.state = 'Completed')
		FROM teammate_epochs WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`, conversation.epoch).
		Scan(&charter, &soul, &soulPinned, &createdAt, &messages); err != nil {
		return false, fmt.Errorf("read teammate epoch: %w", err)
	}
	charterChanged := request.CharterDigest != "" && charter != "" && request.CharterDigest != charter
	soulChanged := request.SoulDigest != "" && soulPinned && request.SoulDigest != soul
	expired := t.now.Sub(time.Unix(0, createdAt)) >= claim.limits.maxAge
	if messages == 0 || messages < claim.limits.rotateAtMessages && !expired && !charterChanged && !soulChanged {
		return false, nil
	}
	if err := t.execOne(ctx, "close teammate epoch",
		`UPDATE teammate_epochs SET end_order = ?4 WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`,
		conversation.epoch, conversation.nextOrder-1); err != nil {
		return false, err
	}
	conversation.epoch++
	if err := t.createEpoch(ctx, conversation.epoch, request.CharterDigest); err != nil {
		return false, err
	}
	return t.pruneEpochs(ctx, claim, *conversation)
}

func (t teammateTx) pruneEpochs(ctx context.Context, claim teammateClaimRecord, conversation teammateConversation) (bool, error) {
	oldest := conversation.epoch - claim.limits.retainEpochs
	if oldest <= 1 {
		return false, nil
	}
	var boundary int64
	if err := t.queryRow(ctx, `SELECT MIN(
			COALESCE((SELECT MIN(input_order) FROM teammate_entries
				WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch >= ?3), ?4),
			COALESCE((SELECT MIN(input_order) FROM teammate_entries
				WHERE namespace = ?1 AND teammate_uid = ?2 AND state IN ('Queued', 'Claimed', 'Bound', 'Running', 'Staged')), ?4)) - 1`,
		oldest, conversation.nextOrder).Scan(&boundary); err != nil {
		return false, fmt.Errorf("read teammate retention boundary: %w", err)
	}
	if boundary < 1 {
		return false, nil
	}
	removed, err := t.exec(ctx, "prune teammate messages",
		`DELETE FROM teammate_messages WHERE namespace = ?1 AND teammate_uid = ?2 AND message_order <= ?3`, boundary)
	if err != nil {
		return false, err
	}
	if _, err := t.exec(ctx, "prune teammate epochs", `DELETE FROM teammate_epochs
		WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch < ?3 AND end_order <= ?4`, oldest, boundary); err != nil {
		return false, err
	}
	return removed > 0, nil
}

func (t teammateTx) advanceTurn(
	ctx context.Context, claim teammateClaimRecord, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, bool, error) {
	entry, err := t.entry(ctx, request.EntryID)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if entry.state == teammateEntryQueued {
		return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate entry has not been claimed")
	}
	if err := entry.matches(request); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if entry.state == teammateEntryCompleted {
		if request.Action == teammateTurnFinish && teammateRecordedOutcome(request.Outcome) == entry.outcome {
			return entry.turn(), false, nil
		}
		return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate turn already completed")
	}
	expired := t.now.UnixNano() >= entry.leaseUntil
	if request.Action == teammateTurnAdopt {
		if !expired {
			return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate turn lease has not expired")
		}
		turn, err := t.adoptTurn(ctx, entry, request)
		return turn, false, err
	}
	if expired {
		return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate turn lease expired and must be adopted")
	}
	stopped := claim.state != teammateClaimHeld || claim.stopGeneration != entry.stopGeneration
	if stopped && teammateTurnRequiresHeldClaim(request) {
		return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate turn has been stopped")
	}
	if request.Action == teammateTurnFinish {
		return t.finishTurn(ctx, claim, entry, request)
	}
	switch request.Action {
	case teammateTurnBind:
		if entry.taskUID == "" {
			entry.taskUID, entry.state = request.TaskUID, teammateEntryBound
		}
	case teammateTurnBegin:
		err = t.beginTurn(ctx, &entry, request)
	case teammateTurnStage:
		err = t.stageTurn(ctx, &entry, request)
	case teammateTurnReplay:
		if entry.state != teammateEntryBound && entry.state != teammateEntryRunning {
			err = store.ConflictErrorf("teammate turn cannot replay its conversation")
		}
	}
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	entry.extendLease(t.now, request.LeaseDuration)
	if err := t.saveEntry(ctx, entry); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	turn := entry.turn()
	if request.Action == teammateTurnReplay {
		turn.Messages, err = t.replay(ctx, claim, entry)
		if err != nil {
			return storagev1.TeammateTurn{}, false, err
		}
	}
	return turn, false, nil
}

func (t teammateTx) adoptTurn(
	ctx context.Context, entry teammateEntry, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, error) {
	conversation, err := t.conversation(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, err
	}
	conversation.lastClaimGeneration++
	entry.claimGeneration = conversation.lastClaimGeneration
	entry.extendLease(t.now, request.LeaseDuration)
	if err := t.saveEntry(ctx, entry); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	if _, err := t.exec(ctx, "adopt staged teammate reply", `UPDATE teammate_stages SET claim_generation = ?4
		WHERE namespace = ?1 AND teammate_uid = ?2 AND entry_id = ?3`, entry.id, entry.claimGeneration); err != nil {
		return storagev1.TeammateTurn{}, err
	}
	return entry.turn(), t.saveConversation(ctx, conversation)
}

func (t teammateTx) beginTurn(ctx context.Context, entry *teammateEntry, request storagev1.TeammateTurnRequest) error {
	if entry.taskUID == "" {
		return store.ConflictErrorf("teammate turn has no bound Task")
	}
	var soul, charter string
	var pinned bool
	if err := t.queryRow(ctx, `SELECT soul_digest, charter_digest, soul_pinned FROM teammate_epochs
		WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`, entry.epoch).Scan(&soul, &charter, &pinned); err != nil {
		return fmt.Errorf("read teammate epoch configuration: %w", err)
	}
	if pinned && soul != request.SoulDigest || charter != "" && charter != request.CharterDigest {
		return store.ErrSessionConfigurationMismatch
	}
	if entry.attemptID != "" {
		return nil
	}
	if !pinned || charter == "" {
		if err := t.execOne(ctx, "pin teammate epoch configuration", `UPDATE teammate_epochs
			SET soul_digest = ?4, soul_pinned = 1, charter_digest = ?5
			WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`,
			entry.epoch, request.SoulDigest, request.CharterDigest); err != nil {
			return err
		}
	}
	entry.attemptID, entry.state = request.AttemptID, teammateEntryRunning
	entry.soulDigest, entry.charterDigest = request.SoulDigest, request.CharterDigest
	return nil
}

func (t teammateTx) stageTurn(ctx context.Context, entry *teammateEntry, request storagev1.TeammateTurnRequest) error {
	switch entry.state {
	case teammateEntryStaged:
		staged, err := t.stagedReply(ctx, *entry)
		if err != nil {
			return err
		}
		if staged != request.Reply {
			return store.ConflictErrorf("teammate turn already staged a different reply")
		}
		return nil
	case teammateEntryRunning:
		if err := t.execOne(ctx, "stage teammate reply", `INSERT INTO teammate_stages
			(namespace, teammate_uid, entry_id, attempt_id, claim_generation, body, created_at_ns)
			VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)`,
			entry.id, entry.attemptID, entry.claimGeneration, request.Reply, t.now.UnixNano()); err != nil {
			return err
		}
		entry.state = teammateEntryStaged
		return nil
	default:
		return store.ConflictErrorf("teammate turn has no running attempt")
	}
}

func (t teammateTx) stagedReply(ctx context.Context, entry teammateEntry) (string, error) {
	var body string
	err := t.queryRow(ctx, `SELECT body FROM teammate_stages
		WHERE namespace = ?1 AND teammate_uid = ?2 AND entry_id = ?3 AND attempt_id = ?4 AND claim_generation = ?5`,
		entry.id, entry.attemptID, entry.claimGeneration).Scan(&body)
	if errors.Is(err, sql.ErrNoRows) {
		return "", store.ConflictErrorf("teammate turn has no staged reply for this attempt")
	}
	if err != nil {
		return "", fmt.Errorf("read staged teammate reply: %w", err)
	}
	return body, nil
}

func (t teammateTx) finishTurn(
	ctx context.Context, claim teammateClaimRecord, entry teammateEntry, request storagev1.TeammateTurnRequest,
) (storagev1.TeammateTurn, bool, error) {
	if err := entry.requireRefusable(request.Outcome); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	reply := teammateNotice(teammateNotices[request.Outcome])
	if request.Outcome == teammateOutcomeSucceeded {
		if entry.state != teammateEntryStaged {
			return storagev1.TeammateTurn{}, false, store.ConflictErrorf("teammate turn has no staged reply")
		}
		body, err := t.stagedReply(ctx, entry)
		if err != nil {
			return storagev1.TeammateTurn{}, false, err
		}
		reply = &teammateMessageRecord{kind: teammateKindReply, body: body}
	}
	conversation, err := t.conversation(ctx)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if err := t.completeEntry(ctx, &conversation, &entry, teammateRecordedOutcome(request.Outcome), reply); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	if err := t.saveConversation(ctx, conversation); err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	pruned, err := t.pruneEpochs(ctx, claim, conversation)
	if err != nil {
		return storagev1.TeammateTurn{}, false, err
	}
	return entry.turn(), pruned, nil
}

func (t teammateTx) completeEntry(
	ctx context.Context, conversation *teammateConversation, entry *teammateEntry, outcome string, reply *teammateMessageRecord,
) error {
	if reply != nil {
		message := *reply
		message.role, message.channel, message.replyTo = teammateRoleAssistant, "teammate", entry.inputID
		id, _, err := t.appendMessage(ctx, conversation, entry.id, message)
		if err != nil {
			return err
		}
		entry.replyID = id
	}
	conversation.completedSequence++
	entry.completedSequence = conversation.completedSequence
	entry.state, entry.outcome, entry.leaseUntil = teammateEntryCompleted, outcome, 0
	if err := t.saveEntry(ctx, *entry); err != nil {
		return err
	}
	if err := t.execOne(ctx, "complete teammate receipt",
		`UPDATE teammate_receipts SET outcome = ?4 WHERE namespace = ?1 AND teammate_uid = ?2 AND entry_id = ?3`, entry.id, outcome); err != nil {
		return err
	}
	_, err := t.exec(ctx, "clear staged teammate reply",
		`DELETE FROM teammate_stages WHERE namespace = ?1 AND teammate_uid = ?2 AND entry_id = ?3`, entry.id)
	return err
}

func (t teammateTx) replay(ctx context.Context, claim teammateClaimRecord, entry teammateEntry) ([]storagev1.TeammateMessage, error) {
	input := storagev1.TeammateMessage{ID: entry.inputID}
	var createdAt int64
	if err := t.queryRow(ctx, `SELECT entry_id, message_order, epoch, kind, role, body, created_at_ns FROM teammate_messages
		WHERE namespace = ?1 AND teammate_uid = ?2 AND message_id = ?3`, entry.inputID).
		Scan(&input.EntryID, &input.Order, &input.Epoch, &input.Kind, &input.Role, &input.Text, &createdAt); err != nil {
		return nil, fmt.Errorf("read teammate turn input: %w", err)
	}
	input.CreatedAt = time.Unix(0, createdAt).UTC()
	remaining := teammateWindowBytes - teammateFramedBytes(input.Text)
	journal, err := t.journal(ctx, entry)
	if err != nil {
		return nil, err
	}
	if journal != nil {
		if size := teammateFramedBytes(journal.Text); size <= remaining {
			remaining -= size
		} else {
			journal = nil
		}
	}
	messages, err := t.priorTurns(ctx, entry, remaining, claim.limits.rotateAtMessages-1)
	if err != nil {
		return nil, err
	}
	messages = append([]storagev1.TeammateMessage{input}, messages...)
	if journal != nil {
		messages = append(messages, *journal)
	}
	slices.Reverse(messages)
	return messages, nil
}

func (t teammateTx) priorTurns(ctx context.Context, entry teammateEntry, remaining int, limit int64) ([]storagev1.TeammateMessage, error) {
	rows, err := t.queryRows(ctx, `SELECT
		i.message_id, i.entry_id, i.message_order, i.epoch, i.kind, i.role, i.body, i.created_at_ns,
		r.message_id, r.entry_id, r.message_order, r.epoch, r.kind, r.role, r.body, r.created_at_ns
		FROM teammate_entries e
		JOIN teammate_messages i ON i.namespace = e.namespace AND i.teammate_uid = e.teammate_uid AND i.message_id = e.input_id
		JOIN teammate_messages r ON r.namespace = e.namespace AND r.teammate_uid = e.teammate_uid AND r.message_id = e.reply_id
		WHERE e.namespace = ?1 AND e.teammate_uid = ?2 AND e.epoch = ?3 AND e.state = 'Completed'
			AND e.completed_sequence <= ?4 AND e.outcome IN ('Succeeded', 'Failed', 'Interrupted')
		ORDER BY e.completed_sequence DESC`, entry.epoch, entry.replayBoundary)
	if err != nil {
		return nil, fmt.Errorf("read teammate replay: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var messages []storagev1.TeammateMessage
	for int64(len(messages))+2 <= limit && rows.Next() {
		var input, reply storagev1.TeammateMessage
		var inputAt, replyAt int64
		if err := rows.Scan(
			&input.ID, &input.EntryID, &input.Order, &input.Epoch, &input.Kind, &input.Role, &input.Text, &inputAt,
			&reply.ID, &reply.EntryID, &reply.Order, &reply.Epoch, &reply.Kind, &reply.Role, &reply.Text, &replyAt); err != nil {
			return nil, fmt.Errorf("scan teammate replay: %w", err)
		}
		remaining -= teammateFramedBytes(input.Text) + teammateFramedBytes(reply.Text)
		if remaining < 0 {
			break
		}
		input.CreatedAt, reply.CreatedAt = time.Unix(0, inputAt).UTC(), time.Unix(0, replyAt).UTC()
		messages = append(messages, reply, input)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate teammate replay: %w", err)
	}
	return messages, nil
}

func (t teammateTx) journal(ctx context.Context, entry teammateEntry) (*storagev1.TeammateMessage, error) {
	if entry.epoch < 2 {
		return nil, nil
	}
	var rotatedAt int64
	if err := t.queryRow(ctx, `SELECT created_at_ns FROM teammate_epochs
		WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch = ?3`, entry.epoch).Scan(&rotatedAt); err != nil {
		return nil, fmt.Errorf("read teammate rotation: %w", err)
	}
	rotated := time.Unix(0, rotatedAt).UTC()
	rows, err := t.queryRows(ctx, `SELECT entry_id, kind, outcome, created_at_ns FROM teammate_entries
		WHERE namespace = ?1 AND teammate_uid = ?2 AND epoch < ?3 AND state = 'Completed' AND completed_sequence <= ?4
			AND entry_id IN (SELECT entry_id FROM teammate_messages WHERE namespace = ?1 AND teammate_uid = ?2)
		ORDER BY completed_sequence DESC LIMIT ?5`, entry.epoch, entry.replayBoundary, teammateJournalEntries)
	if err != nil {
		return nil, fmt.Errorf("read teammate journal: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var text strings.Builder
	fmt.Fprintf(&text, "Conversation rotated at %s. No handover summary is available. Earlier entries, newest first:\n", rotated.Format(time.RFC3339))
	for rows.Next() {
		var id, kind, outcome string
		var createdAt int64
		if err := rows.Scan(&id, &kind, &outcome, &createdAt); err != nil {
			return nil, fmt.Errorf("scan teammate journal: %w", err)
		}
		line := fmt.Sprintf("%s %s %s %s\n", id, kind, outcome, time.Unix(0, createdAt).UTC().Format(time.RFC3339))
		if text.Len()+len(line) > teammateJournalBytes {
			break
		}
		text.WriteString(line)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate teammate journal: %w", err)
	}
	return &storagev1.TeammateMessage{
		Epoch: entry.epoch, Kind: teammateKindJournal, Role: teammateRoleSystem, Text: text.String(), CreatedAt: rotated,
	}, nil
}
