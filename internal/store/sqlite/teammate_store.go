package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/orka-agents/orka/internal/store"
	storagev1 "github.com/orka-agents/orka/pkg/storage/v1"
)

var _ storagev1.TeammateInboxStore = (*Store)(nil)

const (
	teammateClaimPending   = "Pending"
	teammateClaimHeld      = "Held"
	teammateClaimSuspended = "Suspended"
	teammateClaimRetiring  = "Retiring"
)

const (
	teammateClaimInspect        = "inspect"
	teammateClaimReserve        = "reserve"
	teammateClaimActivate       = "activate"
	teammateClaimSuspend        = "suspend"
	teammateClaimResume         = "resume"
	teammateClaimReleasePending = "releasePending"
	teammateClaimRetire         = "retire"
	teammateClaimPurge          = "purge"
	teammateClaimRelease        = "release"
)

var teammateClaimTargets = map[string]string{
	teammateClaimActivate: teammateClaimHeld,
	teammateClaimSuspend:  teammateClaimSuspended,
	teammateClaimResume:   teammateClaimHeld,
	teammateClaimRetire:   teammateClaimRetiring,
}

var teammatePrivateTables = []string{
	"teammate_stages",
	"teammate_messages",
	"teammate_entries",
	"teammate_receipts",
	"teammate_epochs",
	"teammate_conversations",
}

type teammateLimits struct {
	hourly           int64
	wakeHourly       int64
	wakeDaily        int64
	rotateAtMessages int64
	retainEpochs     int64
	maxAge           time.Duration
}

var defaultTeammateLimits = teammateLimits{
	hourly: 30, wakeHourly: 6, wakeDaily: 48, rotateAtMessages: 40, retainEpochs: 4, maxAge: 168 * time.Hour,
}

func (l teammateLimits) apply(request storagev1.TeammateClaimRequest) teammateLimits {
	for _, limit := range []struct {
		current   *int64
		requested int64
	}{
		{&l.hourly, request.HourlyLimit},
		{&l.wakeHourly, request.WakeHourlyLimit},
		{&l.wakeDaily, request.WakeDailyLimit},
		{&l.rotateAtMessages, request.RotateAtMessages},
		{&l.retainEpochs, request.RetainEpochs},
	} {
		if limit.requested > 0 {
			*limit.current = limit.requested
		}
	}
	if request.RetainEpochsSet {
		l.retainEpochs = request.RetainEpochs
	}
	if request.MaxAge > 0 {
		l.maxAge = request.MaxAge
	}
	return l
}

type teammateClaimRecord struct {
	issuer            string
	subject           string
	agentUID          string
	serviceAccountUID string
	state             string
	generation        int64
	stopGeneration    int64
	limits            teammateLimits
	lastWakeAt        int64
	purged            bool
}

func (c teammateClaimRecord) matches(scope storagev1.TeammateScope) error {
	if c.issuer != scope.Issuer || c.subject != scope.Subject {
		return store.ConflictErrorf("teammate owner does not match the claim")
	}
	if c.generation != scope.Generation {
		return store.ConflictErrorf("teammate claim generation %d is not current", scope.Generation)
	}
	return nil
}

func (c teammateClaimRecord) matchesResources(agentUID, serviceAccountUID string) error {
	if agentUID != "" && agentUID != c.agentUID || serviceAccountUID != "" && serviceAccountUID != c.serviceAccountUID {
		return store.ConflictErrorf("teammate claim holds a different Agent or ServiceAccount")
	}
	return nil
}

func (c teammateClaimRecord) requireOpen() error {
	switch c.state {
	case teammateClaimHeld, teammateClaimSuspended:
		return nil
	case teammateClaimRetiring:
		return store.ErrNotFound
	default:
		return store.NotReadyErrorf("teammate claim is not active")
	}
}

type teammateTx struct {
	q         taskDataExecutor
	namespace string
	uid       string
	now       time.Time
}

func (s *Store) newTeammateTx(q taskDataExecutor, scope storagev1.TeammateScope) teammateTx {
	return teammateTx{q: q, namespace: scope.Namespace, uid: scope.UID, now: s.now()}
}

func (t teammateTx) arguments(args []any) []any {
	return append([]any{t.namespace, t.uid}, args...)
}

func (t teammateTx) exec(ctx context.Context, what, query string, args ...any) (int64, error) {
	result, err := t.q.ExecContext(ctx, query, t.arguments(args)...)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, uniqueConflict(err))
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("%s: %w", what, err)
	}
	return rows, nil
}

func (t teammateTx) execOne(ctx context.Context, what, query string, args ...any) error {
	rows, err := t.exec(ctx, what, query, args...)
	if err != nil {
		return err
	}
	if rows != 1 {
		return store.ConflictErrorf("%s: stale teammate mutation", what)
	}
	return nil
}

func (t teammateTx) queryRow(ctx context.Context, query string, args ...any) *sql.Row {
	return t.q.QueryRowContext(ctx, query, t.arguments(args)...)
}

func (t teammateTx) queryRows(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return t.q.QueryContext(ctx, query, t.arguments(args)...)
}

func (s *Store) writeTeammate(
	ctx context.Context, method string, scope storagev1.TeammateScope, write func(context.Context, teammateTx) error,
) error {
	return s.inWriteTransaction(ctx, method, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.checkTeammateWrite(ctx, tx, method, scope.Fence); err != nil {
			return err
		}
		return write(ctx, s.newTeammateTx(tx, scope))
	})
}

func (s *Store) checkTeammateWrite(ctx context.Context, tx *sql.Tx, method string, fence storagev1.ControllerEpochFence) error {
	if envelope, ok := storagev1.WriteEnvelopeFrom(ctx); ok {
		if err := envelope.Validate(); err != nil {
			return err
		}
		if err := requireEnvelopeFence(fence, envelope.Fence); err != nil {
			return err
		}
		if _, _, err := s.checkWrite(ctx, tx, method, envelope); err != nil {
			return err
		}
	}
	if err := s.requireCompatibleDataset(); err != nil {
		return err
	}
	if state := s.datasetState(); state != storagev1.DatasetReady {
		return store.NotReadyErrorf("SQLite dataset is %s", state)
	}
	if err := requireNotDetached(ctx, tx); err != nil {
		return err
	}
	return requireControllerEpoch(ctx, tx, fence)
}

func validateTeammateIdentity(scope storagev1.TeammateScope) error {
	if err := store.ValidateControlIdentifier("teammate namespace", scope.Namespace); err != nil {
		return err
	}
	return store.ValidateControlIdentifier("teammate UID", scope.UID)
}

func validateTeammateOwner(scope storagev1.TeammateScope) error {
	if err := validateTeammateIdentity(scope); err != nil {
		return err
	}
	if err := store.ValidateControlIdentifier("teammate owner issuer", scope.Issuer); err != nil {
		return err
	}
	return store.ValidateControlIdentifier("teammate owner subject", scope.Subject)
}

func validateTeammateScope(scope storagev1.TeammateScope) error {
	if err := validateTeammateOwner(scope); err != nil {
		return err
	}
	if scope.Generation < 1 {
		return store.ValidationErrorf("teammate claim generation must be at least 1")
	}
	return nil
}

func validateTeammateClaimRequest(request storagev1.TeammateClaimRequest) error {
	for _, value := range []int64{
		request.StopGeneration, request.HourlyLimit, request.WakeHourlyLimit, request.WakeDailyLimit,
		request.RotateAtMessages, request.RetainEpochs, int64(request.MaxAge),
	} {
		if value < 0 {
			return store.ValidationErrorf("teammate claim limits and stop generation must not be negative")
		}
	}
	switch request.Action {
	case teammateClaimReserve:
		if err := validateTeammateOwner(request.TeammateScope); err != nil {
			return err
		}
		if request.Generation != 0 {
			return store.ValidationErrorf("a teammate reservation must not name a generation")
		}
		return validateTeammateResources(request)
	case teammateClaimActivate:
		if err := validateTeammateScope(request.TeammateScope); err != nil {
			return err
		}
		return validateTeammateResources(request)
	case teammateClaimSuspend, teammateClaimResume, teammateClaimReleasePending,
		teammateClaimRetire, teammateClaimPurge, teammateClaimRelease:
		return validateTeammateScope(request.TeammateScope)
	default:
		return store.ValidationErrorf("unknown teammate claim action")
	}
}

func validateTeammateResources(request storagev1.TeammateClaimRequest) error {
	if err := store.ValidateControlIdentifier("teammate Agent UID", request.AgentUID); err != nil {
		return err
	}
	return store.ValidateControlIdentifier("teammate ServiceAccount UID", request.ServiceAccountUID)
}

func (s *Store) ReconcileTeammateClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	if err := validateTeammateIdentity(request.TeammateScope); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	var claim storagev1.TeammateClaim
	if request.Action == teammateClaimInspect {
		err := s.readSnapshot(ctx, func(q taskDataExecutor) error {
			t := s.newTeammateTx(q, request.TeammateScope)
			record, err := t.claim(ctx)
			if err != nil {
				return err
			}
			claim, err = t.claimView(ctx, record)
			return err
		})
		if err != nil {
			return storagev1.TeammateClaim{}, err
		}
		return claim, nil
	}
	if err := validateTeammateClaimRequest(request); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	err := s.writeTeammate(ctx, "ReconcileTeammateClaim", request.TeammateScope, func(ctx context.Context, t teammateTx) error {
		var err error
		claim, err = t.reconcileClaim(ctx, request)
		return err
	})
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if request.Action == teammateClaimPurge {
		if err := s.truncateWAL(ctx); err != nil {
			return storagev1.TeammateClaim{}, err
		}
	}
	return claim, nil
}

func (t teammateTx) reconcileClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	record, err := t.claim(ctx)
	if errors.Is(err, store.ErrNotFound) {
		switch request.Action {
		case teammateClaimReserve:
			return t.reserveClaim(ctx, request)
		case teammateClaimReleasePending, teammateClaimRelease:
			return storagev1.TeammateClaim{UID: t.uid}, nil
		}
	}
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if request.Action == teammateClaimReserve {
		return t.recoverClaim(ctx, request, record)
	}
	if err := record.matches(request.TeammateScope); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if err := record.matchesResources(request.AgentUID, request.ServiceAccountUID); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	switch request.Action {
	case teammateClaimPurge:
		return t.purgeClaim(ctx, record)
	case teammateClaimReleasePending:
		if record.state != teammateClaimPending {
			return storagev1.TeammateClaim{}, store.ConflictErrorf("teammate claim is no longer pending")
		}
		return t.releaseClaim(ctx, record)
	case teammateClaimRelease:
		if record.state != teammateClaimRetiring || !record.purged {
			return storagev1.TeammateClaim{}, store.NotReadyErrorf("teammate records have not been purged")
		}
		return t.releaseClaim(ctx, record)
	default:
		return t.transitionClaim(ctx, request, record)
	}
}

func (t teammateTx) reserveClaim(ctx context.Context, request storagev1.TeammateClaimRequest) (storagev1.TeammateClaim, error) {
	var held bool
	if err := t.q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM teammate_claims WHERE agent_uid = ? OR service_account_uid = ?)`,
		request.AgentUID, request.ServiceAccountUID).Scan(&held); err != nil {
		return storagev1.TeammateClaim{}, fmt.Errorf("check teammate resources: %w", err)
	}
	if held {
		return storagev1.TeammateClaim{}, store.ConflictErrorf("Agent or ServiceAccount is in use by another teammate")
	}
	record := teammateClaimRecord{
		issuer: request.Issuer, subject: request.Subject,
		agentUID: request.AgentUID, serviceAccountUID: request.ServiceAccountUID,
		state: teammateClaimPending, stopGeneration: 1, limits: defaultTeammateLimits.apply(request),
	}
	if err := t.q.QueryRowContext(ctx, `INSERT INTO teammate_generations(singleton, last_generation) VALUES (1, 1)
		ON CONFLICT(singleton) DO UPDATE SET last_generation = teammate_generations.last_generation + 1
		RETURNING last_generation`).Scan(&record.generation); err != nil {
		return storagev1.TeammateClaim{}, fmt.Errorf("advance teammate claim generation: %w", err)
	}
	now := t.now.UnixNano()
	if err := t.execOne(ctx, "reserve teammate claim", `INSERT INTO teammate_claims
		(namespace, teammate_uid, issuer, subject, agent_uid, service_account_uid, state, generation, stop_generation,
		 hourly_limit, wake_hourly_limit, wake_daily_limit, rotate_at_messages, retain_epochs, max_age_ns, created_at_ns, updated_at_ns)
		VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13, ?14, ?15, ?16, ?16)`,
		record.issuer, record.subject, record.agentUID, record.serviceAccountUID, record.state, record.generation, record.stopGeneration,
		record.limits.hourly, record.limits.wakeHourly, record.limits.wakeDaily, record.limits.rotateAtMessages,
		record.limits.retainEpochs, int64(record.limits.maxAge), now); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	return t.claimView(ctx, record)
}

func (t teammateTx) recoverClaim(
	ctx context.Context, request storagev1.TeammateClaimRequest, record teammateClaimRecord,
) (storagev1.TeammateClaim, error) {
	scope := request.TeammateScope
	scope.Generation = record.generation
	if err := record.matches(scope); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if err := record.matchesResources(request.AgentUID, request.ServiceAccountUID); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if record.state == teammateClaimRetiring {
		return storagev1.TeammateClaim{}, store.ConflictErrorf("teammate claim is retiring")
	}
	return t.claimView(ctx, record)
}

func (t teammateTx) transitionClaim(
	ctx context.Context, request storagev1.TeammateClaimRequest, record teammateClaimRecord,
) (storagev1.TeammateClaim, error) {
	target := teammateClaimTargets[request.Action]
	changed := record.state != target
	if changed && request.StopGeneration != 0 && request.StopGeneration != record.stopGeneration {
		return storagev1.TeammateClaim{}, store.ConflictErrorf("teammate stop generation %d is not current", request.StopGeneration)
	}
	if record.state == teammateClaimRetiring && changed {
		return storagev1.TeammateClaim{}, store.ConflictErrorf("teammate claim is retiring")
	}
	var err error
	switch request.Action {
	case teammateClaimActivate:
		if changed && record.state != teammateClaimPending {
			return storagev1.TeammateClaim{}, store.ConflictErrorf("only a pending teammate claim can be activated")
		}
		record.limits = record.limits.apply(request)
	case teammateClaimResume:
		record.limits = record.limits.apply(request)
		if changed {
			err = t.requireResumable(ctx, record)
			record.lastWakeAt = max(record.lastWakeAt, t.now.UnixNano())
		}
	case teammateClaimSuspend:
		if record.state == teammateClaimPending {
			return storagev1.TeammateClaim{}, store.ConflictErrorf("a pending teammate claim cannot be suspended")
		}
		if changed {
			err = t.stopWork(ctx, false)
			record.stopGeneration++
		}
	case teammateClaimRetire:
		if changed {
			err = t.stopWork(ctx, true)
			record.stopGeneration++
		}
	}
	if err != nil {
		return storagev1.TeammateClaim{}, err
	}
	record.state = target
	if err := t.saveClaim(ctx, record); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	return t.claimView(ctx, record)
}

func (t teammateTx) requireResumable(ctx context.Context, record teammateClaimRecord) error {
	if record.state != teammateClaimSuspended {
		return store.ConflictErrorf("only a suspended teammate claim can be resumed")
	}
	return t.requireNoActiveTurn(ctx)
}

func (t teammateTx) requireNoActiveTurn(ctx context.Context) error {
	_, active, err := t.activeEntry(ctx)
	if err != nil {
		return err
	}
	if active {
		return store.NotReadyErrorf("teammate turn is still outstanding")
	}
	return nil
}

func (t teammateTx) stopWork(ctx context.Context, retiring bool) error {
	if _, err := t.exec(ctx, "discard staged teammate reply",
		`DELETE FROM teammate_stages WHERE namespace = ?1 AND teammate_uid = ?2`); err != nil {
		return err
	}
	if _, err := t.exec(ctx, "return staged teammate turn", `UPDATE teammate_entries SET state = ?3
		WHERE namespace = ?1 AND teammate_uid = ?2 AND state = ?4`, teammateEntryRunning, teammateEntryStaged); err != nil {
		return err
	}
	conversation, err := t.conversation(ctx)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for {
		entry, err := t.oldestQueued(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return t.saveConversation(ctx, conversation)
		}
		if err != nil {
			return err
		}
		outcome, notice := teammateOutcomeCancelled, ""
		if !retiring && entry.kind == teammateKindMessage {
			outcome, notice = teammateOutcomeSuspended, teammateNotices[teammateOutcomeSuspended]
		}
		if err := t.completeEntry(ctx, &conversation, &entry, outcome, teammateNotice(notice)); err != nil {
			return err
		}
	}
}

func (t teammateTx) purgeClaim(ctx context.Context, record teammateClaimRecord) (storagev1.TeammateClaim, error) {
	if record.state != teammateClaimRetiring {
		return storagev1.TeammateClaim{}, store.ConflictErrorf("only a retiring teammate can be purged")
	}
	if err := t.requireNoActiveTurn(ctx); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	for _, table := range teammatePrivateTables {
		if _, err := t.exec(ctx, "purge "+table, `DELETE FROM `+table+` WHERE namespace = ?1 AND teammate_uid = ?2`); err != nil {
			return storagev1.TeammateClaim{}, err
		}
	}
	if err := t.requireEmptyInventory(ctx); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	record.purged = true
	if err := t.saveClaim(ctx, record); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	return t.claimView(ctx, record)
}

func (t teammateTx) requireEmptyInventory(ctx context.Context) error {
	for _, table := range teammatePrivateTables {
		var remaining bool
		if err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE namespace = ?1 AND teammate_uid = ?2)`).Scan(&remaining); err != nil {
			return fmt.Errorf("inventory %s: %w", table, err)
		}
		if remaining {
			return store.NotReadyErrorf("teammate records remain in %s", table)
		}
	}
	return nil
}

func (t teammateTx) releaseClaim(ctx context.Context, record teammateClaimRecord) (storagev1.TeammateClaim, error) {
	if err := t.requireEmptyInventory(ctx); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	if err := t.execOne(ctx, "release teammate claim",
		`DELETE FROM teammate_claims WHERE namespace = ?1 AND teammate_uid = ?2 AND generation = ?3`, record.generation); err != nil {
		return storagev1.TeammateClaim{}, err
	}
	return storagev1.TeammateClaim{UID: t.uid}, nil
}

func (t teammateTx) claim(ctx context.Context) (teammateClaimRecord, error) {
	var record teammateClaimRecord
	var maxAge int64
	err := t.queryRow(ctx, `SELECT issuer, subject, agent_uid, service_account_uid, state, generation, stop_generation,
		hourly_limit, wake_hourly_limit, wake_daily_limit, rotate_at_messages, retain_epochs, max_age_ns, last_wake_at_ns, purged
		FROM teammate_claims WHERE namespace = ?1 AND teammate_uid = ?2`).Scan(
		&record.issuer, &record.subject, &record.agentUID, &record.serviceAccountUID, &record.state, &record.generation, &record.stopGeneration,
		&record.limits.hourly, &record.limits.wakeHourly, &record.limits.wakeDaily, &record.limits.rotateAtMessages,
		&record.limits.retainEpochs, &maxAge, &record.lastWakeAt, &record.purged)
	if errors.Is(err, sql.ErrNoRows) {
		return teammateClaimRecord{}, store.ErrNotFound
	}
	if err != nil {
		return teammateClaimRecord{}, fmt.Errorf("read teammate claim: %w", err)
	}
	record.limits.maxAge = time.Duration(maxAge)
	return record, nil
}

func (t teammateTx) saveClaim(ctx context.Context, record teammateClaimRecord) error {
	return t.execOne(ctx, "update teammate claim", `UPDATE teammate_claims SET
		state = ?4, stop_generation = ?5, hourly_limit = ?6, wake_hourly_limit = ?7, wake_daily_limit = ?8,
		rotate_at_messages = ?9, retain_epochs = ?10, max_age_ns = ?11, last_wake_at_ns = ?12, purged = ?13, updated_at_ns = ?14
		WHERE namespace = ?1 AND teammate_uid = ?2 AND generation = ?3`,
		record.generation, record.state, record.stopGeneration, record.limits.hourly, record.limits.wakeHourly, record.limits.wakeDaily,
		record.limits.rotateAtMessages, record.limits.retainEpochs, int64(record.limits.maxAge), record.lastWakeAt, record.purged, t.now.UnixNano())
}

func (t teammateTx) claimView(ctx context.Context, record teammateClaimRecord) (storagev1.TeammateClaim, error) {
	claim := storagev1.TeammateClaim{
		UID: t.uid, AgentUID: record.agentUID, ServiceAccountUID: record.serviceAccountUID, State: record.state,
		Generation: record.generation, StopGeneration: record.stopGeneration,
	}
	err := t.queryRow(ctx, `SELECT
		COALESCE((SELECT epoch FROM teammate_conversations WHERE namespace = ?1 AND teammate_uid = ?2), 0),
		COALESCE((SELECT entry_id FROM teammate_entries WHERE namespace = ?1 AND teammate_uid = ?2
			AND state IN ('Claimed', 'Bound', 'Running', 'Staged')), ''),
		(SELECT COUNT(*) FROM teammate_entries WHERE namespace = ?1 AND teammate_uid = ?2 AND state = 'Queued')`).
		Scan(&claim.Epoch, &claim.ActiveEntryID, &claim.Queued)
	if err != nil {
		return storagev1.TeammateClaim{}, fmt.Errorf("read teammate claim status: %w", err)
	}
	return claim, nil
}
